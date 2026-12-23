// Command fileserver — лёгкий HTTPS-сервер файлов и WebSeed для MiniDiscord.
//
// Запускается рядом с mumble-server.exe и mediamtx.exe на мини-ПК:
//
//	fileserver.exe -token secret
//
// Умеет принимать файлы потоково, хранить их чанками по 1 МБ с SHA256,
// отдавать чанки как надёжный WebSeed-источник и собирать адреса живых
// P2P-сидов (TTL 60 секунд). Старые файлы удаляются раз в час.
package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"hash"
	"io"
	"log"
	"math"
	"math/big"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	chunkSize  = 1 << 20 // 1 МБ
	seedTTL    = 60 * time.Second
	copyBuffer = 64 * 1024
	wpIdleTTL  = 3 * time.Hour
)

// FileMeta — метаданные загруженного файла (хранятся в uploads/<id>.json).
type FileMeta struct {
	ID          string    `json:"ID"`
	Name        string    `json:"Name"`
	Size        int64     `json:"Size"`
	ChunkSize   int       `json:"ChunkSize"`
	ChunkHashes []string  `json:"ChunkHashes"`
	CreatedAt   time.Time `json:"CreatedAt"`
	DiskName    string    `json:"DiskName"`
	ChannelID   uint32    `json:"ChannelID"`
	Sender      string    `json:"Sender"`
}

// fileListEntry — элемент ответа GET /api/files?channel=<id>.
type fileListEntry struct {
	ID        string    `json:"ID"`
	Name      string    `json:"Name"`
	Size      int64     `json:"Size"`
	Sender    string    `json:"Sender"`
	ChannelID uint32    `json:"ChannelID"`
	CreatedAt time.Time `json:"CreatedAt"`
}

// wpMember — состояние участника совместного просмотра на сервере.
type wpMember struct {
	Nick     string `json:"nick"`
	Progress int    `json:"progress"`
	Ready    bool   `json:"ready"`
}

// wpState — серверное состояние Watch Party для одного файла.
type wpState struct {
	Active    bool
	Host      string
	Playing   bool
	Position  float64
	UpdatedAt time.Time
	LastSeen  time.Time
	Seq       int64
	Members   map[string]*wpMember
}

// wpSnapshot — ответ GET/POST /api/wp/{id}.
type wpSnapshot struct {
	Active   bool                 `json:"active"`
	Host     string               `json:"host"`
	Playing  bool                 `json:"playing"`
	Position float64              `json:"position"`
	Seq      int64                `json:"seq"`
	Members  map[string]*wpMember `json:"members"`
}

// wpRequest — тело POST /api/wp/{id}.
type wpRequest struct {
	Nick     string  `json:"nick"`
	Action   string  `json:"action"`
	Progress int     `json:"progress"`
	Position float64 `json:"position"`
}

// metaResponse — ответ /api/meta/{id}: метаданные плюс живые P2P-сиды.
type metaResponse struct {
	FileMeta
	Seeds []string `json:"Seeds"`
}

// serverConfig — настройки fileserver.json.
type serverConfig struct {
	Token        string `json:"token"`
	MaxStorageMB int64  `json:"max_storage_mb"`
}

// fileServer хранит метаданные и сидов в памяти, а файлы — на диске.
type fileServer struct {
	token        string
	uploadsDir   string
	ttl          time.Duration
	configPath   string
	maxStorageMB int64

	mu    sync.Mutex
	files map[string]*FileMeta
	seeds map[string]map[string]time.Time

	wpMu         sync.Mutex
	watchParties map[string]*wpState
}

func main() {
	log.SetFlags(log.LstdFlags)

	addr := flag.String("addr", ":8443", "адрес HTTPS-сервера")
	dir := flag.String("dir", ".", "рабочая папка (uploads, сертификаты)")
	tokenFlag := flag.String("token", "", "токен X-Auth-Token (иначе fileserver.json или случайный)")
	ttl := flag.Duration("ttl", 48*time.Hour, "срок хранения файлов")
	maxStorageFlag := flag.Int64("max-storage-mb", 0, "лимит хранилища в МБ (0 — без лимита; иначе из fileserver.json)")
	flag.Parse()
	maxStorageSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "max-storage-mb" {
			maxStorageSet = true
		}
	})
	if maxStorageSet && *maxStorageFlag < 0 {
		log.Fatalf("лимит хранилища не может быть отрицательным")
	}

	base, err := filepath.Abs(*dir)
	if err != nil {
		log.Fatalf("не удалось определить рабочую папку: %v", err)
	}
	uploadsDir := filepath.Join(base, "uploads")
	if err := os.MkdirAll(uploadsDir, 0o755); err != nil {
		log.Fatalf("не удалось создать %s: %v", uploadsDir, err)
	}

	certPath := filepath.Join(base, "server_cert.pem")
	keyPath := filepath.Join(base, "server_key.pem")
	if err := ensureCert(certPath, keyPath); err != nil {
		log.Fatalf("не удалось подготовить сертификат: %v", err)
	}

	token, source := resolveToken(*tokenFlag, base)
	if source == "generated" {
		log.Printf("сгенерирован случайный токен: %s", token)
	} else {
		log.Printf("токен взят из %s: %s", source, token)
	}

	cfgPath := filepath.Join(base, "fileserver.json")
	srvCfg := loadServerConfig(cfgPath)
	maxStorageMB := srvCfg.MaxStorageMB
	if maxStorageSet {
		maxStorageMB = *maxStorageFlag
	}
	if maxStorageMB < 0 {
		maxStorageMB = 0
	}
	srvCfg.Token = token
	srvCfg.MaxStorageMB = maxStorageMB
	if err := saveServerConfig(cfgPath, srvCfg); err != nil {
		log.Printf("не удалось сохранить %s: %v", cfgPath, err)
	}
	if maxStorageMB > 0 {
		log.Printf("лимит хранилища: %d МБ", maxStorageMB)
	} else {
		log.Printf("лимит хранилища: без лимита")
	}

	s := &fileServer{
		token:        token,
		uploadsDir:   uploadsDir,
		ttl:          *ttl,
		configPath:   cfgPath,
		maxStorageMB: maxStorageMB,
		files:        make(map[string]*FileMeta),
		seeds:        make(map[string]map[string]time.Time),
		watchParties: make(map[string]*wpState),
	}
	s.loadMeta()
	s.enforceStorageLimit()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.runConsole(ctx)
	go s.cleanupLoop(ctx)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           s,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("fileserver слушает https://%s (каталог %s)", *addr, base)
	if err := srv.ListenAndServeTLS(certPath, keyPath); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("сервер остановлен: %v", err)
	}
	log.Printf("fileserver остановлен")
}

// ---------- HTTP ----------

func (s *fileServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	switch {
	case r.URL.Path == "/api/upload":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleUpload(w, r)
	case r.URL.Path == "/api/files":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleFiles(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/wp/"):
		s.handleWatchParty(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/meta/"):
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleMeta(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleChunk(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/thumb/"):
		s.handleThumb(w, r)
	case r.URL.Path == "/api/announce":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleAnnounce(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *fileServer) authorized(r *http.Request) bool {
	got := r.Header.Get("X-Auth-Token")
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

// handleUpload потоково принимает файл и сохраняет его чанками по 1 МБ.
// Имя можно передать в ?name=..., заголовке X-File-Name или multipart-частью.
func (s *fileServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = strings.TrimSpace(r.Header.Get("X-File-Name"))
	}

	body := io.Reader(r.Body)
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && strings.HasPrefix(mediaType, "multipart/") {
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "bad multipart: "+err.Error(), http.StatusBadRequest)
			return
		}
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, "bad multipart: "+err.Error(), http.StatusBadRequest)
				return
			}
			if part.FileName() != "" {
				if name == "" {
					name = part.FileName()
				}
				body = part
				break
			}
		}
		if body == r.Body {
			http.Error(w, "multipart: нет файловой части", http.StatusBadRequest)
			return
		}
	}

	name = sanitizeName(name)
	if name == "" {
		name = "file"
	}

	channelID := uint32(0)
	if raw := strings.TrimSpace(r.URL.Query().Get("channel")); raw != "" {
		parsed, parseErr := strconv.ParseUint(raw, 10, 32)
		if parseErr != nil {
			http.Error(w, "bad channel", http.StatusBadRequest)
			return
		}
		channelID = uint32(parsed)
	}
	sender := strings.TrimSpace(r.URL.Query().Get("sender"))
	if rs := []rune(sender); len(rs) > 64 {
		sender = string(rs[:64])
	}

	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		id = randomID()
	} else if !validID(id) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	if s.getFile(id) != nil {
		http.Error(w, "file already exists", http.StatusConflict)
		return
	}

	diskName := id + "_" + name
	finalPath := filepath.Join(s.uploadsDir, diskName)
	tmpPath := finalPath + ".part"

	f, err := os.Create(tmpPath)
	if err != nil {
		http.Error(w, "cannot create file", http.StatusInternalServerError)
		return
	}

	hasher := newChunkHasher(chunkSize)
	size, copyErr := io.CopyBuffer(io.MultiWriter(f, hasher), body, make([]byte, copyBuffer))
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmpPath)
		http.Error(w, "upload failed: "+copyErr.Error(), http.StatusInternalServerError)
		return
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		http.Error(w, "cannot finish file", http.StatusInternalServerError)
		return
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		http.Error(w, "cannot save file", http.StatusInternalServerError)
		return
	}

	meta := &FileMeta{
		ID:          id,
		Name:        name,
		Size:        size,
		ChunkSize:   chunkSize,
		ChunkHashes: hasher.Finish(),
		CreatedAt:   time.Now().UTC(),
		DiskName:    diskName,
		ChannelID:   channelID,
		Sender:      sender,
	}
	if err := s.saveMeta(meta); err != nil {
		_ = os.Remove(finalPath)
		http.Error(w, "cannot save metadata", http.StatusInternalServerError)
		return
	}
	s.enforceStorageLimit()

	log.Printf("upload: %s (%s, %d байт, чанков: %d) от %s", id, name, size, len(meta.ChunkHashes), remoteIP(r))
	writeJSON(w, http.StatusOK, meta)
}

// handleFiles отдаёт список файлов комнаты для ленты чата.
// GET /api/files?channel=<id> возвращает JSON-массив, отсортированный по CreatedAt.
func (s *fileServer) handleFiles(w http.ResponseWriter, r *http.Request) {
	channelID := uint32(0)
	if raw := strings.TrimSpace(r.URL.Query().Get("channel")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			http.Error(w, "bad channel", http.StatusBadRequest)
			return
		}
		channelID = uint32(parsed)
	}

	s.mu.Lock()
	list := make([]fileListEntry, 0)
	for _, meta := range s.files {
		if meta == nil || meta.ChannelID != channelID {
			continue
		}
		list = append(list, fileListEntry{
			ID:        meta.ID,
			Name:      meta.Name,
			Size:      meta.Size,
			Sender:    meta.Sender,
			ChannelID: meta.ChannelID,
			CreatedAt: meta.CreatedAt,
		})
	}
	s.mu.Unlock()

	sort.SliceStable(list, func(i, j int) bool {
		if list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].ID < list[j].ID
		}
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
	writeJSON(w, http.StatusOK, list)
}

// handleWatchParty обслуживает GET/POST /api/wp/{id}.
func (s *fileServer) handleWatchParty(w http.ResponseWriter, r *http.Request) {
	fileID := strings.TrimPrefix(r.URL.Path, "/api/wp/")
	if !validID(fileID) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.wpMu.Lock()
		st := s.watchParties[fileID]
		if st != nil && st.Active && len(st.Members) > 0 {
			st.LastSeen = time.Now()
		}
		snap := watchPartySnapshotLocked(st)
		s.wpMu.Unlock()
		writeJSON(w, http.StatusOK, snap)
	case http.MethodPost:
		var req wpRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		req.Nick = strings.TrimSpace(req.Nick)
		if rs := []rune(req.Nick); len(rs) > 64 {
			req.Nick = string(rs[:64])
		}
		req.Action = strings.ToLower(strings.TrimSpace(req.Action))
		if req.Nick == "" || req.Action == "" {
			http.Error(w, "nick and action required", http.StatusBadRequest)
			return
		}
		if math.IsNaN(req.Position) || math.IsInf(req.Position, 0) || req.Position < 0 {
			req.Position = 0
		}
		if req.Progress < 0 {
			req.Progress = 0
		}
		if req.Progress > 100 {
			req.Progress = 100
		}

		s.wpMu.Lock()
		st, status, errMsg := s.applyWatchPartyActionLocked(fileID, req)
		var snap wpSnapshot
		if errMsg == "" {
			snap = watchPartySnapshotLocked(st)
		}
		s.wpMu.Unlock()

		if errMsg != "" {
			http.Error(w, errMsg, status)
			return
		}
		writeJSON(w, http.StatusOK, snap)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *fileServer) applyWatchPartyActionLocked(fileID string, req wpRequest) (*wpState, int, string) {
	st := s.watchParties[fileID]
	now := time.Now()

	ensureState := func() *wpState {
		if st == nil {
			st = &wpState{Members: make(map[string]*wpMember)}
			s.watchParties[fileID] = st
		}
		if st.Members == nil {
			st.Members = make(map[string]*wpMember)
		}
		return st
	}
	ensureMember := func(progress int) *wpMember {
		m := st.Members[req.Nick]
		if m == nil {
			m = &wpMember{Nick: req.Nick}
			st.Members[req.Nick] = m
		}
		m.Nick = req.Nick
		m.Progress = progress
		m.Ready = progress >= 100
		return m
	}

	switch req.Action {
	case "create":
		// Пользователь может участвовать только в одном Watch Party:
		// исключаем его из всех остальных активных комнат.
		s.detachNickFromOtherWatchPartiesLocked(fileID, req.Nick, now)
		st = ensureState()
		st.Active = true
		st.Host = req.Nick
		st.Playing = false
		st.Position = 0
		st.UpdatedAt = now
		st.LastSeen = now
		st.Members = make(map[string]*wpMember)
		ensureMember(req.Progress)
		st.Seq++
	case "join":
		s.detachNickFromOtherWatchPartiesLocked(fileID, req.Nick, now)
		st = ensureState()
		if !st.Active || len(st.Members) == 0 {
			st.Active = true
			st.Playing = false
			st.Position = 0
			st.UpdatedAt = now
		}
		if st.Host == "" {
			st.Host = req.Nick
		}
		ensureMember(req.Progress)
		st.LastSeen = now
		st.Seq++
	case "progress":
		if st == nil || !st.Active {
			st = ensureState()
			st.Seq++
			return st, http.StatusOK, ""
		}
		ensureMember(req.Progress)
		st.LastSeen = now
		st.Seq++
	case "leave":
		if st == nil {
			return &wpState{Members: make(map[string]*wpMember)}, http.StatusOK, ""
		}
		s.removeWatchPartyMemberLocked(fileID, st, req.Nick, now)
	case "play":
		st = ensureState()
		st.Active = true
		if st.Host == "" {
			st.Host = req.Nick
		}
		ensureMember(req.Progress)
		st.Playing = true
		st.Position = req.Position
		st.UpdatedAt = now
		st.LastSeen = now
		st.Seq++
	case "pause":
		st = ensureState()
		st.Active = true
		if st.Host == "" {
			st.Host = req.Nick
		}
		ensureMember(req.Progress)
		st.Playing = false
		st.Position = req.Position
		st.UpdatedAt = now
		st.LastSeen = now
		st.Seq++
	case "seek":
		st = ensureState()
		st.Active = true
		if st.Host == "" {
			st.Host = req.Nick
		}
		ensureMember(req.Progress)
		st.Position = req.Position
		st.UpdatedAt = now
		st.LastSeen = now
		st.Seq++
	default:
		return st, http.StatusBadRequest, "unknown action"
	}
	return st, http.StatusOK, ""
}

// removeWatchPartyMemberLocked удаляет участника из комнаты Watch Party:
// при пустой комнате деактивирует и удаляет её, иначе при необходимости
// передаёт роль хоста другому участнику.
func (s *fileServer) removeWatchPartyMemberLocked(fileID string, st *wpState, nick string, now time.Time) {
	if st == nil || st.Members == nil {
		return
	}
	delete(st.Members, nick)
	st.LastSeen = now
	if len(st.Members) == 0 {
		if cur, ok := s.watchParties[fileID]; ok && cur == st {
			delete(s.watchParties, fileID)
		}
		st.Active = false
		st.Host = ""
		st.Playing = false
		st.Position = 0
		st.UpdatedAt = now
	} else if st.Host == nick {
		names := make([]string, 0, len(st.Members))
		for name := range st.Members {
			names = append(names, name)
		}
		sort.Strings(names)
		st.Host = names[0]
	}
	st.Seq++
}

// detachNickFromOtherWatchPartiesLocked исключает пользователя из всех остальных
// активных комнат Watch Party при создании/входе в новый совместный просмотр.
func (s *fileServer) detachNickFromOtherWatchPartiesLocked(exceptFileID, nick string, now time.Time) {
	for id, other := range s.watchParties {
		if id == exceptFileID || other == nil || !other.Active || other.Members == nil {
			continue
		}
		if _, ok := other.Members[nick]; !ok {
			continue
		}
		s.removeWatchPartyMemberLocked(id, other, nick, now)
	}
}

func watchPartySnapshotLocked(st *wpState) wpSnapshot {
	snap := wpSnapshot{
		Members: make(map[string]*wpMember),
	}
	if st == nil {
		return snap
	}
	snap.Seq = st.Seq
	if !st.Active || len(st.Members) == 0 {
		return snap
	}
	snap.Active = true
	snap.Host = st.Host
	snap.Playing = st.Playing
	pos := st.Position
	if st.Playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds()
	}
	if pos < 0 || math.IsNaN(pos) || math.IsInf(pos, 0) {
		pos = 0
	}
	snap.Position = pos
	for nick, m := range st.Members {
		if m == nil {
			continue
		}
		cp := *m
		cp.Nick = nick
		snap.Members[nick] = &cp
	}
	return snap
}

// handleMeta отдаёт метаданные файла и список активных P2P-сидов.
func (s *fileServer) handleMeta(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/meta/")
	if !validID(id) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	meta := s.getFile(id)
	if meta == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, metaResponse{
		FileMeta: *meta,
		Seeds:    s.activeSeeds(id),
	})
}

// handleChunk отдаёт байтовый диапазон одного чанка (WebSeed).
func (s *fileServer) handleChunk(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/chunk/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	id := parts[0]
	index, err := strconv.Atoi(parts[1])
	if err != nil || !validID(id) {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}

	meta := s.getFile(id)
	if meta == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if index < 0 || index >= len(meta.ChunkHashes) {
		http.Error(w, "chunk out of range", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	offset := int64(index) * int64(meta.ChunkSize)
	length := int64(meta.ChunkSize)
	if offset+length > meta.Size {
		length = meta.Size - offset
	}
	if length <= 0 {
		http.Error(w, "empty chunk", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	f, err := os.Open(filepath.Join(s.uploadsDir, filepath.Base(meta.DiskName)))
	if err != nil {
		http.Error(w, "file unavailable", http.StatusInternalServerError)
		return
	}
	defer f.Close()

	buf := make([]byte, length)
	n, readErr := f.ReadAt(buf, offset)
	if readErr != nil && readErr != io.EOF {
		http.Error(w, "read failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(n))
	w.Header().Set("X-Chunk-Index", strconv.Itoa(index))
	w.Header().Set("X-Chunk-SHA256", meta.ChunkHashes[index])
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf[:n])
}

// handleAnnounce запоминает, что клиент раздаёт файл на указанном порту.
func (s *fileServer) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID   string `json:"id"`
		Port int    `json:"port"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if !validID(req.ID) || req.Port <= 0 || req.Port > 65535 {
		http.Error(w, "bad announce", http.StatusBadRequest)
		return
	}
	if s.getFile(req.ID) == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	addr := net.JoinHostPort(remoteIP(r), strconv.Itoa(req.Port))
	s.mu.Lock()
	if s.seeds[req.ID] == nil {
		s.seeds[req.ID] = make(map[string]time.Time)
	}
	s.seeds[req.ID][addr] = time.Now()
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"addr":  addr,
		"seeds": len(s.activeSeeds(req.ID)),
	})
}

// ---------- Метаданные и сиды ----------

func (s *fileServer) getFile(id string) *FileMeta {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.files[id]
}

func (s *fileServer) saveMeta(meta *FileMeta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.uploadsDir, meta.ID+".json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.uploadsDir, meta.ID+".json")); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	s.mu.Lock()
	s.files[meta.ID] = meta
	s.mu.Unlock()
	return nil
}

func (s *fileServer) loadMeta() {
	entries, err := os.ReadDir(s.uploadsDir)
	if err != nil {
		log.Printf("не удалось прочитать %s: %v", s.uploadsDir, err)
		return
	}
	loaded := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.uploadsDir, entry.Name()))
		if err != nil {
			continue
		}
		var meta FileMeta
		if err := json.Unmarshal(data, &meta); err != nil {
			continue
		}
		if !validID(meta.ID) || meta.DiskName == "" || meta.ChunkSize <= 0 {
			continue
		}
		s.files[meta.ID] = &meta
		loaded++
	}
	log.Printf("загружено файлов: %d", loaded)
}

func (s *fileServer) activeSeeds(id string) []string {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	live := make([]string, 0, len(s.seeds[id]))
	for addr, seen := range s.seeds[id] {
		if now.Sub(seen) > seedTTL {
			delete(s.seeds[id], addr)
			continue
		}
		live = append(live, addr)
	}
	sort.Strings(live)
	return live
}

// ---------- Очистка ----------

func (s *fileServer) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	s.cleanup()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.cleanup()
		}
	}
}

// cleanup удаляет файлы и метаданные старше ttl.
func (s *fileServer) cleanup() {
	cutoff := time.Now().Add(-s.ttl)

	s.mu.Lock()
	expired := make([]*FileMeta, 0)
	for id, meta := range s.files {
		if meta.CreatedAt.Before(cutoff) {
			expired = append(expired, meta)
			delete(s.files, id)
			delete(s.seeds, id)
		}
	}
	s.mu.Unlock()

	qNow := time.Now()
	s.wpMu.Lock()
	for id, st := range s.watchParties {
		if st == nil {
			delete(s.watchParties, id)
			continue
		}
		last := st.UpdatedAt
		if st.LastSeen.After(last) {
			last = st.LastSeen
		}
		if last.IsZero() || qNow.Sub(last) > wpIdleTTL {
			delete(s.watchParties, id)
		}
	}
	s.wpMu.Unlock()

	for _, meta := range expired {
		s.removeFileArtifacts(meta.ID, meta.DiskName)
		log.Printf("cleanup: удалён %s (%s)", meta.ID, meta.Name)
	}
	s.enforceStorageLimit()
}

// removeFileArtifacts удаляет основной файл, метаданные и превью с диска.
func (s *fileServer) removeFileArtifacts(id, diskName string) {
	if diskName != "" {
		_ = os.Remove(filepath.Join(s.uploadsDir, filepath.Base(diskName)))
	}
	_ = os.Remove(filepath.Join(s.uploadsDir, id+".json"))
	_ = os.Remove(filepath.Join(s.uploadsDir, id+"_thumb.jpg"))
}

// enforceStorageLimit удаляет самые старые файлы, пока суммарный размер
// хранилища не уложится в maxStorageMB (если лимит задан).
func (s *fileServer) enforceStorageLimit() {
	s.mu.Lock()
	limitMB := s.maxStorageMB
	if limitMB <= 0 {
		s.mu.Unlock()
		return
	}
	limit := limitMB * 1024 * 1024

	type storageEntry struct {
		id        string
		name      string
		diskName  string
		size      int64
		createdAt time.Time
	}
	entries := make([]storageEntry, 0, len(s.files))
	var total int64
	for id, meta := range s.files {
		if meta == nil {
			continue
		}
		entries = append(entries, storageEntry{
			id:        id,
			name:      meta.Name,
			diskName:  meta.DiskName,
			size:      meta.Size,
			createdAt: meta.CreatedAt,
		})
		total += meta.Size
	}
	if total <= limit {
		s.mu.Unlock()
		return
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].createdAt.Equal(entries[j].createdAt) {
			return entries[i].id < entries[j].id
		}
		return entries[i].createdAt.Before(entries[j].createdAt)
	})
	var removed []storageEntry
	for _, entry := range entries {
		if total <= limit {
			break
		}
		delete(s.files, entry.id)
		delete(s.seeds, entry.id)
		total -= entry.size
		removed = append(removed, entry)
	}
	s.mu.Unlock()

	for _, entry := range removed {
		s.removeFileArtifacts(entry.id, entry.diskName)
		log.Printf("storage limit: удалён %s (%s, %.2f МБ)", entry.id, entry.name, float64(entry.size)/(1024*1024))
	}
}

// deleteFileByID удаляет конкретный файл и все связанные с ним данные.
func (s *fileServer) deleteFileByID(id string) bool {
	if !validID(id) {
		return false
	}
	s.mu.Lock()
	meta := s.files[id]
	if meta != nil {
		delete(s.files, id)
		delete(s.seeds, id)
	}
	s.mu.Unlock()
	if meta == nil {
		return false
	}
	s.removeFileArtifacts(id, meta.DiskName)
	s.wpMu.Lock()
	delete(s.watchParties, id)
	s.wpMu.Unlock()
	log.Printf("удалён файл %s (%s)", meta.ID, meta.Name)
	return true
}

// clearStorage удаляет все файлы из uploads/ и очищает состояние в памяти.
func (s *fileServer) clearStorage() int {
	s.mu.Lock()
	count := len(s.files)
	s.files = make(map[string]*FileMeta)
	s.seeds = make(map[string]map[string]time.Time)
	s.mu.Unlock()

	s.wpMu.Lock()
	s.watchParties = make(map[string]*wpState)
	s.wpMu.Unlock()

	entries, err := os.ReadDir(s.uploadsDir)
	if err != nil {
		log.Printf("clear: не удалось прочитать %s: %v", s.uploadsDir, err)
		return count
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if err := os.Remove(filepath.Join(s.uploadsDir, entry.Name())); err != nil && !os.IsNotExist(err) {
			log.Printf("clear: не удалось удалить %s: %v", entry.Name(), err)
		}
	}
	log.Printf("clear: удалено файлов: %d", count)
	return count
}

// ---------- Консольное управление ----------

func (s *fileServer) runConsole(ctx context.Context) {
	lines := make(chan string)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			select {
			case lines <- line:
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case line, ok := <-lines:
			if !ok {
				return
			}
			s.executeConsoleCommand(line, os.Stdout)
		}
	}
}

func (s *fileServer) executeConsoleCommand(line string, out io.Writer) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) == 0 {
		return
	}
	cmd := strings.ToLower(fields[0])
	switch cmd {
	case "stats", "s":
		_, _ = io.WriteString(out, s.formatStats())
	case "limit", "max":
		if len(fields) != 2 {
			fmt.Fprintln(out, "Использование: limit <МБ> (0 — без лимита)")
			return
		}
		mb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil || mb < 0 {
			fmt.Fprintln(out, "Ошибка: укажите целое число МБ >= 0")
			return
		}
		saveErr := s.setStorageLimit(mb)
		if mb > 0 {
			fmt.Fprintf(out, "Лимит хранения установлен: %d МБ\n", mb)
		} else {
			fmt.Fprintln(out, "Лимит хранения установлен: без лимита")
		}
		if saveErr != nil {
			fmt.Fprintf(out, "Не удалось сохранить fileserver.json: %v\n", saveErr)
		}
	case "clear":
		count := s.clearStorage()
		fmt.Fprintf(out, "Хранилище очищено. Удалено файлов: %d\n", count)
	case "del":
		if len(fields) != 2 {
			fmt.Fprintln(out, "Использование: del <ID>")
			return
		}
		id := fields[1]
		if !validID(id) {
			fmt.Fprintln(out, "Ошибка: некорректный ID")
			return
		}
		if s.deleteFileByID(id) {
			fmt.Fprintf(out, "Файл %s удалён.\n", id)
		} else {
			fmt.Fprintf(out, "Файл %s не найден.\n", id)
		}
	case "help", "?":
		_, _ = io.WriteString(out, consoleHelp())
	default:
		fmt.Fprintf(out, "Неизвестная команда %q. Введите help.\n", fields[0])
	}
}

func consoleHelp() string {
	return "Команды fileserver:\n" +
		"  stats, s             — онлайн, активные просмотры и хранилище\n" +
		"  limit <МБ>, max <МБ> — установить лимит хранения (0 — без лимита)\n" +
		"  clear                — удалить все файлы и очистить хранилище\n" +
		"  del <ID>             — удалить файл по ID\n" +
		"  help, ?              — справка\n"
}

func (s *fileServer) setStorageLimit(mb int64) error {
	if mb < 0 {
		mb = 0
	}
	s.mu.Lock()
	s.maxStorageMB = mb
	s.mu.Unlock()

	var saveErr error
	if strings.TrimSpace(s.configPath) != "" {
		saveErr = saveServerConfig(s.configPath, serverConfig{
			Token:        s.token,
			MaxStorageMB: mb,
		})
	}
	s.enforceStorageLimit()
	return saveErr
}

func (s *fileServer) formatStats() string {
	now := time.Now()

	type wpView struct {
		fileID  string
		host    string
		playing bool
		members []string
	}
	var views []wpView
	s.wpMu.Lock()
	for id, st := range s.watchParties {
		if st == nil || !st.Active || len(st.Members) == 0 {
			continue
		}
		names := make([]string, 0, len(st.Members))
		for nick := range st.Members {
			names = append(names, nick)
		}
		sort.Strings(names)
		views = append(views, wpView{
			fileID:  id,
			host:    st.Host,
			playing: st.Playing,
			members: names,
		})
	}
	s.wpMu.Unlock()
	sort.Slice(views, func(i, j int) bool { return views[i].fileID < views[j].fileID })

	s.mu.Lock()
	limitMB := s.maxStorageMB
	files := make([]FileMeta, 0, len(s.files))
	var total int64
	for _, meta := range s.files {
		if meta == nil {
			continue
		}
		files = append(files, *meta)
		total += meta.Size
	}
	activeSeeds := make(map[string]bool)
	for _, seedMap := range s.seeds {
		for addr, seen := range seedMap {
			if now.Sub(seen) <= seedTTL {
				activeSeeds[addr] = true
			}
		}
	}
	s.mu.Unlock()

	sort.SliceStable(files, func(i, j int) bool {
		if files[i].CreatedAt.Equal(files[j].CreatedAt) {
			return files[i].ID < files[j].ID
		}
		return files[i].CreatedAt.Before(files[j].CreatedAt)
	})

	users := make(map[string]bool)
	for addr := range activeSeeds {
		users["seed:"+addr] = true
	}
	fileNames := make(map[string]string, len(files))
	for _, meta := range files {
		fileNames[meta.ID] = meta.Name
	}
	for _, view := range views {
		for _, nick := range view.members {
			users["wp:"+nick] = true
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Онлайн на сервере: %d\n", len(users))
	if len(views) == 0 {
		b.WriteString("Активные просмотры: нет\n")
	} else {
		b.WriteString("Активные просмотры:\n")
		for _, view := range views {
			name := fileNames[view.fileID]
			if name == "" {
				name = "файл удалён"
			}
			state := "пауза"
			if view.playing {
				state = "играет"
			}
			host := view.host
			if host == "" {
				host = "—"
			}
			fmt.Fprintf(&b, "  - %s (%s): %s, хост %s, участники: %s\n",
				view.fileID, name, state, host, strings.Join(view.members, ", "))
		}
	}

	limitText := "без лимита"
	if limitMB > 0 {
		limitText = fmt.Sprintf("%d МБ", limitMB)
	}
	fmt.Fprintf(&b, "Хранилище: файлов %d, занято %.2f МБ, лимит: %s\n",
		len(files), float64(total)/(1024*1024), limitText)
	if len(files) == 0 {
		b.WriteString("Файлы: нет\n")
	} else {
		b.WriteString("Файлы:\n")
		for _, meta := range files {
			fmt.Fprintf(&b, "  - %s | %s | %.2f МБ | %s | %s\n",
				meta.ID, meta.Name, float64(meta.Size)/(1024*1024), meta.Sender,
				meta.CreatedAt.Local().Format("2006-01-02 15:04:05"))
		}
	}
	return b.String()
}

// ---------- Чанки ----------

type chunkHasher struct {
	chunkSize int
	hash      hash.Hash
	filled    int
	hashes    []string
}

func newChunkHasher(size int) *chunkHasher {
	return &chunkHasher{chunkSize: size, hash: sha256.New()}
}

func (c *chunkHasher) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		n := c.chunkSize - c.filled
		if n > len(p) {
			n = len(p)
		}
		c.hash.Write(p[:n])
		c.filled += n
		written += n
		p = p[n:]
		if c.filled == c.chunkSize {
			c.hashes = append(c.hashes, hex.EncodeToString(c.hash.Sum(nil)))
			c.hash.Reset()
			c.filled = 0
		}
	}
	return written, nil
}

// Finish возвращает хеши всех чанков, включая последний неполный.
func (c *chunkHasher) Finish() []string {
	if c.filled > 0 {
		c.hashes = append(c.hashes, hex.EncodeToString(c.hash.Sum(nil)))
		c.hash.Reset()
		c.filled = 0
	}
	return c.hashes
}

// ---------- Сертификат и токен ----------

// ensureCert создаёт самоподписанный сертификат, если файлов ещё нет.
func ensureCert(certPath, keyPath string) error {
	if fileExists(certPath) && fileExists(keyPath) {
		return nil
	}

	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return err
	}

	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.To4() != nil && !ipNet.IP.IsLoopback() {
				ips = append(ips, ipNet.IP.To4())
			}
		}
	}
	dnsNames := []string{"localhost"}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		dnsNames = append(dnsNames, hostname)
	}

	template := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "MiniDiscord FileServer"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              dnsNames,
		IPAddresses:           ips,
	}

	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &priv.PublicKey, priv)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return err
	}

	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		return err
	}
	log.Printf("создан самоподписанный сертификат: %s", certPath)
	return nil
}

// loadServerConfig читает fileserver.json (при отсутствии/ошибке возвращает пустые настройки).
func loadServerConfig(path string) serverConfig {
	var cfg serverConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return serverConfig{}
	}
	if cfg.MaxStorageMB < 0 {
		cfg.MaxStorageMB = 0
	}
	return cfg
}

// saveServerConfig сохраняет настройки в fileserver.json атомарно.
func saveServerConfig(path string, cfg serverConfig) error {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// resolveToken берёт токен из флага, fileserver.json или генерирует новый.
func resolveToken(flagToken, base string) (token, source string) {
	if token := strings.TrimSpace(flagToken); token != "" {
		return token, "флага -token"
	}

	path := filepath.Join(base, "fileserver.json")
	if data, err := os.ReadFile(path); err == nil {
		var cfg struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(data, &cfg); err == nil {
			if token := strings.TrimSpace(cfg.Token); token != "" {
				return token, path
			}
		}
	}
	return randomToken(), "generated"
}

func randomToken() string {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func randomID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}

// ---------- Утилиты ----------

func validID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

func sanitizeName(name string) string {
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
	if runes := []rune(out); len(runes) > 120 {
		out = string(runes[:120])
	}
	return out
}

func remoteIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func (s *fileServer) handleThumb(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/thumb/")
	if !validID(id) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	thumbPath := filepath.Join(s.uploadsDir, id+"_thumb.jpg")
	switch r.Method {
	case http.MethodPost:
		data, err := io.ReadAll(io.LimitReader(r.Body, 512*1024))
		if err != nil || len(data) == 0 {
			http.Error(w, "bad thumb", http.StatusBadRequest)
			return
		}
		if err := os.WriteFile(thumbPath, data, 0o644); err != nil {
			http.Error(w, "write error", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	case http.MethodGet:
		data, err := os.ReadFile(thumbPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(data)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
