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
	// Таймаут простоя при скачивании чанка: ограничивает ожидание без новых
	// данных, а не общую длительность запроса. На медленном канале чанк 1 МБ
	// может идти дольше 30 секунд, но данные при этом приходят постоянно.
	chunkIdleTimeout     = 30 * time.Second
	chunkPeerIdleTimeout = 5 * time.Second

	// Экспоненциальный backoff при ожидании восстановления сети для
	// незавершённых загрузок (сброс — при переподключении/возобновлении).
	networkRetryMin = 2 * time.Second
	networkRetryMax = 30 * time.Second
)

// Пауза между повторами проверки списка пиров при ожидании (переменная для тестов).
var peerWaitRetryInterval = 2 * time.Second

// Интервал обновления списка P2P-сидов во время активной загрузки.
var downloadSeedsRefreshInterval = 10 * time.Second

// errChunkStalled — источник перестал присылать данные чанка.
var errChunkStalled = errors.New("таймаут ожидания данных чанка")

// ErrNetworkUnavailable оборачивает сетевые ошибки UploadFile, чтобы UI мог
// отличить временный обрыв связи от фатальной ошибки сервера/файла.
var ErrNetworkUnavailable = errors.New("нет соединения с сервером")

// isNetworkUnavailableError сообщает, что ошибку стоит переждать и повторить
// после восстановления сети, а не считать загрузку безнадёжно сломанной.
func isNetworkUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrNetworkUnavailable) {
		return true
	}
	if errors.Is(err, context.Canceled) ||
		errors.Is(err, ErrChannelPasswordRequired) ||
		errors.Is(err, ErrDownloadPaused) ||
		errors.Is(err, ErrDownloadRemoved) ||
		errors.Is(err, errServerFileUnavailable) {
		return false
	}
	if errors.Is(err, errChunkStalled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var httpErr *serverHTTPError
	if errors.As(err, &httpErr) {
		return httpErr.code == http.StatusBadGateway ||
			httpErr.code == http.StatusServiceUnavailable ||
			httpErr.code == http.StatusGatewayTimeout
	}
	var chunkErr *chunkHTTPError
	if errors.As(err, &chunkErr) {
		return chunkErr.code == http.StatusBadGateway ||
			chunkErr.code == http.StatusServiceUnavailable ||
			chunkErr.code == http.StatusGatewayTimeout
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	return errors.As(err, &urlErr)
}

// ErrDownloadPaused возвращается при постановке активной загрузки на паузу.
var ErrDownloadPaused = errors.New("загрузка приостановлена")

// ErrDownloadRemoved возвращается при удалении загрузки из списка.
var ErrDownloadRemoved = errors.New("загрузка убрана из списка")

// errServerFileUnavailable — сервер удалил файл (404), но загрузка может
// продолжиться от P2P-сидов.
var errServerFileUnavailable = errors.New("сервер удалил файл")

// serverHTTPError — HTTP-ошибка API с сохранением кода статуса.
type serverHTTPError struct {
	code int
	msg  string
}

func (e *serverHTTPError) Error() string { return e.msg }

func isHTTPStatus(err error, code int) bool {
	var se *serverHTTPError
	if errors.As(err, &se) {
		return se.code == code
	}
	var ce *chunkHTTPError
	if errors.As(err, &ce) {
		return ce.code == code
	}
	return false
}

// bandwidthLimiter — потокобезопасный ограничитель скорости в КБ/с.
// 0 означает отсутствие ограничений (без задержек).
type bandwidthLimiter struct {
	mu       sync.Mutex
	limitKB  int
	nextFree time.Time
}

// SetLimitKBps устанавливает лимит в КБ/с (<= 0 — без ограничений).
func (l *bandwidthLimiter) SetLimitKBps(kbps int) {
	if l == nil {
		return
	}
	if kbps < 0 {
		kbps = 0
	}
	l.mu.Lock()
	l.limitKB = kbps
	l.nextFree = time.Time{}
	l.mu.Unlock()
}

// LimitKBps возвращает текущий лимит в КБ/с.
func (l *bandwidthLimiter) LimitKBps() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.limitKB
}

// WaitContext резервирует время на передачу n байт и ждёт его окончания.
// При лимите 0 сразу возвращает управление, не создавая таймеров.
func (l *bandwidthLimiter) WaitContext(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	l.mu.Lock()
	limit := l.limitKB
	if limit <= 0 {
		l.nextFree = time.Time{}
		l.mu.Unlock()
		return nil
	}
	now := time.Now()
	if l.nextFree.IsZero() || l.nextFree.Before(now) {
		l.nextFree = now
	}
	seconds := float64(n) / (float64(limit) * 1024)
	wait := time.Duration(seconds * float64(time.Second))
	if wait <= 0 {
		l.mu.Unlock()
		return nil
	}
	l.nextFree = l.nextFree.Add(wait)
	until := l.nextFree
	l.mu.Unlock()

	// При отмене (например, пауза загрузки) снимаем свою резервацию,
	// иначе следующий запуск получил бы лишнюю задержку.
	rollback := func() {
		l.mu.Lock()
		l.nextFree = l.nextFree.Add(-wait)
		if l.nextFree.Before(time.Now()) {
			l.nextFree = time.Time{}
		}
		l.mu.Unlock()
	}

	for {
		remaining := time.Until(until)
		if remaining <= 0 {
			return nil
		}
		if remaining > 50*time.Millisecond {
			remaining = 50 * time.Millisecond
		}
		if ctx != nil {
			select {
			case <-ctx.Done():
				rollback()
				return ctx.Err()
			case <-time.After(remaining):
			}
		} else {
			time.Sleep(remaining)
		}
	}
}

// Wait блокирует вызывающую горутину на время передачи n байт.
func (l *bandwidthLimiter) Wait(n int) {
	_ = l.WaitContext(context.Background(), n)
}

// DownloadInfo — состояние локальной загрузки для окна «Загрузки».
type DownloadInfo struct {
	ID                string
	Name              string
	Size              int64
	Progress          float64
	DoneBytes         int64
	SpeedMBps         float64
	Active            bool
	Paused            bool
	Complete          bool
	WaitingPeers      bool
	WaitingNetwork    bool
	ServerUnavailable bool
	Seeds             int
	ServerChunks      int
	PeerChunks        int
	Path              string
	P2POnly           bool
	SharedSource      bool
}

// downloadJob — runtime-состояние активной или приостановленной загрузки.
type downloadJob struct {
	id                string
	name              string
	active            bool
	userPaused        bool // ручная пауза пользователем (не автовозобновляется)
	waitingNetwork    bool // ожидание восстановления сети после обрыва
	removed           bool
	progress          float64
	doneBytes         int64
	total             int64
	speedMBps         float64
	seeds             int
	serverUnavailable bool
	waitingPeers      bool
	cancel            context.CancelFunc
	done              chan struct{}
	resume            chan struct{}
	onProgress        func(done, total int64, speedMBps float64)

	// Приоритеты чанков для потокового просмотра: чем больше prioritySeq
	// у чанка, тем срочнее его скачать (последний запрошенный плеером).
	priorityMu  sync.Mutex
	priority    map[int]int64
	prioritySeq int64
}

// prioritize помечает чанк как срочный для потокового воспроизведения.
func (j *downloadJob) prioritize(idx int) {
	if j == nil {
		return
	}
	j.priorityMu.Lock()
	if j.priority == nil {
		j.priority = make(map[int]int64)
	}
	j.prioritySeq++
	j.priority[idx] = j.prioritySeq
	j.priorityMu.Unlock()
}

// clearPriority убирает приоритет уже скачанного чанка.
func (j *downloadJob) clearPriority(idx int) {
	if j == nil {
		return
	}
	j.priorityMu.Lock()
	delete(j.priority, idx)
	j.priorityMu.Unlock()
}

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
	P2POnly     bool      `json:"P2POnly,omitempty"`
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
	Meta         FileMeta `json:"Meta"`
	Chunks       []int    `json:"Chunks"`
	Complete     bool     `json:"Complete"`
	P2PToken     string   `json:"P2PToken,omitempty"`
	ServerChunks int      `json:"ServerChunks,omitempty"`
	PeerChunks   int      `json:"PeerChunks,omitempty"`
	// Requested отмечает, что пользователь действительно запускал загрузку
	// (а не просто запрашивались метаданные для списка файлов).
	Requested bool `json:"Requested,omitempty"`
	// UserPaused — ручная пауза пользователем; такие загрузки не
	// возобновляются автоматически при переподключении/старте.
	UserPaused bool `json:"UserPaused,omitempty"`
	// SourcePath — исходный локальный файл, который клиент раздаёт по P2P
	// без копирования в ./downloads (только для P2POnly-файлов).
	SourcePath string `json:"SourcePath,omitempty"`
	chunkSet   map[int]bool
}

// ErrChannelPasswordRequired возвращается FileServer при отказе в доступе
// к истории или файлам защищённого канала.
var ErrChannelPasswordRequired = errors.New("требуется пароль канала")

// P2PManager отвечает за отправку файлов на FileServer, локальную раздачу
// скачанных чанков по HTTP и гибридное скачивание с P2P-сидов + WebSeed.
type P2PManager struct {
	mu           sync.Mutex
	host         string
	port         int
	token        string
	listenPort   int
	selfAddr     string // адрес, под которым FileServer видит наш P2P-сервер
	selfSeeds    map[string]struct{}
	lanIPs       []string
	listenNote   string
	fixedPort    int
	upnpEnabled  bool
	upnpStatus   string
	voiceChannel uint32
	seedServer   *http.Server
	seedRunning  bool
	seedMu       sync.Mutex

	upnpMu      sync.Mutex
	upnpCancel  context.CancelFunc
	upnpStarted bool
	upnpPort    int
	upnpWG      sync.WaitGroup

	accessMu         sync.Mutex
	channelPasswords map[uint32]string

	msgETagMu sync.Mutex
	msgETags  map[uint32]string

	dir        string
	httpClient *http.Client

	stateMu         sync.Mutex
	states          map[string]*localFileState
	stateDirty      map[string]bool
	stateFlushTimer *time.Timer

	activeMu sync.Mutex
	active   map[string]bool
	jobs     map[string]*downloadJob

	// Локальный HTTP-источник для просмотра недокачанного видео (mpv).
	streamMu   sync.Mutex
	streamWait map[string]map[chan struct{}]struct{}
	streamSrv  *localStreamServer
	streamRefs int

	downloadLimiter bandwidthLimiter
	uploadLimiter   bandwidthLimiter

	channelsMu          sync.Mutex
	activeChannels      []uint32
	activeChannelsValid bool

	announceCh chan struct{}
	stopCh     chan struct{}
	stopOnce   sync.Once

	unauthMu       sync.Mutex
	onUnauthorized func()
}

// SetVoiceChannel сообщает FileServer текущий голосовой канал пользователя.
// Он отправляется заголовком X-Voice-Channel и подтверждает присутствие в канале.
func (p *P2PManager) SetVoiceChannel(channelID uint32) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.voiceChannel = channelID
	p.mu.Unlock()
}

// SetChannelPassword запоминает пароль защищённого канала для запросов к FileServer.
func (p *P2PManager) SetChannelPassword(channelID uint32, password string) {
	if p == nil {
		return
	}
	password = strings.TrimSpace(password)
	p.accessMu.Lock()
	if p.channelPasswords == nil {
		p.channelPasswords = make(map[uint32]string)
	}
	if password == "" {
		delete(p.channelPasswords, channelID)
	} else {
		p.channelPasswords[channelID] = password
	}
	p.accessMu.Unlock()
}

// ChannelPassword возвращает сохранённый пароль канала (или пустую строку).
func (p *P2PManager) ChannelPassword(channelID uint32) string {
	if p == nil || channelID == 0 {
		return ""
	}
	p.accessMu.Lock()
	defer p.accessMu.Unlock()
	return p.channelPasswords[channelID]
}

// configureRequest добавляет к запросу токен присутствия и пароль канала.
func (p *P2PManager) configureRequest(req *http.Request, channelID uint32, overridePassword string) {
	if req == nil {
		return
	}
	p.mu.Lock()
	voice := p.voiceChannel
	p.mu.Unlock()
	req.Header.Set("X-Voice-Channel", strconv.FormatUint(uint64(voice), 10))
	password := strings.TrimSpace(overridePassword)
	if password == "" && channelID != 0 {
		password = p.ChannelPassword(channelID)
	}
	if password != "" && channelID != 0 {
		req.Header.Set("X-Channel-Password", password)
	}
}

// RegisterChannel передаёт FileServer хэш пароля созданного защищённого канала.
func (p *P2PManager) RegisterChannel(ctx context.Context, channelID uint32, password string) error {
	if p == nil || channelID == 0 {
		return nil
	}
	base, token := p.apiBase()
	if base == "" || strings.TrimSpace(password) == "" {
		return nil
	}
	sum := sha256.Sum256([]byte(password))
	body, err := json.Marshal(map[string]any{
		"channel_id":    channelID,
		"password_hash": hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, base+"/api/channels", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Auth-Token", token)
	p.configureRequest(req, channelID, password)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("сервер отклонил регистрацию канала (%s): %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	return nil
}

// SaveMessage сохраняет сообщение чата в истории канала на FileServer.
func (p *P2PManager) SaveMessage(ctx context.Context, msg ChatMessage) error {
	if p == nil {
		return nil
	}
	base, token := p.apiBase()
	if base == "" {
		return nil
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	rawURL := base + "/api/messages?channel=" + strconv.FormatUint(uint64(msg.ChannelID), 10)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, rawURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Auth-Token", token)
	p.configureRequest(req, msg.ChannelID, "")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	if resp.StatusCode == http.StatusForbidden {
		return ErrChannelPasswordRequired
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("сервер отклонил сохранение сообщения (%s): %s", resp.Status, strings.TrimSpace(string(body)))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

// FetchMessages загружает историю сообщений канала с FileServer.
func (p *P2PManager) FetchMessages(channelID uint32) ([]ChatMessage, error) {
	return p.fetchMessagesWithPassword(channelID, "")
}

// ResetMessagesETag сбрасывает сохранённую версию истории канала, чтобы
// следующий запрос получил полный список даже при неизменной версии на сервере.
func (p *P2PManager) ResetMessagesETag(channelID uint32) {
	if p == nil {
		return
	}
	p.msgETagMu.Lock()
	if p.msgETags != nil {
		delete(p.msgETags, channelID)
	}
	p.msgETagMu.Unlock()
}

func (p *P2PManager) messagesETag(channelID uint32) string {
	p.msgETagMu.Lock()
	defer p.msgETagMu.Unlock()
	if p.msgETags == nil {
		return ""
	}
	return p.msgETags[channelID]
}

func (p *P2PManager) setMessagesETag(channelID uint32, etag string) {
	p.msgETagMu.Lock()
	if p.msgETags == nil {
		p.msgETags = make(map[uint32]string)
	}
	if etag == "" {
		delete(p.msgETags, channelID)
	} else {
		p.msgETags[channelID] = etag
	}
	p.msgETagMu.Unlock()
}

// FetchMessagesIfChanged запрашивает историю канала с условным ETag.
// changed=false означает, что на сервере ничего не изменилось (304).
func (p *P2PManager) FetchMessagesIfChanged(channelID uint32) ([]ChatMessage, bool, error) {
	if p == nil {
		return nil, false, errors.New("файловый сервер недоступен")
	}
	base, token := p.apiBase()
	if base == "" {
		return nil, false, errors.New("не настроен адрес файлового сервера")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	rawURL := base + "/api/messages?channel=" + strconv.FormatUint(uint64(channelID), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("X-Auth-Token", token)
	if etag := p.messagesETag(channelID); etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	p.configureRequest(req, channelID, "")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("сервер файлов недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, false, ErrChannelPasswordRequired
	}
	if resp.StatusCode == http.StatusNotModified {
		if etag := resp.Header.Get("ETag"); etag != "" {
			p.setMessagesETag(channelID, etag)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, false, fmt.Errorf("сервер файлов ответил %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var msgs []ChatMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&msgs); err != nil {
		return nil, false, fmt.Errorf("некорректный ответ истории чата: %w", err)
	}
	p.setMessagesETag(channelID, strings.TrimSpace(resp.Header.Get("ETag")))
	return msgs, true, nil
}

// mutateChatResource выполняет PATCH/DELETE-запрос к API сообщений/файлов
// и преобразует HTTP-ошибки в понятные ошибки для UI.
func (p *P2PManager) mutateChatResource(ctx context.Context, method, rawURL string, body []byte, channelID uint32) error {
	if p == nil {
		return errors.New("файловый сервер недоступен")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	base, token := p.apiBase()
	if base == "" {
		return errors.New("не настроен адрес файлового сервера")
	}
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(reqCtx, method, base+rawURL, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Auth-Token", token)
	p.configureRequest(req, channelID, "")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("сервер файлов недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(raw))
	if resp.StatusCode == http.StatusForbidden && strings.Contains(strings.ToLower(msg), "channel password") {
		return ErrChannelPasswordRequired
	}
	if resp.StatusCode == http.StatusForbidden {
		return &serverHTTPError{
			code: resp.StatusCode,
			msg:  "Недостаточно прав: действие доступно только автору",
		}
	}
	if msg == "" {
		msg = resp.Status
	}
	return &serverHTTPError{
		code: resp.StatusCode,
		msg:  fmt.Sprintf("сервер файлов ответил %s: %s", resp.Status, msg),
	}
}

// EditMessage изменяет текст сообщения на FileServer.
func (p *P2PManager) EditMessage(ctx context.Context, channelID uint32, msgID, text string) error {
	body, err := json.Marshal(ChatMessage{ID: msgID, ChannelID: channelID, Kind: "text", Text: text})
	if err != nil {
		return err
	}
	rawURL := "/api/messages?channel=" + strconv.FormatUint(uint64(channelID), 10)
	return p.mutateChatResource(ctx, http.MethodPatch, rawURL, body, channelID)
}

// DeleteMessage удаляет сообщение (или файл, на который оно ссылается) на FileServer.
func (p *P2PManager) DeleteMessage(ctx context.Context, channelID uint32, msgID string) error {
	q := url.Values{}
	q.Set("channel", strconv.FormatUint(uint64(channelID), 10))
	q.Set("id", msgID)
	return p.mutateChatResource(ctx, http.MethodDelete, "/api/messages?"+q.Encode(), nil, channelID)
}

// DeleteFile удаляет файл и связанные с ним сообщения на FileServer.
func (p *P2PManager) DeleteFile(ctx context.Context, channelID uint32, fileID string) error {
	q := url.Values{}
	q.Set("channel", strconv.FormatUint(uint64(channelID), 10))
	rawURL := "/api/files/" + url.PathEscape(fileID) + "?" + q.Encode()
	return p.mutateChatResource(ctx, http.MethodDelete, rawURL, nil, channelID)
}

func (p *P2PManager) fetchMessagesWithPassword(channelID uint32, password string) ([]ChatMessage, error) {
	if p == nil {
		return nil, errors.New("файловый сервер недоступен")
	}
	base, token := p.apiBase()
	if base == "" {
		return nil, errors.New("не настроен адрес файлового сервера")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	rawURL := base + "/api/messages?channel=" + strconv.FormatUint(uint64(channelID), 10)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Auth-Token", token)
	p.configureRequest(req, channelID, password)
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("сервер файлов недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, ErrChannelPasswordRequired
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("сервер файлов ответил %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var msgs []ChatMessage
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&msgs); err != nil {
		return nil, fmt.Errorf("некорректный ответ истории чата: %w", err)
	}
	p.setMessagesETag(channelID, strings.TrimSpace(resp.Header.Get("ETag")))
	return msgs, nil
}

// ValidateChannelPassword проверяет пароль защищённого канала через запрос
// истории; при успехе сохраняет пароль для последующих запросов.
func (p *P2PManager) ValidateChannelPassword(channelID uint32, password string) error {
	password = strings.TrimSpace(password)
	if password == "" {
		return ErrChannelPasswordRequired
	}
	if _, err := p.fetchMessagesWithPassword(channelID, password); err != nil {
		return err
	}
	p.SetChannelPassword(channelID, password)
	return nil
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
		jobs:       make(map[string]*downloadJob),
		announceCh: make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
	}
	p.loadStates()
	return p
}

// SetDownloadLimitKBps задаёт ограничение скорости скачивания (0 — без лимита).
func (p *P2PManager) SetDownloadLimitKBps(kbps int) {
	if p == nil {
		return
	}
	p.downloadLimiter.SetLimitKBps(kbps)
}

// SetUploadLimitKBps задаёт ограничение скорости P2P-раздачи (0 — без лимита).
func (p *P2PManager) SetUploadLimitKBps(kbps int) {
	if p == nil {
		return
	}
	p.uploadLimiter.SetLimitKBps(kbps)
}

// SetActiveChannels сохраняет список актуальных каналов Mumble для отчёта
// FileServer и сразу инициирует отправку, если список изменился.
func (p *P2PManager) SetActiveChannels(ids []uint32) {
	if p == nil {
		return
	}
	set := make(map[uint32]struct{}, len(ids))
	clean := make([]uint32, 0, len(ids))
	for _, id := range ids {
		if id == 0 {
			continue
		}
		if _, ok := set[id]; ok {
			continue
		}
		set[id] = struct{}{}
		clean = append(clean, id)
	}
	sort.Slice(clean, func(i, j int) bool { return clean[i] < clean[j] })
	p.channelsMu.Lock()
	changed := !p.activeChannelsValid || len(clean) != len(p.activeChannels)
	if !changed {
		for i := range clean {
			if clean[i] != p.activeChannels[i] {
				changed = true
				break
			}
		}
	}
	if changed {
		p.activeChannels = clean
	}
	p.activeChannelsValid = true
	p.channelsMu.Unlock()
	if changed {
		p.triggerAnnounce()
	}
}

// ClearActiveChannels сообщает, что клиент отключён от Mumble и не должен
// подтверждать актуальность каналов (иначе сервер мог бы принять обрыв
// соединения за исчезновение всех каналов).
func (p *P2PManager) ClearActiveChannels() {
	if p == nil {
		return
	}
	p.channelsMu.Lock()
	p.activeChannelsValid = false
	p.activeChannels = nil
	p.channelsMu.Unlock()
}

func (p *P2PManager) activeChannelsSnapshot() ([]uint32, bool) {
	p.channelsMu.Lock()
	defer p.channelsMu.Unlock()
	if !p.activeChannelsValid {
		return nil, false
	}
	out := make([]uint32, len(p.activeChannels))
	copy(out, p.activeChannels)
	return out, true
}

// updateDownloadJob изменяет состояние задачи загрузки, если она всё ещё
// актуальна (не заменена и не удалена из списка).
func (p *P2PManager) updateDownloadJob(job *downloadJob, fn func(*downloadJob)) {
	if p == nil || job == nil {
		return
	}
	p.activeMu.Lock()
	if p.jobs != nil && p.jobs[job.id] == job {
		fn(job)
	}
	p.activeMu.Unlock()
}

// setJobWaitingNetwork переводит задачу в режим ожидания сети (или выводит
// из него). В ожидании скорость обнуляется, ожидание пиров снимается.
func (p *P2PManager) setJobWaitingNetwork(job *downloadJob, waiting bool) {
	if p == nil || job == nil {
		return
	}
	p.activeMu.Lock()
	if p.jobs != nil && p.jobs[job.id] == job {
		job.waitingNetwork = waiting
		if waiting {
			job.waitingPeers = false
			job.speedMBps = 0
		}
	}
	p.activeMu.Unlock()
}

// jobResumeChan возвращает канал немедленного пробуждения задачи загрузки
// (создаёт его при необходимости).
func (p *P2PManager) jobResumeChan(job *downloadJob) chan struct{} {
	if p == nil || job == nil {
		return nil
	}
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	if job.resume == nil {
		job.resume = make(chan struct{}, 1)
	}
	return job.resume
}

// signalJobResume будит ожидающую задачу загрузки без накопления сигналов.
func (p *P2PManager) signalJobResume(job *downloadJob) {
	ch := p.jobResumeChan(job)
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// waitForNetworkRetry ждёт восстановления сети с экспоненциальным backoff,
// немедленного сигнала ResumeActiveDownloads или отмены задачи.
func (p *P2PManager) waitForNetworkRetry(ctx context.Context, job *downloadJob, backoff *time.Duration) bool {
	delay := networkRetryMin
	if backoff != nil && *backoff > 0 {
		delay = *backoff
	}
	if delay < networkRetryMin {
		delay = networkRetryMin
	}
	if delay > networkRetryMax {
		delay = networkRetryMax
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	resume := p.jobResumeChan(job)
	select {
	case <-ctx.Done():
		return false
	case <-resume:
		if backoff != nil {
			*backoff = networkRetryMin
		}
	case <-timer.C:
		next := delay * 2
		if next > networkRetryMax {
			next = networkRetryMax
		}
		if backoff != nil {
			*backoff = next
		}
	}
	return ctx.Err() == nil
}

// setStateFlags сохраняет на диск признаки запрошенной загрузки и ручной паузы.
func (p *P2PManager) setStateFlags(id string, requested, userPaused bool) {
	if p == nil || id == "" {
		return
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	st := p.states[id]
	if st == nil {
		return
	}
	if st.Requested == requested && st.UserPaused == userPaused {
		return
	}
	st.Requested = requested
	st.UserPaused = userPaused
	_ = p.saveStateNowLocked(st)
}

// syncJobFromState подтягивает в задачу уже известные из .meta.json прогресс
// и метаданные, чтобы окно «Загрузки» корректно показывало ожидание сети.
func (p *P2PManager) syncJobFromState(job *downloadJob, id string) {
	if p == nil || job == nil {
		return
	}
	p.stateMu.Lock()
	st := p.states[id]
	var meta FileMeta
	var done int64
	if st != nil {
		meta = st.Meta
		done = localStateDoneBytes(st)
	}
	p.stateMu.Unlock()
	if meta.ID == "" && done == 0 {
		return
	}
	p.updateDownloadJob(job, func(j *downloadJob) {
		if meta.ID != "" {
			if j.name == "" {
				j.name = meta.Name
			}
			if j.total == 0 {
				j.total = meta.Size
			}
		}
		if done > j.doneBytes {
			j.doneBytes = done
		}
		if j.total > 0 && j.doneBytes > 0 {
			if progress := float64(j.doneBytes) / float64(j.total); progress > j.progress {
				j.progress = progress
			}
		}
	})
}

// IsDownloadActive сообщает, что файл прямо сейчас скачивается менеджером.
func (p *P2PManager) IsDownloadActive(id string) bool {
	if p == nil {
		return false
	}
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	j := p.jobs[id]
	return j != nil && j.active && !j.userPaused && !j.waitingNetwork && !j.removed
}

// ActiveDownloadsCount возвращает число активных загрузок для счётчика в UI.
func (p *P2PManager) ActiveDownloadsCount() int {
	if p == nil {
		return 0
	}
	p.activeMu.Lock()
	defer p.activeMu.Unlock()
	n := 0
	for _, j := range p.jobs {
		if j != nil && j.active && !j.userPaused && !j.waitingNetwork && !j.removed {
			n++
		}
	}
	return n
}

func localStateDoneBytes(st *localFileState) int64 {
	if st == nil {
		return 0
	}
	if st.Complete {
		return st.Meta.Size
	}
	var done int64
	if st.chunkSet != nil {
		for idx := range st.chunkSet {
			_, ln := chunkRange(&st.Meta, idx)
			done += ln
		}
	} else {
		for _, idx := range st.Chunks {
			_, ln := chunkRange(&st.Meta, idx)
			done += ln
		}
	}
	if done > st.Meta.Size && st.Meta.Size > 0 {
		done = st.Meta.Size
	}
	return done
}

// Downloads возвращает снимок всех локальных загрузок для окна «Загрузки»:
// активные, приостановленные и завершённые (включая файлы удалённых каналов).
func (p *P2PManager) Downloads() []DownloadInfo {
	if p == nil {
		return nil
	}
	type stateSnap struct {
		meta         FileMeta
		complete     bool
		done         int64
		serverChunks int
		peerChunks   int
		sourcePath   string
	}
	states := make([]stateSnap, 0)
	p.stateMu.Lock()
	for _, st := range p.states {
		if st == nil || st.Meta.ID == "" {
			continue
		}
		states = append(states, stateSnap{
			meta:         st.Meta,
			complete:     st.Complete,
			done:         localStateDoneBytes(st),
			serverChunks: st.ServerChunks,
			peerChunks:   st.PeerChunks,
			sourcePath:   strings.TrimSpace(st.SourcePath),
		})
	}
	p.stateMu.Unlock()

	type jobSnap struct {
		name              string
		active            bool
		paused            bool
		waitingNetwork    bool
		serverUnavailable bool
		waitingPeers      bool
		progress          float64
		doneBytes         int64
		total             int64
		speedMBps         float64
		seeds             int
	}
	jobs := make(map[string]jobSnap)
	p.activeMu.Lock()
	for id, j := range p.jobs {
		if j == nil || j.removed {
			continue
		}
		jobs[id] = jobSnap{
			name:              j.name,
			active:            j.active,
			paused:            j.userPaused,
			waitingNetwork:    j.waitingNetwork,
			serverUnavailable: j.serverUnavailable,
			waitingPeers:      j.waitingPeers,
			progress:          j.progress,
			doneBytes:         j.doneBytes,
			total:             j.total,
			speedMBps:         j.speedMBps,
			seeds:             j.seeds,
		}
	}
	p.activeMu.Unlock()

	list := make([]DownloadInfo, 0, len(states)+len(jobs))
	seen := make(map[string]bool, len(states))
	for _, snap := range states {
		id := snap.meta.ID
		seen[id] = true
		di := DownloadInfo{
			ID:           id,
			Name:         safeLocalName(snap.meta.Name),
			Size:         snap.meta.Size,
			DoneBytes:    snap.done,
			ServerChunks: snap.serverChunks,
			PeerChunks:   snap.peerChunks,
			Path:         p.dataPath(&snap.meta),
			P2POnly:      snap.meta.P2POnly,
			SharedSource: snap.sourcePath != "",
		}
		if snap.sourcePath != "" {
			di.Path = snap.sourcePath
		}
		if snap.complete {
			di.Complete = true
			di.Progress = 1
			di.DoneBytes = snap.meta.Size
		} else if snap.meta.Size > 0 {
			di.Progress = float64(snap.done) / float64(snap.meta.Size)
		}
		if j, ok := jobs[id]; ok {
			di.ServerUnavailable = j.serverUnavailable
			di.Seeds = j.seeds
			if j.name != "" {
				di.Name = safeLocalName(j.name)
			}
			if j.total > 0 {
				di.Size = j.total
			}
			if j.active || j.waitingNetwork {
				di.Active = j.active && !j.waitingNetwork
				di.Paused = false
				di.WaitingNetwork = j.waitingNetwork
				di.WaitingPeers = j.waitingPeers
				di.DoneBytes = j.doneBytes
				di.Progress = j.progress
				di.SpeedMBps = j.speedMBps
			} else if j.paused {
				di.Active = false
				di.Paused = true
				di.WaitingNetwork = false
				di.SpeedMBps = 0
				if j.doneBytes > di.DoneBytes {
					di.DoneBytes = j.doneBytes
				}
				if j.progress > di.Progress {
					di.Progress = j.progress
				}
			}
		}
		if di.Complete {
			di.Active = false
			di.Paused = false
			di.WaitingPeers = false
			di.WaitingNetwork = false
			di.SpeedMBps = 0
			di.Progress = 1
			di.DoneBytes = di.Size
		} else if !di.Active && !di.Paused && !di.WaitingNetwork {
			// Незавершённая локальная загрузка без активной задачи
			// (например, после перезапуска) показывается как приостановленная.
			di.Paused = true
		}
		if di.Progress < 1 && di.Progress > 0.999 {
			di.Progress = 0.999
		}
		list = append(list, di)
	}
	for id, j := range jobs {
		if seen[id] {
			continue
		}
		name := strings.TrimSpace(j.name)
		if name == "" {
			name = "file"
		}
		p2pOnly := false
		if meta, ok := p.getStateMeta(id); ok {
			p2pOnly = meta.P2POnly
		}
		di := DownloadInfo{
			ID:                id,
			Name:              safeLocalName(name),
			Size:              j.total,
			DoneBytes:         j.doneBytes,
			Progress:          j.progress,
			SpeedMBps:         j.speedMBps,
			Active:            j.active && !j.waitingNetwork,
			Paused:            j.paused,
			WaitingPeers:      j.waitingPeers,
			WaitingNetwork:    j.waitingNetwork,
			ServerUnavailable: j.serverUnavailable,
			Seeds:             j.seeds,
			Path:              p.LocalPathByIDName(id, name),
			P2POnly:           p2pOnly,
		}
		if !di.Active && !di.Paused && !di.WaitingNetwork {
			di.Paused = true
		}
		list = append(list, di)
	}

	rank := func(d DownloadInfo) int {
		switch {
		case d.Active && !d.WaitingPeers:
			return 0
		case d.WaitingNetwork:
			return 1
		case d.WaitingPeers:
			return 2
		case d.Paused:
			return 3
		case d.Complete:
			return 4
		default:
			return 5
		}
	}
	sort.Slice(list, func(i, j int) bool {
		ri, rj := rank(list[i]), rank(list[j])
		if ri != rj {
			return ri < rj
		}
		if list[i].Name != list[j].Name {
			return list[i].Name < list[j].Name
		}
		return list[i].ID < list[j].ID
	})
	return list
}

// PauseDownload ставит активную загрузку на паузу, сохраняя скачанные чанки.
func (p *P2PManager) PauseDownload(id string) bool {
	id = strings.TrimSpace(id)
	if p == nil || id == "" {
		return false
	}
	p.activeMu.Lock()
	job := p.jobs[id]
	if job == nil || !job.active || job.userPaused || job.removed {
		p.activeMu.Unlock()
		return false
	}
	job.userPaused = true
	job.active = false
	job.waitingNetwork = false
	job.waitingPeers = false
	job.speedMBps = 0
	cancel := job.cancel
	done := job.done
	p.activeMu.Unlock()
	p.setStateFlags(id, true, true)
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	return true
}

// ResumeDownload продолжает приостановленную или ожидающую сеть загрузку.
func (p *P2PManager) ResumeDownload(id string) bool {
	id = strings.TrimSpace(id)
	if p == nil || id == "" {
		return false
	}
	p.activeMu.Lock()
	if j := p.jobs[id]; j != nil {
		if j.removed {
			p.activeMu.Unlock()
			return false
		}
		if j.active {
			if j.waitingNetwork || j.waitingPeers || j.userPaused {
				j.userPaused = false
				j.waitingPeers = false
				p.activeMu.Unlock()
				p.setStateFlags(id, true, false)
				p.signalJobResume(j)
				return true
			}
			p.activeMu.Unlock()
			return false
		}
		j.userPaused = false
		j.removed = false
		j.waitingNetwork = false
		j.waitingPeers = false
	}
	if p.active != nil && p.active[id] {
		p.activeMu.Unlock()
		return false
	}
	p.activeMu.Unlock()

	p.setStateFlags(id, true, false)
	hasState := false
	p.stateMu.Lock()
	if p.states != nil {
		if st := p.states[id]; st != nil && !st.Complete {
			hasState = true
		}
	}
	p.stateMu.Unlock()
	if !hasState {
		return false
	}
	go func() {
		_, _ = p.DownloadFile(context.Background(), id, nil)
	}()
	return true
}

// ResumeActiveDownloads возобновляет все незавершённые загрузки, которые не
// были поставлены на паузу пользователем: будит задачи, ожидающие сеть, и
// запускает недостающие загрузки из .meta.json (старт приложения/переподключение).
func (p *P2PManager) ResumeActiveDownloads() int {
	if p == nil {
		return 0
	}
	resumed := 0
	seen := make(map[string]bool)

	// 1. Уже запущенные задачи, ожидающие сеть или пиров, будим немедленно.
	var waiting []string
	p.activeMu.Lock()
	for id, j := range p.jobs {
		if j == nil || j.removed || j.userPaused {
			continue
		}
		if j.active && (j.waitingNetwork || j.waitingPeers) {
			waiting = append(waiting, id)
		}
	}
	p.activeMu.Unlock()
	for _, id := range waiting {
		seen[id] = true
		if p.ResumeDownload(id) {
			resumed++
		}
	}

	// 2. Незавершённые локальные состояния без активной задачи.
	type stateCand struct {
		id        string
		meta      FileMeta
		requested bool
	}
	var cands []stateCand
	p.stateMu.Lock()
	for id, st := range p.states {
		if st == nil || st.Complete || st.UserPaused || st.Meta.ID == "" {
			continue
		}
		cands = append(cands, stateCand{id: id, meta: st.Meta, requested: st.Requested})
	}
	p.stateMu.Unlock()
	for _, cand := range cands {
		if seen[cand.id] {
			continue
		}
		if !cand.requested {
			// Состояния, созданные только запросом метаданных для ленты,
			// не считаются загрузками: возобновляем лишь старые частичные
			// файлы, реально существующие на диске.
			if _, err := os.Stat(p.dataPath(&cand.meta)); err != nil {
				continue
			}
		}
		if p.ResumeDownload(cand.id) {
			resumed++
		}
	}
	return resumed
}

// RemoveDownload убирает загрузку из списка. Незавершённый частичный файл
// и его состояние удаляются с диска; готовый файл остаётся в папке загрузок.
func (p *P2PManager) RemoveDownload(id string) bool {
	id = strings.TrimSpace(id)
	if p == nil || id == "" {
		return false
	}
	found := false
	var cancel context.CancelFunc
	var done chan struct{}
	p.activeMu.Lock()
	if job := p.jobs[id]; job != nil {
		found = true
		job.removed = true
		job.userPaused = true
		job.waitingNetwork = false
		job.waitingPeers = false
		job.speedMBps = 0
		cancel = job.cancel
		done = job.done
		delete(p.jobs, id)
	}
	p.activeMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}

	p.stateMu.Lock()
	st := p.states[id]
	var complete bool
	var path string
	if st != nil {
		found = true
		complete = st.Complete
		path = p.dataPath(&st.Meta)
		delete(p.states, id)
		if p.stateDirty != nil {
			delete(p.stateDirty, id)
		}
	}
	p.stateMu.Unlock()
	if st != nil {
		_ = os.Remove(p.statePath(id))
		_ = os.Remove(p.statePath(id) + ".tmp")
		if !complete && path != "" {
			_ = os.Remove(path)
		}
	}
	return found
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

func (p *P2PManager) setSelfAddr(addr string) {
	addr = strings.TrimSpace(addr)
	if addr == "" || p == nil {
		return
	}
	p.mu.Lock()
	p.selfAddr = addr
	if p.selfSeeds == nil {
		p.selfSeeds = make(map[string]struct{})
	}
	p.selfSeeds[addr] = struct{}{}
	p.mu.Unlock()
}

func (p *P2PManager) getSelfAddr() string {
	if p == nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.selfAddr
}

// Start поднимает локальный HTTP-сервер раздачи чанков (на фиксированном
// порту из настроек или на свободном), запускает цикл announce и UPnP.
func (p *P2PManager) Start() error {
	p.seedMu.Lock()
	defer p.seedMu.Unlock()

	p.mu.Lock()
	fixedPort := p.fixedPort
	upnpEnabled := p.upnpEnabled
	p.mu.Unlock()

	ln, port, note, err := listenSeedListener(fixedPort)
	if err != nil {
		return fmt.Errorf("не удалось запустить P2P-сервер: %w", err)
	}
	srv := newSeedHTTPServer(p)

	p.mu.Lock()
	p.listenPort = port
	p.seedServer = srv
	p.seedRunning = true
	p.listenNote = note
	p.mu.Unlock()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("p2p seed server: %v", err)
		}
	}()
	go p.announceLoop()
	p.updateSelfAddrs(port, localLANIPStrings())
	p.syncUPnPLoop(port, upnpEnabled)
	return nil
}

// Stop останавливает локальный P2P-сервер, цикл announce и UPnP-проброс.
func (p *P2PManager) Stop() {
	p.stopOnce.Do(func() {
		close(p.stopCh)
		p.flushAllStates()
		p.syncUPnPLoop(0, false)
		p.upnpWG.Wait()

		p.seedMu.Lock()
		p.mu.Lock()
		srv := p.seedServer
		p.seedRunning = false
		p.seedServer = nil
		p.mu.Unlock()
		p.seedMu.Unlock()
		if srv != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = srv.Shutdown(ctx)
		}
		p.closeStreamServer()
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

// sourcePathByID возвращает исходный путь файла, раздаваемого по P2P.
func (p *P2PManager) sourcePathByID(id string) string {
	if p == nil {
		return ""
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if st := p.states[id]; st != nil {
		return strings.TrimSpace(st.SourcePath)
	}
	return ""
}

// LocalPath возвращает путь к локальному файлу по метаданным.
func (p *P2PManager) LocalPath(meta FileMeta) string {
	if meta.P2POnly {
		if src := p.sourcePathByID(meta.ID); src != "" {
			return src
		}
	}
	return p.dataPath(&meta)
}

// LocalPathByIDName возвращает путь к локальному файлу по id и имени.
func (p *P2PManager) LocalPathByIDName(id, name string) string {
	id = strings.TrimSpace(id)
	if src := p.sourcePathByID(id); src != "" {
		return src
	}
	if name == "" {
		name = "file"
	}
	return filepath.Join(p.dir, id+"_"+safeLocalName(name))
}

// IsP2POnly сообщает, что файл раздаётся напрямую и не хранится на сервере.
func (p *P2PManager) IsP2POnly(id string) bool {
	if p == nil {
		return false
	}
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	if st := p.states[id]; st != nil {
		return st.Meta.P2POnly
	}
	return false
}

// IsSourceShare сообщает, что текущий клиент раздаёт исходный локальный файл.
func (p *P2PManager) IsSourceShare(id string) bool {
	return p.sourcePathByID(id) != ""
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
	p.stateMu.Unlock()
	p.notifyStreamWaiters(meta.ID)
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

// IsComplete сообщает, что файл полностью доступен локально: скачан в
// ./downloads или (для P2POnly) раздаётся из исходного файла.
func (p *P2PManager) IsComplete(id string) bool {
	p.stateMu.Lock()
	st := p.states[id]
	if st == nil {
		p.stateMu.Unlock()
		return false
	}
	complete := st.Complete
	meta := st.Meta
	sourcePath := strings.TrimSpace(st.SourcePath)
	p.stateMu.Unlock()
	if !complete {
		return false
	}
	path := p.dataPath(&meta)
	if meta.P2POnly && sourcePath != "" {
		path = sourcePath
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Size() == meta.Size
}

func (p *P2PManager) localIDs() []string {
	p.stateMu.Lock()
	defer p.stateMu.Unlock()
	ids := make([]string, 0, len(p.states))
	for id, st := range p.states {
		if st == nil {
			continue
		}
		if src := strings.TrimSpace(st.SourcePath); src != "" {
			if info, err := os.Stat(src); err == nil && !info.IsDir() && info.Size() == st.Meta.Size {
				ids = append(ids, id)
				continue
			}
		}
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

// announceOnce сообщает FileServer, что мы раздаём локальные файлы на нашем порту,
// и отправляет актуальный список каналов Mumble для отслеживания исчезнувших.
func (p *P2PManager) announceOnce() {
	base, token := p.apiBase()
	if base == "" {
		return
	}
	p.reportActiveChannelsOnce(base, token)
	port := p.ListenPort()
	if port <= 0 {
		return
	}
	lanIPs := localLANIPStrings()
	if lanIPs == nil {
		lanIPs = []string{}
	}
	p.updateSelfAddrs(port, lanIPs)
	for _, id := range p.localIDs() {
		body, err := json.Marshal(map[string]any{
			"id":      id,
			"port":    port,
			"lan_ips": lanIPs,
		})
		if err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/announce", bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Auth-Token", token)
			p.configureRequest(req, 0, "")
			if resp, doErr := p.httpClient.Do(req); doErr == nil {
				if resp.StatusCode == http.StatusUnauthorized {
					p.notifyUnauthorized()
				}
				data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					var res struct {
						Addr string `json:"addr"`
					}
					if json.Unmarshal(data, &res) == nil && res.Addr != "" {
						p.setSelfAddr(res.Addr)
					}
				}
			}
		}
		cancel()
	}
}

// reportActiveChannelsOnce отправляет серверу текущий список известных каналов.
func (p *P2PManager) reportActiveChannelsOnce(base, token string) {
	ids, valid := p.activeChannelsSnapshot()
	if !valid {
		return
	}
	body, err := json.Marshal(map[string]any{"channels": ids})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/channels/active", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Auth-Token", token)
	p.configureRequest(req, 0, "")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 2048))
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
	sourcePath := strings.TrimSpace(st.SourcePath)
	have := st.chunkSet[index] || sourcePath != ""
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

	openPath := p.dataPath(&meta)
	if meta.P2POnly && sourcePath != "" {
		openPath = sourcePath
	}
	f, err := os.Open(openPath)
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

	// Ограничение скорости P2P-раздачи (0 — без задержек).
	if err := p.uploadLimiter.WaitContext(r.Context(), len(buf)); err != nil {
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

// WatchPartySourceInfo — общий источник видео комнаты Watch Party.
// Локальные пути участников на сервер не передаются.
type WatchPartySourceInfo struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // direct, torrent, magnet
	URL     string `json:"url"`
	Name    string `json:"name,omitempty"`
	Size    int64  `json:"size,omitempty"`
	AddedBy string `json:"added_by,omitempty"`
}

// WatchPartyMemberInfo — состояние участника Watch Party в ответе сервера.
type WatchPartyMemberInfo struct {
	Nick     string `json:"nick"`
	Progress int    `json:"progress"`
	Ready    bool   `json:"ready"`
	Source   string `json:"source,omitempty"`
	State    string `json:"state,omitempty"`
	Buffer   int    `json:"buffer,omitempty"`
}

// WatchPartySnapshot — снимок состояния Watch Party с FileServer.
type WatchPartySnapshot struct {
	Active      bool                            `json:"active"`
	Host        string                          `json:"host"`
	Playing     bool                            `json:"playing"`
	Position    float64                         `json:"position"`
	Speed       float64                         `json:"speed"`
	Seq         int64                           `json:"seq"`
	FreeControl bool                            `json:"free_control"`
	Members     map[string]WatchPartyMemberInfo `json:"members"`
	Sources     []WatchPartySourceInfo          `json:"sources,omitempty"`
}

// WatchPartyRequest — тело POST /api/wp/{id}.
type WatchPartyRequest struct {
	Nick        string                `json:"nick"`
	Action      string                `json:"action"`
	Progress    int                   `json:"progress"`
	Position    float64               `json:"position"`
	Speed       float64               `json:"speed"`
	Source      string                `json:"source,omitempty"`
	State       string                `json:"state,omitempty"`
	Buffer      int                   `json:"buffer,omitempty"`
	SourceInfo  *WatchPartySourceInfo `json:"source_info,omitempty"`
	SourceID    string                `json:"source_id,omitempty"`
	FreeControl *bool                 `json:"free_control,omitempty"`
}

// WatchPartyHTTPError — HTTP-ошибка FileServer при работе Watch Party.
type WatchPartyHTTPError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *WatchPartyHTTPError) Error() string {
	if e == nil {
		return "ошибка Watch Party"
	}
	if e.Body != "" {
		return fmt.Sprintf("сервер файлов ответил %s: %s", e.Status, e.Body)
	}
	return fmt.Sprintf("сервер файлов ответил %s", e.Status)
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
	p.configureRequest(req, 0, "")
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
		return snap, &WatchPartyHTTPError{
			StatusCode: resp.StatusCode,
			Status:     resp.Status,
			Body:       strings.TrimSpace(string(msg)),
		}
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
	p.configureRequest(req, channelID, "")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("сервер файлов недоступен: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, ErrChannelPasswordRequired
	}
	if resp.StatusCode != http.StatusOK {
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
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return p.fetchMetaContext(ctx, id)
}

func (p *P2PManager) fetchMetaContext(ctx context.Context, id string) (FileMeta, []string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	base, token := p.apiBase()
	if base == "" {
		return FileMeta{}, nil, errors.New("не настроен адрес файлового сервера")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/meta/"+url.PathEscape(id), nil)
	if err != nil {
		return FileMeta{}, nil, err
	}
	req.Header.Set("X-Auth-Token", token)
	p.configureRequest(req, 0, "")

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
		return FileMeta{}, nil, &serverHTTPError{
			code: resp.StatusCode,
			msg:  fmt.Sprintf("сервер файлов ответил %s: %s", resp.Status, strings.TrimSpace(string(body))),
		}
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
	p.configureRequest(req, channelID, "")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: не удалось отправить файл: %w", ErrNetworkUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, ErrChannelPasswordRequired
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := fmt.Sprintf("сервер отклонил загрузку (%s): %s", resp.Status, strings.TrimSpace(string(body)))
		if resp.StatusCode == http.StatusBadGateway ||
			resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode == http.StatusGatewayTimeout {
			return nil, fmt.Errorf("%w: %s", ErrNetworkUnavailable, msg)
		}
		return nil, errors.New(msg)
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
	// Ответ /api/upload не содержит P2PToken: сразу получаем метаданные,
	// чтобы отдавать чанки другим клиентам без задержки на обновление ленты.
	if copied {
		metaCtx, metaCancel := context.WithTimeout(ctx, 5*time.Second)
		_, _, _ = p.fetchMetaContext(metaCtx, meta.ID)
		metaCancel()
	}
	return &meta, nil
}

// shareFileRequest — метаданные локального файла для POST /api/share.
type shareFileRequest struct {
	Name        string   `json:"Name"`
	Size        int64    `json:"Size"`
	ChunkSize   int      `json:"ChunkSize"`
	ChunkHashes []string `json:"ChunkHashes"`
	ChannelID   uint32   `json:"ChannelID"`
	Sender      string   `json:"Sender"`
}

// ShareFile регистрирует локальный файл для прямой P2P-раздачи: считает
// SHA-256 чанков на месте, отправляет на сервер только метаданные и начинает
// раздавать исходный файл без копирования в ./downloads.
func (p *P2PManager) ShareFile(ctx context.Context, localPath string, channelID uint32, sender string, onProgress func(processed, total int64)) (*FileMeta, error) {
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
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if info.IsDir() {
		_ = f.Close()
		return nil, errors.New("нельзя поделиться папкой")
	}
	total := info.Size()
	chunkSize := fileChunkSizeDefault
	expectedChunks := 0
	if total > 0 {
		expectedChunks = int((total + int64(chunkSize) - 1) / int64(chunkSize))
	}
	hashes := make([]string, 0, expectedChunks)
	buf := make([]byte, chunkSize)
	var processed int64
	lastPct := int64(-1)
	var lastCall time.Time
	report := func(done int64, force bool) {
		if onProgress == nil {
			return
		}
		pct := int64(100)
		if total > 0 {
			pct = done * 100 / total
		}
		if !force {
			if pct <= lastPct {
				return
			}
			now := time.Now()
			if !lastCall.IsZero() && now.Sub(lastCall) < 100*time.Millisecond {
				return
			}
			lastPct = pct
			lastCall = now
		}
		onProgress(done, total)
	}
	for {
		if err := ctx.Err(); err != nil {
			_ = f.Close()
			return nil, err
		}
		n, readErr := io.ReadFull(f, buf)
		if readErr == io.EOF {
			break
		}
		if readErr != nil && readErr != io.ErrUnexpectedEOF {
			_ = f.Close()
			return nil, readErr
		}
		if n <= 0 {
			break
		}
		sum := sha256.Sum256(buf[:n])
		hashes = append(hashes, hex.EncodeToString(sum[:]))
		processed += int64(n)
		report(processed, false)
		if readErr == io.ErrUnexpectedEOF || (total > 0 && processed >= total) {
			break
		}
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if len(hashes) != expectedChunks || processed != total {
		return nil, errors.New("файл изменился во время подготовки к раздаче")
	}
	report(processed, true)

	reqBody, err := json.Marshal(shareFileRequest{
		Name:        filepath.Base(localPath),
		Size:        total,
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
		ChannelID:   channelID,
		Sender:      strings.TrimSpace(sender),
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/share", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Auth-Token", token)
	p.configureRequest(req, channelID, "")

	resp, err := p.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: не удалось отправить метаданные: %w", ErrNetworkUnavailable, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		p.notifyUnauthorized()
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, ErrChannelPasswordRequired
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := fmt.Sprintf("сервер отклонил P2P-раздачу (%s): %s", resp.Status, strings.TrimSpace(string(body)))
		if resp.StatusCode == http.StatusBadGateway ||
			resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode == http.StatusGatewayTimeout {
			return nil, fmt.Errorf("%w: %s", ErrNetworkUnavailable, msg)
		}
		return nil, errors.New(msg)
	}

	var meta FileMeta
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&meta); err != nil {
		return nil, fmt.Errorf("некорректный ответ сервера файлов: %w", err)
	}
	if meta.ID == "" {
		return nil, errors.New("сервер файлов не вернул ID файла")
	}
	if meta.ChunkSize <= 0 {
		meta.ChunkSize = chunkSize
	}
	if len(meta.ChunkHashes) == 0 {
		meta.ChunkHashes = hashes
	}
	meta.Name = safeLocalName(meta.Name)
	meta.P2POnly = true

	absPath, err := filepath.Abs(localPath)
	if err != nil {
		absPath = filepath.Clean(localPath)
	}
	p.registerSharedSource(meta, absPath, "")
	p.triggerAnnounce()
	// Ответ /api/share, как и /api/upload, не содержит P2PToken: сразу
	// получаем метаданные, чтобы отдавать чанки другим клиентам.
	metaCtx, metaCancel := context.WithTimeout(ctx, 5*time.Second)
	_, _, _ = p.fetchMetaContext(metaCtx, meta.ID)
	metaCancel()
	return &meta, nil
}

// registerSharedSource сохраняет состояние файла, раздаваемого из исходного
// локального пути, и помечает все чанки доступными.
func (p *P2PManager) registerSharedSource(meta FileMeta, sourcePath, p2pToken string) {
	if meta.ChunkSize <= 0 {
		meta.ChunkSize = fileChunkSizeDefault
	}
	meta.Name = safeLocalName(meta.Name)
	p.stateMu.Lock()
	st := p.states[meta.ID]
	if st == nil {
		st = &localFileState{}
		p.states[meta.ID] = st
	}
	st.Meta = meta
	st.SourcePath = strings.TrimSpace(sourcePath)
	st.Complete = true
	st.Requested = true
	st.UserPaused = false
	st.chunkSet = make(map[int]bool, len(meta.ChunkHashes))
	st.Chunks = make([]int, 0, len(meta.ChunkHashes))
	for i := range meta.ChunkHashes {
		st.chunkSet[i] = true
		st.Chunks = append(st.Chunks, i)
	}
	if tok := strings.TrimSpace(p2pToken); tok != "" {
		st.P2PToken = tok
	}
	_ = p.saveStateNowLocked(st)
	p.stateMu.Unlock()
	p.notifyStreamWaiters(meta.ID)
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

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	p.activeMu.Lock()
	if p.active == nil {
		p.active = make(map[string]bool)
	}
	if p.jobs == nil {
		p.jobs = make(map[string]*downloadJob)
	}
	if p.active[id] {
		p.activeMu.Unlock()
		return nil, errors.New("файл уже скачивается")
	}
	job := p.jobs[id]
	if job != nil && job.done != nil {
		select {
		case <-job.done:
			job = nil
		default:
		}
	}
	if job == nil {
		job = &downloadJob{id: id, done: make(chan struct{}), resume: make(chan struct{}, 1)}
		p.jobs[id] = job
	}
	job.active = true
	job.userPaused = false
	job.waitingNetwork = false
	job.removed = false
	job.waitingPeers = false
	job.speedMBps = 0
	job.cancel = cancel
	job.resume = make(chan struct{}, 1)
	p.active[id] = true
	p.activeMu.Unlock()
	p.setStateFlags(id, true, false)

	completed := false
	jobTracked := false
	defer func() {
		cancel()
		p.activeMu.Lock()
		if p.active != nil {
			delete(p.active, id)
		}
		if p.jobs != nil {
			if cur := p.jobs[id]; cur == job {
				cur.active = false
				cur.cancel = nil
				cur.speedMBps = 0
				cur.waitingPeers = false
				cur.waitingNetwork = false
				if !completed && !cur.userPaused && !cur.removed && !jobTracked {
					delete(p.jobs, id)
				}
			}
		}
		if job.done != nil {
			select {
			case <-job.done:
			default:
				close(job.done)
			}
		}
		p.activeMu.Unlock()
	}()

	jobState := func() (paused, removed bool) {
		p.activeMu.Lock()
		defer p.activeMu.Unlock()
		if job.userPaused {
			paused = true
		}
		if job.removed || (p.jobs != nil && p.jobs[id] != job) {
			removed = true
		}
		return paused, removed
	}

	base, token := p.apiBase()
	if base == "" {
		return nil, errors.New("не настроен адрес файлового сервера")
	}

	var serverUnavailable atomic.Bool
	var meta FileMeta
	var seeds []string
	metaBackoff := networkRetryMin
	for {
		var err error
		meta, seeds, err = p.fetchMetaContext(runCtx, id)
		if err == nil {
			p.setJobWaitingNetwork(job, false)
			break
		}
		if paused, removed := jobState(); paused {
			return nil, ErrDownloadPaused
		} else if removed {
			return nil, ErrDownloadRemoved
		}
		if p.IsComplete(id) {
			if localMeta, ok := p.getStateMeta(id); ok {
				if onProgress != nil {
					onProgress(localMeta.Size, localMeta.Size, 0)
				}
				return &localMeta, nil
			}
		}
		// Сервер мог уже удалить файл (например, после очистки канала), но
		// локальное состояние и P2P-сиды позволяют докачать оставшиеся чанки.
		if isHTTPStatus(err, http.StatusNotFound) {
			if localMeta, ok := p.getStateMeta(id); ok && localMeta.ID != "" && len(localMeta.ChunkHashes) > 0 {
				meta = localMeta
				seeds = nil
				serverUnavailable.Store(true)
				break
			}
			return nil, err
		}
		if runCtx.Err() != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		if !isNetworkUnavailableError(err) {
			return nil, err
		}
		// Сетевой обрыв: оставляем задачу ждать восстановление сети и
		// повторяем загрузку метаданных после backoff/переподключения.
		p.syncJobFromState(job, id)
		p.setJobWaitingNetwork(job, true)
		if !p.waitForNetworkRetry(runCtx, job, &metaBackoff) {
			if paused, removed := jobState(); paused {
				return nil, ErrDownloadPaused
			} else if removed {
				return nil, ErrDownloadRemoved
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, err
		}
		p.setJobWaitingNetwork(job, false)
	}
	p2pToken := p.getP2PToken(id)
	if meta.Size < 0 {
		return nil, errors.New("некорректный размер файла")
	}
	if meta.ChunkSize <= 0 {
		meta.ChunkSize = fileChunkSizeDefault
	}
	if meta.P2POnly {
		// Сервер хранит только метаданные — WebSeed недоступен.
		serverUnavailable.Store(true)
	}
	if p.IsComplete(id) {
		if onProgress != nil {
			onProgress(meta.Size, meta.Size, 0)
		}
		return &meta, nil
	}
	var seedsMu sync.RWMutex
	var seedsCount atomic.Int32
	seedsCount.Store(int32(len(seeds)))
	setSeeds := func(list []string) {
		seedsMu.Lock()
		seeds = list
		seedsMu.Unlock()
		seedsCount.Store(int32(len(list)))
	}
	getSeeds := func() []string {
		seedsMu.RLock()
		defer seedsMu.RUnlock()
		if len(seeds) == 0 {
			return nil
		}
		return append([]string(nil), seeds...)
	}
	p.updateDownloadJob(job, func(j *downloadJob) {
		j.name = meta.Name
		j.total = meta.Size
		j.seeds = len(seeds)
		j.serverUnavailable = serverUnavailable.Load()
	})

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
		completed = true
		jobTracked = true
		p.updateDownloadJob(job, func(j *downloadJob) {
			j.name = meta.Name
			j.total = 0
			j.doneBytes = 0
			j.progress = 1
			j.speedMBps = 0
			j.serverUnavailable = serverUnavailable.Load()
		})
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
		st.ServerChunks = 0
		st.PeerChunks = 0
		if err := f.Truncate(meta.Size); err != nil {
			p.stateMu.Unlock()
			return nil, fmt.Errorf("не удалось подготовить файл: %w", err)
		}
	}
	st.Meta = meta
	st.Requested = true
	jobTracked = true
	var missing []int
	for i := range meta.ChunkHashes {
		if !st.chunkSet[i] {
			missing = append(missing, i)
		}
	}
	_ = p.saveStateNowLocked(st)
	p.stateMu.Unlock()
	p.notifyStreamWaiters(id)
	p.notifyStreamFileWaiters(path)
	// Сообщаем серверу, что мы тоже раздаём уже скачанные чанки.
	p.triggerAnnounce()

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
		p.notifyStreamWaiters(id)
		p.triggerAnnounce()
		completed = true
		p.updateDownloadJob(job, func(j *downloadJob) {
			j.name = meta.Name
			j.total = meta.Size
			j.doneBytes = meta.Size
			j.progress = 1
			j.speedMBps = 0
			j.serverUnavailable = serverUnavailable.Load()
		})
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

	reportProgress := func() {
		done := doneBytes.Load()
		elapsed := time.Since(startedAt).Seconds()
		speed := 0.0
		if elapsed > 0 {
			speed = float64(done-initialDone) / elapsed / (1024 * 1024)
		}
		if speed < 0 {
			speed = 0
		}
		progress := 0.0
		if meta.Size > 0 {
			progress = float64(done) / float64(meta.Size)
			if progress > 1 {
				progress = 1
			}
		}
		p.updateDownloadJob(job, func(j *downloadJob) {
			j.name = meta.Name
			j.doneBytes = done
			j.total = meta.Size
			j.progress = progress
			j.speedMBps = speed
			j.seeds = int(seedsCount.Load())
			j.serverUnavailable = serverUnavailable.Load()
		})
		if onProgress != nil {
			onProgress(done, meta.Size, speed)
		}
	}
	reportProgress()

	progressStop := make(chan struct{})
	var progressWG sync.WaitGroup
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
	progressWG.Add(1)
	go func() {
		defer progressWG.Done()
		ticker := time.NewTicker(downloadSeedsRefreshInterval)
		defer ticker.Stop()
		for {
			select {
			case <-progressStop:
				return
			case <-ticker.C:
				if runCtx.Err() != nil {
					return
				}
				fetchCtx, fetchCancel := context.WithTimeout(runCtx, 5*time.Second)
				_, newSeeds, metaErr := p.fetchMetaContext(fetchCtx, id)
				fetchCancel()
				if metaErr != nil {
					continue
				}
				setSeeds(newSeeds)
				wake := false
				p.updateDownloadJob(job, func(j *downloadJob) {
					j.seeds = len(newSeeds)
					if j.waitingPeers && len(newSeeds) > 0 {
						j.waitingPeers = false
						wake = true
					}
				})
				if wake {
					p.signalJobResume(job)
				}
			}
		}
	}()

	var firstErr error
	roundBackoff := networkRetryMin

	for {
		// Пересчитываем недостающие чанки: часть могла докачаться в прошлом раунде.
		p.stateMu.Lock()
		missing = missing[:0]
		if st := p.states[id]; st != nil {
			for i := range meta.ChunkHashes {
				if !st.chunkSet[i] {
					missing = append(missing, i)
				}
			}
		}
		p.stateMu.Unlock()
		if len(missing) == 0 {
			break
		}
		if runCtx.Err() != nil {
			break
		}

		roundCtx, roundCancel := context.WithCancel(runCtx)
		var wg sync.WaitGroup
		var errOnce sync.Once
		var errMu sync.Mutex
		var roundErr error
		var fatalErr error
		recordRoundErr := func(err error) {
			errMu.Lock()
			if roundErr == nil {
				roundErr = err
			}
			errMu.Unlock()
		}
		recordFatalErr := func(err error) {
			errOnce.Do(func() {
				fatalErr = err
				roundCancel()
			})
		}
		var failedSeeds sync.Map
		roundSeeds := getSeeds()
		roundToken := p2pToken
		if newToken := p.getP2PToken(id); newToken != "" {
			roundToken = newToken
			p2pToken = newToken
		}
		roundMissing := append([]int(nil), missing...)

		// Динамическая выдача чанков без отдельной горутины: воркеры сами
		// забирают следующий чанк, приоритетные (запрошенные потоковым
		// плеером) идут первыми, остальные — по порядку.
		var roundMu sync.Mutex
		pending := make(map[int]bool, len(roundMissing))
		for _, idx := range roundMissing {
			pending[idx] = true
		}
		nextSeq := 0
		nextChunk := func() (int, bool) {
			roundMu.Lock()
			defer roundMu.Unlock()
			if roundCtx.Err() != nil || len(pending) == 0 {
				return 0, false
			}
			chosen := -1
			var bestPriority int64
			job.priorityMu.Lock()
			for idx, pri := range job.priority {
				if pri > bestPriority && pending[idx] {
					bestPriority = pri
					chosen = idx
				}
			}
			job.priorityMu.Unlock()
			if chosen < 0 {
				for nextSeq < len(roundMissing) && !pending[roundMissing[nextSeq]] {
					nextSeq++
				}
				if nextSeq >= len(roundMissing) {
					return 0, false
				}
				chosen = roundMissing[nextSeq]
				nextSeq++
			}
			delete(pending, chosen)
			return chosen, true
		}
		for i := 0; i < fileDownloadWorkers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					idx, ok := nextChunk()
					if !ok {
						return
					}
					if roundCtx.Err() != nil {
						return
					}
					skipServer := serverUnavailable.Load()
					data, fromPeer, fetchErr := p.fetchChunkWithSource(roundCtx, base, token, roundToken, &meta, roundSeeds, idx, &failedSeeds, skipServer)
					if fetchErr != nil {
						if roundCtx.Err() != nil {
							return
						}
						if errors.Is(fetchErr, errServerFileUnavailable) {
							serverUnavailable.Store(true)
							p.updateDownloadJob(job, func(j *downloadJob) { j.serverUnavailable = true })
							recordRoundErr(fetchErr)
							continue
						}
						if serverUnavailable.Load() {
							recordRoundErr(fetchErr)
							continue
						}
						if isNetworkUnavailableError(fetchErr) {
							recordRoundErr(fmt.Errorf("чанк %d: %w", idx, fetchErr))
							return
						}
						recordFatalErr(fmt.Errorf("чанк %d: %w", idx, fetchErr))
						return
					}
					off, _ := chunkRange(&meta, idx)
					if _, writeErr := f.WriteAt(data, off); writeErr != nil {
						recordFatalErr(fmt.Errorf("запись чанка %d: %w", idx, writeErr))
						return
					}
					doneBytes.Add(int64(len(data)))
					p.markChunkWithSource(&meta, idx, fromPeer)
					job.clearPriority(idx)
				}
			}()
		}
		wg.Wait()
		roundCancel()

		if runCtx.Err() != nil {
			break
		}
		paused, removed := jobState()
		if paused || removed {
			break
		}
		if fatalErr != nil {
			firstErr = fatalErr
			break
		}
		errMu.Lock()
		gotRoundErr := roundErr
		errMu.Unlock()
		if gotRoundErr != nil && !serverUnavailable.Load() {
			if isNetworkUnavailableError(gotRoundErr) {
				// Сетевой обрыв: не завершаем загрузку ошибкой, а ждём
				// восстановления сети (или немедленного сигнала Resume).
				p.setJobWaitingNetwork(job, true)
				reportProgress()
				if !p.waitForNetworkRetry(runCtx, job, &roundBackoff) {
					break
				}
				p.setJobWaitingNetwork(job, false)
				continue
			}
			firstErr = gotRoundErr
			break
		}
		if gotRoundErr == nil && !serverUnavailable.Load() {
			// Раунд завершился без ошибок, но чанки ещё остались — повторим.
			roundBackoff = networkRetryMin
			continue
		}

		// Сервер удалил файл: продолжаем ждать P2P-сиды и периодически
		// обновляем их список через /api/meta.
		p.updateDownloadJob(job, func(j *downloadJob) {
			j.waitingPeers = true
			j.speedMBps = 0
			j.serverUnavailable = true
		})
		if _, newSeeds, metaErr := p.fetchMetaContext(runCtx, id); metaErr == nil {
			setSeeds(newSeeds)
			if newToken := p.getP2PToken(id); newToken != "" {
				p2pToken = newToken
			}
			p.updateDownloadJob(job, func(j *downloadJob) {
				j.seeds = len(newSeeds)
				j.serverUnavailable = true
				j.waitingPeers = len(newSeeds) == 0
			})
		} else if isHTTPStatus(metaErr, http.StatusNotFound) {
			setSeeds(nil)
			p.updateDownloadJob(job, func(j *downloadJob) { j.seeds = 0 })
		}
		timer := time.NewTimer(peerWaitRetryInterval)
		resumeCh := p.jobResumeChan(job)
		select {
		case <-runCtx.Done():
			timer.Stop()
		case <-resumeCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case <-timer.C:
		}
		if runCtx.Err() != nil {
			break
		}
	}

	close(progressStop)
	cancel()
	progressWG.Wait()

	paused, removed := jobState()
	if paused {
		closeFile = false
		_ = f.Close()
		return nil, ErrDownloadPaused
	}
	if removed {
		closeFile = false
		_ = f.Close()
		return nil, ErrDownloadRemoved
	}
	if runCtx.Err() != nil && ctx.Err() != nil {
		closeFile = false
		_ = f.Close()
		return nil, ctx.Err()
	}
	if firstErr != nil {
		closeFile = false
		_ = f.Close()
		return nil, firstErr
	}

	// Проверяем, что все чанки действительно на месте (после ожидания пиров
	// цикл мог выйти только по завершении или отмене).
	p.stateMu.Lock()
	allDone := false
	if st := p.states[id]; st != nil {
		allDone = len(st.chunkSet) >= len(meta.ChunkHashes)
	}
	p.stateMu.Unlock()
	if !allDone {
		closeFile = false
		_ = f.Close()
		return nil, errors.New("загрузка не завершена")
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
	completed = true

	finalSpeed := 0.0
	if elapsed := time.Since(startedAt).Seconds(); elapsed > 0 {
		finalSpeed = float64(meta.Size-initialDone) / elapsed / (1024 * 1024)
	}
	p.updateDownloadJob(job, func(j *downloadJob) {
		j.name = meta.Name
		j.total = meta.Size
		j.doneBytes = meta.Size
		j.progress = 1
		j.speedMBps = 0
		j.waitingPeers = false
		j.seeds = int(seedsCount.Load())
		j.serverUnavailable = serverUnavailable.Load()
	})
	if onProgress != nil {
		onProgress(meta.Size, meta.Size, finalSpeed)
	}
	return &meta, nil
}

// markChunk запоминает успешно записанный на диск чанк.
func (p *P2PManager) markChunk(meta *FileMeta, idx int) {
	p.markChunkWithSource(meta, idx, false)
}

// markChunkWithSource запоминает чанк и учитывает, откуда он получен.
func (p *P2PManager) markChunkWithSource(meta *FileMeta, idx int, fromPeer bool) {
	p.stateMu.Lock()
	st := p.states[meta.ID]
	if st == nil {
		p.stateMu.Unlock()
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
		if fromPeer {
			st.PeerChunks++
		} else {
			st.ServerChunks++
		}
	}
	if len(st.chunkSet) >= len(meta.ChunkHashes) {
		st.Complete = true
		_ = p.saveStateNowLocked(st)
		p.stateMu.Unlock()
		p.notifyStreamWaiters(meta.ID)
		return
	}
	p.markStateDirtyLocked(st)
	p.stateMu.Unlock()
	p.notifyStreamWaiters(meta.ID)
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
	data, _, err := p.fetchChunkWithSource(ctx, base, token, p2pToken, meta, seeds, index, failedSeeds, false)
	return data, err
}

func (p *P2PManager) fetchChunkWithOptions(ctx context.Context, base, token, p2pToken string, meta *FileMeta, seeds []string, index int, failedSeeds *sync.Map, serverUnavailable bool) ([]byte, error) {
	data, _, err := p.fetchChunkWithSource(ctx, base, token, p2pToken, meta, seeds, index, failedSeeds, serverUnavailable)
	return data, err
}

// fetchChunkWithSource скачивает чанк и сообщает, получен ли он от P2P-сида
// (true) или от FileServer (false).
func (p *P2PManager) fetchChunkWithSource(ctx context.Context, base, token, p2pToken string, meta *FileMeta, seeds []string, index int, failedSeeds *sync.Map, serverUnavailable bool) ([]byte, bool, error) {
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
		url         string
		token       string
		isSeed      bool
		isServer    bool
		seed        string
		lastForSeed bool
	}
	sources := make([]chunkSource, 0, len(seeds)*2+1)
	ownPort := p.ListenPort()
	if n := len(seeds); n > 0 {
		for i := 0; i < n; i++ {
			seed := strings.TrimSpace(seeds[(index+i)%n])
			if seed == "" || p.isSelfSeed(seed) {
				continue
			}
			if failedSeeds != nil {
				if _, bad := failedSeeds.Load(seed); bad {
					continue
				}
			}
			candidates := []string{seed}
			// Два клиента на одном компьютере видят друг друга под одним
			// внешним IP сервера; без NAT-loopback помогаем им через 127.0.0.1.
			// Для LAN-адресов fallback на loopback не нужен.
			if host, port, err := net.SplitHostPort(seed); err == nil {
				ip := net.ParseIP(host)
				isLoopback := strings.EqualFold(host, "localhost") ||
					(ip != nil && ip.IsLoopback())
				isLAN := ip != nil && ip.IsPrivate()
				if !isLoopback && !isLAN && port != strconv.Itoa(ownPort) {
					candidates = append([]string{net.JoinHostPort("127.0.0.1", port)}, candidates...)
				}
			}
			for ci, candidate := range candidates {
				sources = append(sources, chunkSource{
					url:         "http://" + candidate + "/p2p/chunk/" + url.PathEscape(meta.ID) + "/" + strconv.Itoa(index),
					token:       seedToken,
					isSeed:      true,
					seed:        seed,
					lastForSeed: ci == len(candidates)-1,
				})
			}
		}
	}
	serverGone := serverUnavailable || meta.P2POnly
	if !serverGone {
		// Главный сервер — надёжный WebSeed-источник.
		sources = append(sources, chunkSource{
			url:      base + "/api/chunk/" + url.PathEscape(meta.ID) + "/" + strconv.Itoa(index),
			token:    token,
			isServer: true,
		})
	}

	var lastErr error
	for _, src := range sources {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		idleTimeout := chunkIdleTimeout
		if src.isSeed {
			// Недоступный пир не должен надолго задерживать переход к следующему источнику.
			idleTimeout = chunkPeerIdleTimeout
		}
		data, err := p.downloadChunkURL(ctx, src.url, src.token, length, wantHash, idleTimeout)
		if err == nil {
			if limitErr := p.downloadLimiter.WaitContext(ctx, len(data)); limitErr != nil {
				return nil, false, limitErr
			}
			return data, src.isSeed, nil
		}
		if src.isServer {
			var httpErr *chunkHTTPError
			if errors.As(err, &httpErr) && httpErr.code == http.StatusNotFound {
				serverGone = true
				lastErr = errServerFileUnavailable
				continue
			}
		}
		lastErr = err
		if src.isSeed && src.lastForSeed && failedSeeds != nil {
			// 404/416 означают лишь, что у пира нет этого чанка (частичная раздача),
			// а сетевые ошибки, отказ авторизации или битый SHA256 — что сид бесполезен.
			var httpErr *chunkHTTPError
			if !errors.As(err, &httpErr) || (httpErr.code != http.StatusNotFound && httpErr.code != http.StatusRequestedRangeNotSatisfiable) {
				failedSeeds.Store(src.seed, true)
			}
		}
	}
	if serverGone {
		return nil, false, errServerFileUnavailable
	}
	if lastErr == nil {
		lastErr = errors.New("нет доступных источников чанка")
	}
	return nil, false, lastErr
}

// chunkActivityReader сбрасывает таймаут простоя при каждом получении данных.
type chunkActivityReader struct {
	r     io.Reader
	reset func()
}

func (r *chunkActivityReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 && r.reset != nil {
		r.reset()
	}
	return n, err
}

// chunkRequestError выбирает ошибку запроса: отмену родителя, таймаут простоя
// или исходную сетевую ошибку.
func chunkRequestError(parent, reqCtx context.Context, err error) error {
	if parent != nil && parent.Err() != nil {
		return parent.Err()
	}
	if cause := context.Cause(reqCtx); cause != nil && !errors.Is(cause, context.Canceled) {
		return cause
	}
	return err
}

// downloadChunkURL скачивает один чанк, проверяя его размер и SHA256.
// idleTimeout ограничивает простой (отсутствие новых данных), но не общую
// длительность передачи, чтобы медленный, но стабильный канал не обрывался.
func (p *P2PManager) downloadChunkURL(ctx context.Context, rawURL, token string, expected int64, wantHash string, idleTimeout time.Duration) ([]byte, error) {
	if idleTimeout <= 0 {
		idleTimeout = chunkIdleTimeout
	}
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(idleTimeout, func() {
		cancel(fmt.Errorf("%w (%s без данных)", errChunkStalled, idleTimeout))
	})
	defer timer.Stop()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Auth-Token", token)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, chunkRequestError(ctx, reqCtx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, &chunkHTTPError{code: resp.StatusCode}
	}

	body := io.Reader(&chunkActivityReader{
		r:     resp.Body,
		reset: func() { timer.Reset(idleTimeout) },
	})
	data, err := io.ReadAll(io.LimitReader(body, expected+1))
	if err != nil {
		return nil, chunkRequestError(ctx, reqCtx, err)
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
	p.configureRequest(req, 0, "")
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
	p.configureRequest(req, 0, "")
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
