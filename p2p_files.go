package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	fileChunkSizeDefault = 1 << 20 // 1 МБ
	fileCopyBuffer       = 64 * 1024
	fileDownloadWorkers  = 4
	fileAnnounceInterval = 25 * time.Second
	fileSeedTTL          = 60 * time.Second
	// Интервал батч-сохранения .meta.json: прогресс по чанкам копится в памяти
	// и сбрасывается на диск не чаще раза в секунду, а не на каждый чанк.
	fileStateFlushDelay = time.Second
)

// FileMeta — метаданные файла на FileServer (совпадает с форматом cmd/fileserver).
type FileMeta struct {
	ID          string    `json:"ID"`
	Name        string    `json:"Name"`
	Size        int64     `json:"Size"`
	ChunkSize   int       `json:"ChunkSize"`
	ChunkHashes []string  `json:"ChunkHashes"`
	CreatedAt   time.Time `json:"CreatedAt,omitempty"`
	ChannelID   uint32    `json:"ChannelID"`
	Sender      string    `json:"Sender"`
}

// fileMetaResponse — ответ /api/meta/{id}: метаданные и список живых P2P-сидов.
type fileMetaResponse struct {
	FileMeta
	Seeds    []string `json:"Seeds"`
	P2PToken string   `json:"P2PToken"`
}

// localFileState — сохранённое на диск состояние файла в ./downloads:
// какие чанки уже скачаны и завершена ли загрузка.
type localFileState struct {
	Meta     FileMeta `json:"Meta"`
	Chunks   []int    `json:"Chunks"`
	Complete bool     `json:"Complete"`
	P2PToken string   `json:"P2PToken,omitempty"`
	chunkSet map[int]bool
}

// P2PManager отвечает за отправку файлов на FileServer, локальную раздачу
// скачанных чанков по HTTP и гибридное скачивание с P2P-сидов + WebSeed.
type P2PManager struct {
	mu         sync.Mutex
	host       string
	port       int
	token      string
	listenPort int
	seedServer *http.Server

	dir        string
	httpClient *http.Client

	stateMu         sync.Mutex
	states          map[string]*localFileState
	stateDirty      map[string]bool
	stateFlushTimer *time.Timer

	activeMu sync.Mutex
	active   map[string]bool

	announceCh chan struct{}
	stopCh     chan struct{}
	stopOnce   sync.Once

	unauthMu       sync.Mutex
	onUnauthorized func()
}

// SetUnauthorizedHandler задаёт обработчик ответа 401 от FileServer
// (например, чтобы автоматически перерегистрироваться по инвайту).
func (p *P2PManager) SetUnauthorizedHandler(fn func()) {
	p.unauthMu.Lock()
	p.onUnauthorized = fn
	p.unauthMu.Unlock()
}

func (p *P2PManager) notifyUnauthorized() {
	p.unauthMu.Lock()
	fn := p.onUnauthorized
	p.unauthMu.Unlock()
	if fn != nil {
		go fn()
	}
}

// NewP2PManager создаёт менеджер и загружает сведения о локальных файлах.
func NewP2PManager() *P2PManager {
	dir := downloadsDir()
	_ = os.MkdirAll(dir, 0o755)

	transport := &http.Transport{
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: true},
		Proxy:               http.ProxyFromEnvironment,
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     60 * time.Second,
	}
	p := &P2PManager{
		port:       8443,
		dir:        dir,
		httpClient: &http.Client{Transport: transport},
		states:     make(map[string]*localFileState),
		active:     make(map[string]bool),
		announceCh: make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
	p.loadStates()
	return p
}

// downloadsDir возвращает папку ./downloads рядом с исполняемым файлом.
func downloadsDir() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "downloads")
	}
	if wd, err := os.Getwd(); err == nil {
		return filepath.Join(wd, "downloads")
	}
	return "downloads"
}

// Dir возвращает путь к локальной папке загрузок.
func (p *P2PManager) Dir() string {
	return p.dir
}

// SetServer задаёт параметры FileServer активного сервера.
func (p *P2PManager) SetServer(host string, port int, token string) {
	host = strings.TrimSpace(host)
	if port <= 0 || port > 65535 {
		port = 8443
	}
	p.mu.Lock()
	changed := p.host != host || p.port != port || p.token != strings.TrimSpace(token)
	p.host = host
	p.port = port
	p.token = strings.TrimSpace(token)
	announceCh := p.announceCh
	p.mu.Unlock()
	if changed && announceCh != nil {
		select {
		case announceCh <- struct{}{}:
		default:
		}
	}
}

func (p *P2PManager) serverConfig() (host string, port int, token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.host, p.port, p.token
}

func (p *P2PManager) apiBase() (base, token string) {
	host, port, tok := p.serverConfig()
	if host == "" {
		return "", tok
	}
	return fmt.Sprintf("https://%s:%d", host, port), tok
}

// ListenPort возвращает порт локального P2P-сервера раздачи.
func (p *P2PManager) ListenPort() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.listenPort
}

// Start поднимает локальный HTTP-сервер раздачи чанков на свободном порту
// и запускает цикл announce (раз в 25 секунд).
func (p *P2PManager) Start() error {
	mux := http.NewServeMux()
	mux.HandleFunc("/p2p/chunk/", p.handleSeedChunk)

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		return fmt.Errorf("не удалось запустить P2P-сервер: %w", err)
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return errors.New("не удалось определить порт P2P-сервера")
	}

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	p.mu.Lock()
	p.listenPort = addr.Port
	p.seedServer = srv
	p.mu.Unlock()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("p2p seed server: %v", err)
		}
	}()
	go p.announceLoop()
	return nil
}

// Stop останавливает локальный P2P-сервер и цикл announce.
func (p *P2PManager) Stop() {
	p.stopOnce.Do(func() {
		close(p.stopCh)
		p.flushAllStates()
		p.mu.Lock()
		srv := p.seedServer
		p.mu.Unlock()
		if srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
		}
	})
}

// ---------- Локальное состояние файлов ----------

func (p *P2PManager) statePath(id string) string {
	return filepath.Join(p.dir, id+".meta.json")
}

// safeLocalName делает имя файла безопасным для локальной папки downloads.
func safeLocalName(name string) string {
	name = filepath.Base(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range name {
		switch {
		case r < 0x20, r == '<', r == '>', r == ':', r == '"', r == '/', r == '\\', r == '|', r == '?', r == '*':
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), " .")
	if out == "" {
		out = "file"
	}
	if rs := []rune(out); len(rs) > 120 {
		out = string(rs[:120])
	}
	return out
}

func (p *P2PManager) dataPath(meta *FileMeta) string {
	return filepath.Join(p.dir, meta.ID+"_"+safeLocalName(meta.Name))
}

// LocalPath возвращает путь к локальному файлу по метаданным.
func (p *P2PManager) LocalPath(meta FileMeta) string {
	return p.dataPath(&meta)
}

// LocalPathByIDName возвращает путь к локальному файлу по id и имени.
func (p *P2PManager) LocalPathByIDName(id, name string) string {
	id = strings.TrimSpace(id)
	if name == "" {
		name = "file"
	}
	return filepath.Join(p.dir, id+"_"+safeLocalName(name))
}

func (p *P2PManager) loadStates() {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".meta.json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(p.dir, entry.Name()))
		if err != nil {
			continue
		}
		var st localFileState
		if err := json.Unmarshal(data, &st); err != nil || st.Meta.ID == "" {
			continue
		}
		if st.Meta.ChunkSize <= 0 {
			st.Meta.ChunkSize = fileChunkSizeDefault
		}
		st.Meta.Name = safeLocalName(st.Meta.Name)
		st.chunkSet = make(map[int]bool, len(st.Chunks))
		for _, idx := range st.Chunks {
			if idx >= 0 && idx < len(st.Meta.ChunkHashes) {
				st.chunkSet[idx] = true
			}
		}
		if st.Complete {
			for i := range st.Meta.ChunkHashes {
				st.chunkSet[i] = true
			}
		}
		p.states[st.Meta.ID] = &st
	}
}

// saveStateLocked сохраняет состояние файла; вызывается под stateMu.
func (p *P2PManager) saveStateLocked(st *localFileState) error {
	if st == nil || st.Meta.ID == "" {
		return errors.New("пустое состояние файла")
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	tmp := p.statePath(st.Meta.ID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, p.statePath(st.Meta.ID)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// saveStateNowLocked немедленно сохраняет состояние и снимает его с отложенного
// сброса (важные переходы: регистрация метаданных, завершение загрузки).
// Вызывается под stateMu.
func (p *P2PManager) saveStateNowLocked(st *localFileState) error {
	if p.stateDirty != nil && st != nil {
		delete(p.stateDirty, st.Meta.ID)
	}
	return p.saveStateLocked(st)
}

// markStateDirtyLocked планирует отложенное сохранение состояния (батчинг
// прогресса по чанкам). Вызывается под stateMu.
func (p *P2PManager) markStateDirtyLocked(st *localFileState) {
	if st == nil || st.Meta.ID == "" {
		return
	}
	select {
	case <-p.stopCh:
		// После остановки менеджера не оставляем таймер и пишем сразу.
		_ = p.saveStateLocked(st)
		return
	default:
	}
	if p.stateDirty == nil {
		p.stateDirty = make(map[string]bool)
	}
	p.stateDirty[st.Meta.ID] = true
	if p.stateFlushTimer == nil {
		p.stateFlushTimer = time.AfterFunc(fileStateFlushDelay, p.flushDirtyStates)
	}
}

// flushDirtyStates сбрасывает накопленные изменения состояний на диск.
func (p *P2PManager) flushDirtyStates() {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	p.stateFlushTimer = nil
	for id := range p.stateDirty {
		if st := p.states[id]; st != nil {
			_ = p.saveStateLocked(st)
		}
		delete(p.stateDirty, id)
	}
}

// flushAllStates останавливает таймер и сбрасывает все отложенные записи.
func (p *P2PManager) flushAllStates() {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if p.stateFlushTimer != nil {
		p.stateFlushTimer.Stop()
		p.stateFlushTimer = nil
	}
	for id := range p.stateDirty {
		if st := p.states[id]; st != nil {
			_ = p.saveStateLocked(st)
		}
		delete(p.stateDirty, id)
	}
}

// registerMeta сохраняет/обновляет метаданные файла в локальном состоянии.
// При complete=true файл помечается полностью скачанным.
func (p *P2PManager) registerMeta(meta FileMeta, complete bool) {
	p.registerMetaWithToken(meta, complete, "")
}

func (p *P2PManager) registerMetaWithToken(meta FileMeta, complete bool, p2pToken string) {
	if meta.ChunkSize <= 0 {
		meta.ChunkSize = fileChunkSizeDefault
	}
	meta.Name = safeLocalName(meta.Name)

	p.stateMu.Lock()
	defer p.stateMu.Unlock()

	st := p.states[meta.ID]
	if st == nil {
		st = &localFileState{chunkSet: make(map[int]bool)}
		p.states[meta.ID] = st
	}
	if st.chunkSet == nil {
		st.chunkSet = make(map[int]bool, len(st.Chunks))
		for _, idx := range st.Chunks {
			st.chunkSet[idx] = true
		}
	}
	st.Meta = meta
	if strings.TrimSpace(p2pToken) != "" {
		st.P2PToken = strings.TrimSpace(p2pToken)
	}
	if complete {
		st.Complete = true
		st.chunkSet = make(map[int]bool, len(meta.ChunkHashes))
		st.Chunks = make([]int, 0, len(meta.ChunkHashes))
		for i := range meta.ChunkHashes {
			st.chunkSet[i] = true
			st.Chunks = append(st.Chunks, i)
		}
	}
	_ = p.saveStateNowLocked(st)
}

func (p *P2PManager) getStateMeta(id string) (FileMeta, bool) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	st := p.states[id]
	if st == nil {
		return FileMeta{}, false
	}
	return st.Meta, true
}

func (p *P2PManager) getP2PToken(id string) string {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if st := p.states[id]; st != nil {
		return st.P2PToken
	}
	return ""
}

// IsComplete сообщает, что файл полностью скачан и лежит в ./downloads.
func (p *P2PManager) IsComplete(id string) bool {
	p.stateMu.Lock()
	st := p.states[id]
	if st == nil {
		p.stateMu.Unlock()
		return false
	}
	complete := st.Complete
	meta := st.Meta
	p.stateMu.Unlock()
	if !complete {
		return false
	}
	info, err := os.Stat(p.dataPath(&meta))
	return err == nil && !info.IsDir() && info.Size() == meta.Size
}

func (p *P2PManager) localIDs() []string {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	ids := make([]string, 0, len(p.states))
	for id, st := range p.states {
		if _, err := os.Stat(p.dataPath(&st.Meta)); err == nil {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// ---------- Announce (25 секунд) ----------

func (p *P2PManager) announceLoop() {
	ticker := time.NewTicker(fileAnnounceInterval)
	defer ticker.Stop()
	p.announceOnce()
	for {
		select {
		case <-p.stopCh:
			return
		case <-ticker.C:
			p.announceOnce()
		case <-p.announceCh:
			p.announceOnce()
		}
	}
}

func (p *P2PManager) triggerAnnounce() {
	select {
	case p.announceCh <- struct{}{}:
	default:
	}
}

// announceOnce сообщает FileServer, что мы раздаём локальные файлы на нашем порту.
func (p *P2PManager) announceOnce() {
	base, token := p.apiBase()
	port := p.ListenPort()
	if base == "" || port <= 0 {
		return
	}
	for _, id := range p.localIDs() {
		body, err := json.Marshal(map[string]any{"id": id, "port": port})
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/announce", bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Auth-Token", token)
			if resp, doErr := p.httpClient.Do(req); doErr == nil {
				if resp.StatusCode == http.StatusUnauthorized {
					p.notifyUnauthorized()
				}
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
			}
		}
		cancel()
	}
}

// ---------- Локальный HTTP-сервер раздачи чанков ----------

func (p *P2PManager) handleSeedChunk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, "/p2p/chunk/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	id := parts[0]
	index, err := strconv.Atoi(parts[1])
	if err != nil || id == "" {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}

	gotToken := r.Header.Get("X-Auth-Token")
	_, _, personalToken := p.serverConfig()
	authorized := personalToken != "" &&
		subtle.ConstantTimeCompare([]byte(gotToken), []byte(personalToken)) == 1
	if !authorized {
		p.stateMu.Lock()
		p2pToken := ""
		if st := p.states[id]; st != nil {
			p2pToken = st.P2PToken
		}
		p.stateMu.Unlock()
		authorized = p2pToken != "" &&
			subtle.ConstantTimeCompare([]byte(gotToken), []byte(p2pToken)) == 1
	}
	if !authorized {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	p.stateMu.Lock()
	st := p.states[id]
	if st == nil || index < 0 || index >= len(st.Meta.ChunkHashes) {
		p.stateMu.Unlock()
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	meta := st.Meta
	have := st.chunkSet[index]
	p.stateMu.Unlock()
	if !have {
		http.Error(w, "chunk not downloaded", http.StatusNotFound)
		return
	}

	offset, length := chunkRange(&meta, index)
	if length <= 0 {
		http.Error(w, "empty chunk", http.StatusNotFound)
		return
	}

	f, err := os.Open(p.dataPath(&meta))
	if err != nil {
		http.Error(w, "file unavailable", http.StatusNotFound)
		return
	}
	defer f.Close()

	buf := make([]byte, length)
	n, readErr := f.ReadAt(buf, offset)
	if readErr != nil && readErr != io.EOF {
		http.Error(w, "read failed", http.StatusInternalServerError)
		return
	}
	buf = buf[:n]

	// Защита от раздачи недописанных (нулевых) чанков.
	sum := sha256.Sum256(buf)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), meta.ChunkHashes[index]) {
		http.Error(w, "chunk not ready", http.StatusNotFound)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(buf)))
	w.Header().Set("X-Chunk-Index", strconv.Itoa(index))
	w.Header().Set("X-Chunk-SHA256", meta.ChunkHashes[index])
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf)
}

// ---------- API FileServer ----------

// WatchPartyMemberInfo — состояние участника Watch Party в ответе сервера.
type WatchPartyMemberInfo struct {
	Nick     string `json:"nick"`
	Progress int    `json:"progress"`
	Ready    bool   `json:"ready"`
}

// WatchPartySnapshot — снимок состояния Watch Party с FileServer.
type WatchPartySnapshot struct {
	Active   bool                            `json:"active"`
	Host     string                          `json:"host"`
	Playing  bool                            `json:"playing"`
	Position float64                         `json:"position"`
	Seq      int64                           `json:"seq"`
	Members  map[string]WatchPartyMemberInfo `json:"members"`
}

// WatchPartyRequest — тело POST /api/wp/{id}.
type WatchPartyRequest struct {
	Nick     string  `json:"nick"`
	Action   string  `json:"action"`
	Progress int     `json:"progress"`
	Position float64 `json:"position"`
}

func (p *P2PManager) watchPartyRequest(method, fileID string, body *WatchPartyRequest) (WatchPartySnapshot, error) {
	var snap WatchPartySnapshot
	base, token := p.apiBase()
	if base == "" {
		return snap, errors.New("не настроен адрес файлового сервера")
	}
	fileID = strings.TrimSpace(fileID)
	if fileID == "" || strings.ContainsAny(fileID, "/\\") {
		return snap, errors.New("некорректный ID файла")
	}

	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return snap, err
		}
		reqBody = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, base+"/api/wp/"+url.PathEscape(fileID), reqBody)
	if err != nil {
		return snap, err
	}
	req.Header.Set("X-Auth-Token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return snap, fmt.Errorf("сервер файлов недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			p.notifyUnauthorized()
		}
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return snap, fmt.Errorf("сервер файлов ответил %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&snap); err != nil {
		return snap, fmt.Errorf("некорректный ответ Watch Party: %w", err)
	}
	if snap.Members == nil {
		snap.Members = make(map[string]WatchPartyMemberInfo)
	}
	return snap, nil
}

// FetchWatchParty запрашивает актуальное состояние Watch Party.
func (p *P2PManager) FetchWatchParty(fileID string) (WatchPartySnapshot, error) {
	return p.watchPartyRequest(http.MethodGet, fileID, nil)
}

// PostWatchParty отправляет действие Watch Party и возвращает обновлённый снимок.
func (p *P2PManager) PostWatchParty(fileID string, req WatchPartyRequest) (WatchPartySnapshot, error) {
	return p.watchPartyRequest(http.MethodPost, fileID, &req)
}

// FetchFiles запрашивает список файлов комнаты для ленты чата.
func (p *P2PManager) FetchFiles(channelID uint32) ([]FileMeta, error) {
	base, token := p.apiBase()
	if base == "" {
		return nil, errors.New("не настроен адрес файлового сервера")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	rawURL := base + "/api/files?channel=" + strconv.FormatUint(uint64(channelID), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Auth-Token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("сервер файлов недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			p.notifyUnauthorized()
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("сервер файлов ответил %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var files []FileMeta
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&files); err != nil {
		return nil, fmt.Errorf("некорректный ответ сервера файлов: %w", err)
	}
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].CreatedAt.Equal(files[j].CreatedAt) {
			return files[i].ID < files[j].ID
		}
		return files[i].CreatedAt.Before(files[j].CreatedAt)
	})
	return files, nil
}

// FetchMeta запрашивает метаданные файла и список живых P2P-сидов.
func (p *P2PManager) FetchMeta(id string) (FileMeta, []string, error) {
	base, token := p.apiBase()
	if base == "" {
		return FileMeta{}, nil, errors.New("не настроен адрес файлового сервера")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/meta/"+url.PathEscape(id), nil)
	if err != nil {
		return FileMeta{}, nil, err
	}
	req.Header.Set("X-Auth-Token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return FileMeta{}, nil, fmt.Errorf("сервер файлов недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			p.notifyUnauthorized()
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return FileMeta{}, nil, fmt.Errorf("сервер файлов ответил %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var mr fileMetaResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&mr); err != nil {
		return FileMeta{}, nil, fmt.Errorf("некорректный ответ сервера файлов: %w", err)
	}
	if mr.ID == "" {
		return FileMeta{}, nil, errors.New("сервер файлов вернул пустые метаданные")
	}
	if mr.ChunkSize <= 0 {
		mr.ChunkSize = fileChunkSizeDefault
	}
	p.registerMetaWithToken(mr.FileMeta, false, mr.P2PToken)
	return mr.FileMeta, mr.Seeds, nil
}

const (
	uploadProgressInterval = 150 * time.Millisecond
	uploadProgressPctStep  = int64(1)
)

// progressReader вызывает onProgress по мере чтения файла при отправке.
// Счётчик отправленных байт атомарный; колбэк вызывается не чаще раза в
// 150 мс и только когда процент прогресса вырос хотя бы на 1.
type progressReader struct {
	r          io.Reader
	total      int64
	sentBytes  atomic.Int64
	lastCall   time.Time
	lastPct    int64
	onProgress func(sent, total int64)
}

func (pr *progressReader) Read(p []byte) (int, error) {
	n, err := pr.r.Read(p)
	if n > 0 {
		sent := pr.sentBytes.Add(int64(n))
		if pr.onProgress != nil {
			pct := int64(0)
			if pr.total > 0 {
				pct = sent * 100 / pr.total
				if pct > 100 {
					pct = 100
				}
			}
			if pct-pr.lastPct >= uploadProgressPctStep {
				now := time.Now()
				if pr.lastCall.IsZero() || now.Sub(pr.lastCall) >= uploadProgressInterval {
					pr.lastCall = now
					pr.lastPct = pct
					pr.onProgress(sent, pr.total)
				}
			}
		}
	}
	return n, err
}

// UploadFile потоково отправляет файл на FileServer, сообщая прогресс 0–100%,
// а затем сохраняет копию в ./downloads/<id>_<Name> и начинает раздавать его.
func (p *P2PManager) UploadFile(ctx context.Context, localPath string, channelID uint32, sender string, onProgress func(sent, total int64)) (*FileMeta, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	base, token := p.apiBase()
	if base == "" {
		return nil, errors.New("не настроен адрес файлового сервера")
	}
	f, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, errors.New("нельзя отправить папку")
	}
	total := info.Size()
	name := filepath.Base(localPath)

	q := url.Values{}
	q.Set("name", name)
	q.Set("channel", strconv.FormatUint(uint64(channelID), 10))
	q.Set("sender", strings.TrimSpace(sender))
	pr := &progressReader{r: f, total: total, onProgress: onProgress}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/upload?"+q.Encode(), pr)
	if err != nil {
		return nil, err
	}
	req.ContentLength = total
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Auth-Token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("не удалось отправить файл: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			p.notifyUnauthorized()
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("сервер отклонил загрузку (%s): %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var meta FileMeta
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&meta); err != nil {
		return nil, fmt.Errorf("некорректный ответ сервера файлов: %w", err)
	}
	if meta.ID == "" {
		return nil, errors.New("сервер файлов не вернул ID файла")
	}
	if meta.ChunkSize <= 0 {
		meta.ChunkSize = fileChunkSizeDefault
	}
	meta.Name = safeLocalName(meta.Name)

	copied := true
	if err := p.cacheLocalCopy(&meta, localPath); err != nil {
		log.Printf("не удалось сохранить локальную копию %s: %v", meta.ID, err)
		copied = false
	}
	p.registerMeta(meta, copied)
	p.triggerAnnounce()
	return &meta, nil
}

// cacheLocalCopy копирует файл в ./downloads/<id>_<Name>.
func (p *P2PManager) cacheLocalCopy(meta *FileMeta, srcPath string) error {
	if err := os.MkdirAll(p.dir, 0o755); err != nil {
		return err
	}
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()

	dstPath := p.dataPath(meta)
	tmpPath := dstPath + ".copy"
	dst, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	buf := make([]byte, fileCopyBuffer)
	if _, err := io.CopyBuffer(dst, src, buf); err != nil {
		_ = dst.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// ---------- Гибридное P2P-скачивание ----------

func chunkRange(meta *FileMeta, index int) (offset, length int64) {
	cs := int64(meta.ChunkSize)
	if cs <= 0 {
		cs = fileChunkSizeDefault
	}
	offset = int64(index) * cs
	length = cs
	if offset+length > meta.Size {
		length = meta.Size - offset
	}
	if length < 0 {
		length = 0
	}
	return offset, length
}

// DownloadFile скачивает недостающие чанки файла в ./downloads/<id>_<Name>:
// в несколько потоков, с P2P-сидов и резервного WebSeed FileServer.
func (p *P2PManager) DownloadFile(ctx context.Context, id string, onProgress func(done, total int64, speedMBps float64)) (*FileMeta, error) {
	if strings.TrimSpace(id) == "" {
		return nil, errors.New("пустой ID файла")
	}

	p.activeMu.Lock()
	if p.active[id] {
		p.activeMu.Unlock()
		return nil, errors.New("файл уже скачивается")
	}
	p.active[id] = true
	p.activeMu.Unlock()
	defer func() {
		p.activeMu.Lock()
		delete(p.active, id)
		p.activeMu.Unlock()
	}()

	base, token := p.apiBase()
	if base == "" {
		return nil, errors.New("не настроен адрес файлового сервера")
	}

	meta, seeds, err := p.FetchMeta(id)
	if err != nil {
		if p.IsComplete(id) {
			if localMeta, ok := p.getStateMeta(id); ok {
				if onProgress != nil {
					onProgress(localMeta.Size, localMeta.Size, 0)
				}
				return &localMeta, nil
			}
		}
		return nil, err
	}
	p2pToken := p.getP2PToken(id)
	if meta.Size < 0 {
		return nil, errors.New("некорректный размер файла")
	}
	if meta.ChunkSize <= 0 {
		meta.ChunkSize = fileChunkSizeDefault
	}
	if p.IsComplete(id) {
		if onProgress != nil {
			onProgress(meta.Size, meta.Size, 0)
		}
		return &meta, nil
	}

	if err := os.MkdirAll(p.dir, 0o755); err != nil {
		return nil, err
	}
	path := p.dataPath(&meta)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("не удалось открыть файл для записи: %w", err)
	}
	closeFile := true
	defer func() {
		if closeFile {
			_ = f.Close()
		}
	}()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	// Пустой файл: просто создаём и помечаем готовым.
	if meta.Size == 0 {
		_ = f.Truncate(0)
		_ = f.Sync()
		_ = f.Close()
		closeFile = false
		p.registerMeta(meta, true)
		p.triggerAnnounce()
		if onProgress != nil {
			onProgress(0, 0, 0)
		}
		return &meta, nil
	}

	// Если размер на диске не совпадает с ожидаемым, начинаем загрузку заново.
	p.stateMu.Lock()
	st := p.states[id]
	if st == nil {
		st = &localFileState{Meta: meta, chunkSet: make(map[int]bool)}
		p.states[id] = st
	}
	if st.chunkSet == nil {
		st.chunkSet = make(map[int]bool, len(st.Chunks))
		for _, idx := range st.Chunks {
			st.chunkSet[idx] = true
		}
	}
	if info.Size() != meta.Size {
		st.Complete = false
		st.Chunks = nil
		st.chunkSet = make(map[int]bool)
		if err := f.Truncate(meta.Size); err != nil {
			p.stateMu.Unlock()
			return nil, fmt.Errorf("не удалось подготовить файл: %w", err)
		}
	}
	st.Meta = meta
	var missing []int
	for i := range meta.ChunkHashes {
		if !st.chunkSet[i] {
			missing = append(missing, i)
		}
	}
	_ = p.saveStateNowLocked(st)
	p.stateMu.Unlock()

	// Все чанки уже на месте.
	if len(missing) == 0 {
		_ = f.Sync()
		_ = f.Close()
		closeFile = false
		p.stateMu.Lock()
		if st := p.states[id]; st != nil {
			st.Complete = true
			_ = p.saveStateNowLocked(st)
		}
		p.stateMu.Unlock()
		p.triggerAnnounce()
		if onProgress != nil {
			onProgress(meta.Size, meta.Size, 0)
		}
		return &meta, nil
	}

	// Сколько байт уже скачано ранее (для прогресса и скорости).
	var initialDone int64
	p.stateMu.Lock()
	if st := p.states[id]; st != nil {
		for idx := range st.chunkSet {
			_, ln := chunkRange(&meta, idx)
			initialDone += ln
		}
	}
	p.stateMu.Unlock()

	var doneBytes atomic.Int64
	doneBytes.Store(initialDone)
	startedAt := time.Now()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	reportProgress := func() {
		if onProgress == nil {
			return
		}
		done := doneBytes.Load()
		elapsed := time.Since(startedAt).Seconds()
		speed := 0.0
		if elapsed > 0 {
			speed = float64(done-initialDone) / elapsed / (1024 * 1024)
		}
		onProgress(done, meta.Size, speed)
	}
	if onProgress != nil {
		onProgress(initialDone, meta.Size, 0)
	}

	progressStop := make(chan struct{})
	var progressWG sync.WaitGroup
	if onProgress != nil {
		progressWG.Add(1)
		go func() {
			defer progressWG.Done()
			ticker := time.NewTicker(150 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-progressStop:
					return
				case <-ticker.C:
					reportProgress()
				}
			}
		}()
	}

	var wg sync.WaitGroup
	var errOnce sync.Once
	var firstErr error
	var failedSeeds sync.Map

	jobs := make(chan int)
	for i := 0; i < fileDownloadWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if runCtx.Err() != nil {
					return
				}
				data, fetchErr := p.fetchChunk(runCtx, base, token, p2pToken, &meta, seeds, idx, &failedSeeds)
				if fetchErr != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("чанк %d: %w", idx, fetchErr)
						cancel()
					})
					return
				}
				off, _ := chunkRange(&meta, idx)
				if _, writeErr := f.WriteAt(data, off); writeErr != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("запись чанка %d: %w", idx, writeErr)
						cancel()
					})
					return
				}
				doneBytes.Add(int64(len(data)))
				p.markChunk(&meta, idx)
			}
		}()
	}

	go func() {
		defer close(jobs)
		for _, idx := range missing {
			select {
			case jobs <- idx:
			case <-runCtx.Done():
				return
			}
		}
	}()
	wg.Wait()
	close(progressStop)
	progressWG.Wait()

	if firstErr != nil {
		closeFile = false
		_ = f.Close()
		return nil, firstErr
	}

	if err := f.Sync(); err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		closeFile = false
		return nil, err
	}
	closeFile = false

	p.stateMu.Lock()
	if st := p.states[id]; st != nil {
		st.Complete = true
		st.Meta = meta
		_ = p.saveStateNowLocked(st)
	}
	p.stateMu.Unlock()
	p.triggerAnnounce()

	finalSpeed := 0.0
	if elapsed := time.Since(startedAt).Seconds(); elapsed > 0 {
		finalSpeed = float64(meta.Size-initialDone) / elapsed / (1024 * 1024)
	}
	if onProgress != nil {
		onProgress(meta.Size, meta.Size, finalSpeed)
	}
	return &meta, nil
}

// markChunk запоминает успешно записанный на диск чанк.
func (p *P2PManager) markChunk(meta *FileMeta, idx int) {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	st := p.states[meta.ID]
	if st == nil {
		return
	}
	if st.chunkSet == nil {
		st.chunkSet = make(map[int]bool, len(st.Chunks))
		for _, i := range st.Chunks {
			st.chunkSet[i] = true
		}
	}
	if !st.chunkSet[idx] {
		st.chunkSet[idx] = true
		st.Chunks = append(st.Chunks, idx)
		sort.Ints(st.Chunks)
	}
	if len(st.chunkSet) >= len(meta.ChunkHashes) {
		st.Complete = true
		_ = p.saveStateNowLocked(st)
		return
	}
	p.markStateDirtyLocked(st)
}

// chunkHTTPError — ошибка HTTP-статуса при получении чанка.
type chunkHTTPError struct {
	code int
}

func (e *chunkHTTPError) Error() string {
	return fmt.Sprintf("HTTP %d", e.code)
}

// fetchChunk пытается получить чанк сначала с живых P2P-сидов (в порядке
// круглой робин-очереди), а затем с FileServer как резервного WebSeed.
func (p *P2PManager) fetchChunk(ctx context.Context, base, token, p2pToken string, meta *FileMeta, seeds []string, index int, failedSeeds *sync.Map) ([]byte, error) {
	_, length := chunkRange(meta, index)
	wantHash := ""
	if index >= 0 && index < len(meta.ChunkHashes) {
		wantHash = strings.ToLower(meta.ChunkHashes[index])
	}
	seedToken := strings.TrimSpace(p2pToken)
	if seedToken == "" {
		seedToken = token
	}

	type chunkSource struct {
		url    string
		token  string
		isSeed bool
		seed   string
	}
	sources := make([]chunkSource, 0, len(seeds)+1)
	if n := len(seeds); n > 0 {
		for i := 0; i < n; i++ {
			seed := strings.TrimSpace(seeds[(index+i)%n])
			if seed == "" {
				continue
			}
			if failedSeeds != nil {
				if _, bad := failedSeeds.Load(seed); bad {
					continue
				}
			}
			sources = append(sources, chunkSource{
				url:    "http://" + seed + "/p2p/chunk/" + url.PathEscape(meta.ID) + "/" + strconv.Itoa(index),
				token:  seedToken,
				isSeed: true,
				seed:   seed,
			})
		}
	}
	// Главный сервер — надёжный WebSeed-источник.
	sources = append(sources, chunkSource{
		url:   base + "/api/chunk/" + url.PathEscape(meta.ID) + "/" + strconv.Itoa(index),
		token: token,
	})

	var lastErr error
	for _, src := range sources {
		if ctx.Err() != nil {
			break
		}
		attemptCtx := ctx
		var cancel context.CancelFunc
		if src.isSeed {
			// Недоступный пир не должен надолго задерживать переход к следующему источнику.
			attemptCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
		}
		data, err := p.downloadChunkURL(attemptCtx, src.url, src.token, length, wantHash)
		if cancel != nil {
			cancel()
		}
		if err == nil {
			return data, nil
		}
		lastErr = err
		if src.isSeed && failedSeeds != nil {
			// 404/416 означают лишь, что у пира нет этого чанка (частичная раздача),
			// а сетевые ошибки, отказ авторизации или битый SHA256 — что сид бесполезен.
			var httpErr *chunkHTTPError
			if !errors.As(err, &httpErr) || (httpErr.code != http.StatusNotFound && httpErr.code != http.StatusRequestedRangeNotSatisfiable) {
				failedSeeds.Store(src.seed, true)
			}
		}
		_ = src
	}
	if lastErr == nil {
		lastErr = errors.New("нет доступных источников чанка")
	}
	return nil, lastErr
}

// downloadChunkURL скачивает один чанк, проверяя его размер и SHA256.
func (p *P2PManager) downloadChunkURL(ctx context.Context, rawURL, token string, expected int64, wantHash string) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Auth-Token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, &chunkHTTPError{code: resp.StatusCode}
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, expected+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != expected {
		return nil, fmt.Errorf("неверный размер чанка: получено %d из %d байт", len(data), expected)
	}
	if wantHash != "" {
		sum := sha256.Sum256(data)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), wantHash) {
			return nil, errors.New("несовпадение SHA256 чанка")
		}
	}
	return data, nil
}

// GenerateAndUploadThumb вырезает кадр на 1-й секунде видео через ffmpeg и загружает на сервер.
func (p *P2PManager) GenerateAndUploadThumb(ctx context.Context, id, videoPath string) {
	base, token := p.apiBase()
	if base == "" || id == "" || strings.ContainsAny(id, "/\\.") {
		return
	}
	ffmpegPath, err := getBinaryPath("ffmpeg.exe")
	if err != nil {
		return
	}
	tmpThumb := filepath.Join(os.TempDir(), "md_thumb_"+id+".jpg")
	defer os.Remove(tmpThumb)

	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-y", "-loglevel", "quiet",
		"-ss", "00:00:01",
		"-i", videoPath,
		"-vframes", "1",
		"-vf", "scale=320:-1",
		"-q:v", "5",
		tmpThumb,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Run(); err != nil {
		// Если ролик короче 1 секунды — пробуем взять самый первый кадр
		cmd0 := exec.CommandContext(ctx, ffmpegPath,
			"-y", "-loglevel", "quiet",
			"-i", videoPath,
			"-vframes", "1",
			"-vf", "scale=320:-1",
			"-q:v", "5",
			tmpThumb,
		)
		cmd0.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		if err0 := cmd0.Run(); err0 != nil {
			return
		}
	}
	data, err := os.ReadFile(tmpThumb)
	if err != nil || len(data) == 0 {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/thumb/"+id, bytes.NewReader(data))
	if err != nil {
		return
	}
	req.Header.Set("X-Auth-Token", token)
	resp, err := p.httpClient.Do(req)
	if err == nil {
		if resp.StatusCode == http.StatusUnauthorized {
			p.notifyUnauthorized()
		}
		_ = resp.Body.Close()
	}
}

// GenerateAndUploadImageThumb делает JPEG-превью изображения шириной 320px
// средствами Go (декодирование, масштабирование, кодирование) и загружает на сервер.
func (p *P2PManager) GenerateAndUploadImageThumb(ctx context.Context, id, imagePath string) {
	base, token := p.apiBase()
	if base == "" || id == "" || strings.ContainsAny(id, "/\\.") {
		return
	}
	f, err := os.Open(imagePath)
	if err != nil {
		return
	}
	img, _, err := image.Decode(f)
	_ = f.Close()
	if err != nil {
		return
	}
	bounds := img.Bounds()
	srcW, srcH := bounds.Dx(), bounds.Dy()
	if srcW <= 0 || srcH <= 0 {
		return
	}
	const thumbWidth = 320
	thumbHeight := (srcH*thumbWidth + srcW/2) / srcW
	if thumbHeight < 1 {
		thumbHeight = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, thumbWidth, thumbHeight))
	xdraw.BiLinear.Scale(dst, dst.Bounds(), img, bounds, xdraw.Over, nil)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 75}); err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/thumb/"+id, bytes.NewReader(buf.Bytes()))
	if err != nil {
		return
	}
	req.Header.Set("X-Auth-Token", token)
	resp, err := p.httpClient.Do(req)
	if err == nil {
		if resp.StatusCode == http.StatusUnauthorized {
			p.notifyUnauthorized()
		}
		_ = resp.Body.Close()
	}
}

// FetchThumb загружает JPEG-превью видео с сервера.
func (p *P2PManager) FetchThumb(id string) ([]byte, error) {
	base, token := p.apiBase()
	if base == "" {
		return nil, errors.New("no server")
	}
	req, err := http.NewRequest(http.MethodGet, base+"/api/thumb/"+id, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Auth-Token", token)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			p.notifyUnauthorized()
		}
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 512*1024))
}
