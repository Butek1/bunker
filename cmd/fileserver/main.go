// Command bunker-server — лёгкий HTTPS-сервер файлов и WebSeed для Bunker.
//
// Запускается рядом с mumble-server.exe и mediamtx.exe на мини-ПК:
//
//	bunker-server.exe -token secret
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
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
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
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// ServerVersion — текущая версия сервера Bunker (синхронизируется с AppVersion).
	ServerVersion = "1.0.10"

	chunkSize  = 1 << 20 // 1 МБ
	seedTTL    = 60 * time.Second
	copyBuffer = 64 * 1024
	wpIdleTTL  = 3 * time.Hour

	defaultMumblePort = 64738
	defaultMTXPort    = 8554
	defaultFilePort   = 8443

	// Сколько минут хранить историю/файлы канала после его исчезновения.
	defaultChannelCleanupMin = 10
	// Устаревшие данные клиентов-наблюдателей каналов считаются неактуальными.
	channelReportTTL = 75 * time.Second

	// Репозиторий и имя бинарника по умолчанию для команды update.
	defaultServerUpdateRepo   = "Butek1/bunker"
	defaultServerReleaseAsset = "bunker-server.exe"

	// Мягкий лимит памяти Go для fileserver: ограничивает рост кучи при
	// параллельных загрузках/раздаче чанков. Переопределяется через GOMEMLIMIT.
	defaultServerMemoryLimit = 256 << 20
)

// Буферы горячих HTTP-обработчиков переиспользуются через sync.Pool,
// чтобы не выделять 64 КБ / 1 МБ на каждый запрос.
var (
	uploadCopyBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, copyBuffer)
			return &buf
		},
	}
	chunkReadBufPool = sync.Pool{
		New: func() any {
			buf := make([]byte, chunkSize)
			return &buf
		},
	}
)

// applyMemoryLimit задаёт мягкий лимит памяти Go, если он не задан
// пользователем через GOMEMLIMIT. Возвращает действующий лимит в байтах.
func applyMemoryLimit() int64 {
	current := debug.SetMemoryLimit(-1)
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) != "" {
		return current
	}
	debug.SetMemoryLimit(defaultServerMemoryLimit)
	return defaultServerMemoryLimit
}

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
	// P2POnly означает, что байты файла не хранятся на сервере: он принял
	// только метаданные и SHA-256 чанков, а раздача идёт напрямую от клиентов.
	P2POnly bool `json:"P2POnly,omitempty"`
}

// fileListEntry — элемент ответа GET /api/files?channel=<id>.
type fileListEntry struct {
	ID        string    `json:"ID"`
	Name      string    `json:"Name"`
	Size      int64     `json:"Size"`
	Sender    string    `json:"Sender"`
	ChannelID uint32    `json:"ChannelID"`
	CreatedAt time.Time `json:"CreatedAt"`
	P2POnly   bool      `json:"P2POnly,omitempty"`
}

// ChannelMessage — сообщение истории канала (текст, файл или видео).
// Хранится отдельно по каналам в baseDir/state/messages/<channel>.json.
type ChannelMessage struct {
	ID        string    `json:"ID"`
	ChannelID uint32    `json:"ChannelID"`
	Sender    string    `json:"Sender"`
	Kind      string    `json:"Kind"` // "text" | "file" | "video"
	Text      string    `json:"Text,omitempty"`
	FileID    string    `json:"FileID,omitempty"`
	FileKind  string    `json:"FileKind,omitempty"`
	FileSize  int64     `json:"FileSize,omitempty"`
	FileName  string    `json:"FileName,omitempty"`
	Time      time.Time `json:"Time"`
}

// presenceEntry — последний известный голосовой канал пользователя (ник -> канал).
type presenceEntry struct {
	ChannelID uint32
	Seen      time.Time
}

const (
	maxChannelMessages  = 500
	presenceTTL         = 30 * time.Second
	messageDedupeWindow = 15 * time.Second
)

// wpSource — общий источник видео для комнаты Watch Party.
// Сервер хранит только метаданные ссылки, локальные пути участников не передаются.
type wpSource struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // direct, torrent, magnet
	URL     string `json:"url"`
	Name    string `json:"name,omitempty"`
	Size    int64  `json:"size,omitempty"`
	AddedBy string `json:"added_by,omitempty"`
}

// wpMember — состояние участника совместного просмотра на сервере.
type wpMember struct {
	Nick     string `json:"nick"`
	Progress int    `json:"progress"`
	Ready    bool   `json:"ready"`
	Source   string `json:"source,omitempty"` // id источника или "local"
	State    string `json:"state,omitempty"`  // idle, loading, buffering, ready, playing, error
	Buffer   int    `json:"buffer,omitempty"` // 0..100 буфер/докачка
}

// wpState — серверное состояние Watch Party для одного файла.
type wpState struct {
	Active       bool
	Host         string
	Playing      bool
	Position     float64
	Speed        float64
	UpdatedAt    time.Time
	LastSeen     time.Time
	Seq          int64
	Members      map[string]*wpMember
	Sources      []wpSource
	FreeControl  bool
	NextSourceID int
}

// wpSnapshot — ответ GET/POST /api/wp/{id}.
type wpSnapshot struct {
	Active      bool                 `json:"active"`
	Host        string               `json:"host"`
	Playing     bool                 `json:"playing"`
	Position    float64              `json:"position"`
	Speed       float64              `json:"speed"`
	Seq         int64                `json:"seq"`
	FreeControl bool                 `json:"free_control"`
	Members     map[string]*wpMember `json:"members"`
	Sources     []wpSource           `json:"sources,omitempty"`
}

// wpRequest — тело POST /api/wp/{id}.
type wpRequest struct {
	Nick        string    `json:"nick"`
	Action      string    `json:"action"`
	Progress    int       `json:"progress"`
	Position    float64   `json:"position"`
	Speed       float64   `json:"speed"`
	Source      string    `json:"source,omitempty"`
	State       string    `json:"state,omitempty"`
	Buffer      int       `json:"buffer,omitempty"`
	SourceInfo  *wpSource `json:"source_info,omitempty"`
	SourceID    string    `json:"source_id,omitempty"`
	FreeControl *bool     `json:"free_control,omitempty"`
}

const (
	wpSpeedMin     = 0.25
	wpSpeedMax     = 4.0
	wpSpeedDefault = 1.0
)

// normalizeWatchPartySpeed приводит скорость просмотра к допустимому диапазону.
func normalizeWatchPartySpeed(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return wpSpeedDefault
	}
	if v < wpSpeedMin {
		v = wpSpeedMin
	}
	if v > wpSpeedMax {
		v = wpSpeedMax
	}
	return math.Round(v*100) / 100
}

// normalizeWatchPartyState приводит состояние участника к допустимому значению.
func normalizeWatchPartyState(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	switch v {
	case "idle", "loading", "buffering", "ready", "playing", "paused", "error":
		return v
	default:
		return ""
	}
}

func sanitizeWatchPartySource(src wpSource) (wpSource, bool) {
	src.ID = strings.TrimSpace(src.ID)
	src.Kind = strings.ToLower(strings.TrimSpace(src.Kind))
	src.URL = strings.TrimSpace(src.URL)
	src.Name = strings.TrimSpace(src.Name)
	src.AddedBy = strings.TrimSpace(src.AddedBy)
	if len(src.URL) == 0 || len(src.URL) > 4096 {
		return src, false
	}
	lower := strings.ToLower(src.URL)
	if strings.HasPrefix(lower, "magnet:?") {
		src.Kind = "magnet"
	} else if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		looksTorrent := strings.HasSuffix(strings.SplitN(lower, "?", 2)[0], ".torrent")
		if looksTorrent || src.Kind == "torrent" {
			src.Kind = "torrent"
		} else {
			src.Kind = "direct"
		}
	} else {
		return src, false
	}
	if src.Kind != "direct" && src.Kind != "torrent" && src.Kind != "magnet" {
		return src, false
	}
	if rs := []rune(src.Name); len(rs) > 256 {
		src.Name = string(rs[:256])
	}
	if src.Size < 0 {
		src.Size = 0
	}
	if src.Size > 1<<50 {
		src.Size = 0
	}
	if rs := []rune(src.ID); len(rs) > 64 {
		src.ID = string(rs[:64])
	}
	if rs := []rune(src.AddedBy); len(rs) > 64 {
		src.AddedBy = string(rs[:64])
	}
	return src, true
}

// metaResponse — ответ /api/meta/{id}: метаданные плюс живые P2P-сиды.
type metaResponse struct {
	FileMeta
	Seeds    []string `json:"Seeds"`
	P2PToken string   `json:"P2PToken"`
}

// serverUser — зарегистрированный друг с персональным токеном и паролем MediaMTX.
type serverUser struct {
	Token     string    `json:"token"`
	MTXPass   string    `json:"mtx_pass"`
	CertFP    string    `json:"cert_fp"`
	CreatedAt time.Time `json:"created_at"`
}

// serverInvite — инвайт-код с ограниченным числом активаций.
type serverInvite struct {
	Code      string    `json:"code"`
	UsesLeft  int       `json:"uses_left"`
	CreatedAt time.Time `json:"created_at"`
}

// registerRequest — тело POST /api/register.
type registerRequest struct {
	Nick       string `json:"nick"`
	CertFP     string `json:"cert_fp"`
	InviteCode string `json:"invite_code"`
}

// registerResponse — параметры доступа, выданные при регистрации.
type registerResponse struct {
	Nick       string `json:"nick"`
	Token      string `json:"token"`
	MTXAuth    string `json:"mtx_auth"`
	PublicIP   string `json:"public_ip"`
	MumblePort int    `json:"mumble_port"`
	MTXPort    int    `json:"mtx_port"`
	FilePort   int    `json:"file_port"`
	MumblePass string `json:"mumble_pass"`
}

// serverConfig — настройки fileserver.json.
type serverConfig struct {
	Token             string                   `json:"token"`
	MaxStorageMB      int64                    `json:"max_storage_mb"`
	PublicIP          string                   `json:"public_ip"`
	MumblePort        int                      `json:"mumble_port"`
	MTXPort           int                      `json:"mtx_port"`
	FilePort          int                      `json:"file_port"`
	MumblePass        string                   `json:"mumble_pass"`
	AutoStartServers  bool                     `json:"auto_start_servers"`
	ChannelCleanupMin int                      `json:"channel_cleanup_min"`
	Users             map[string]*serverUser   `json:"users"`
	Invites           map[string]*serverInvite `json:"invites"`
}

// fileServer хранит метаданные и сидов в памяти, а файлы — на диске.
type fileServer struct {
	token        string
	uploadsDir   string
	baseDir      string
	ttl          time.Duration
	configPath   string
	maxStorageMB int64

	cfgMu              sync.Mutex
	saveMu             sync.Mutex
	publicIP           string
	mumblePort         int
	mtxPort            int
	filePort           int
	mumblePass         string
	autoStartServers   bool
	channelCleanupMin  int
	channelCleanupUnit time.Duration // для тестов; 0 — time.Minute
	users              map[string]*serverUser
	invites            map[string]*serverInvite

	// Управление собственным HTTPS-слушателем и дочерними процессами.
	externalHTTP     bool // true в тестах с httptest.NewServer: не поднимать свой слушатель
	certPath         string
	keyPath          string
	httpRestartMu    sync.Mutex
	httpMu           sync.Mutex
	httpServer       *http.Server
	httpListener     net.Listener
	httpDone         chan struct{}
	httpRunning      bool
	httpPort         int
	supOnce          sync.Once
	sup              *processSupervisor
	procLauncher     processLauncher
	procRestartDelay time.Duration
	commandRunner    processCommandRunner
	restartCh        chan struct{}

	// Пароль SuperUser Mumble хранится только в памяти до применения -supw.
	pendingSuperUserMu   sync.Mutex
	pendingSuperUserPass string

	mu    sync.Mutex
	files map[string]*FileMeta
	// retired хранит метаданные файлов, удалённых с диска при очистке канала:
	// сервер больше не отдаёт их чанки, но продолжает сообщать активные
	// P2P-сиды по /api/meta/{id}, чтобы начатые загрузки могли завершиться.
	retired map[string]*FileMeta
	seeds   map[string]map[string]time.Time
	// seedOwners сопоставляет id файла и адрес сида с ником владельца
	// (по персональному токену из /api/announce) для отзыва через deluser.
	seedOwners map[string]map[string]string

	wpMu         sync.Mutex
	watchParties map[string]*wpState

	// История чата, пароли каналов и присутствие пользователей.
	historyMu           sync.Mutex
	historyLoaded       bool
	messages            map[uint32][]ChannelMessage
	messagesLoaded      map[uint32]bool
	messageVersions     map[uint32]string
	messageVersionNonce string
	messageVersionSeq   uint64
	channelPasswords    map[uint32]string
	presence            map[string]presenceEntry

	// Отслеживание исчезновения каналов и одноразовые таймеры очистки.
	channelTracker channelCleanupTracker
}

func main() {
	log.SetFlags(log.LstdFlags)
	if limit := applyMemoryLimit(); limit > 0 && limit < 1<<60 {
		log.Printf("лимит памяти Go: %d МБ", limit>>20)
	}
	log.Printf("Bunker Server %s", displayServerVersion(ServerVersion))

	addr := flag.String("addr", ":8443", "адрес HTTPS-сервера")
	dir := flag.String("dir", ".", "рабочая папка (uploads, сертификаты)")
	tokenFlag := flag.String("token", "", "токен X-Auth-Token (иначе fileserver.json или случайный)")
	ttl := flag.Duration("ttl", 48*time.Hour, "срок хранения файлов")
	maxStorageFlag := flag.Int64("max-storage-mb", 0, "лимит хранилища в МБ (0 — без лимита; иначе из fileserver.json)")
	autostartFlag := flag.Bool("autostart", true, "автозапуск mumble-server и mediamtx")
	flag.Parse()
	maxStorageSet := false
	addrSet := false
	autostartSet := false
	flag.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "max-storage-mb":
			maxStorageSet = true
		case "addr":
			addrSet = true
		case "autostart":
			autostartSet = true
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

	cfgPath := filepath.Join(base, "fileserver.json")
	cfgExisted := fileExists(cfgPath)
	srvCfg := loadServerConfig(cfgPath)
	// Без явного флага -addr подставляем сохранённый file_port из fileserver.json.
	*addr = resolveListenAddr(*addr, addrSet, srvCfg.FilePort)
	token := strings.TrimSpace(*tokenFlag)
	source := "флага -token"
	if token == "" {
		if t := strings.TrimSpace(srvCfg.Token); t != "" {
			token = t
			source = cfgPath
		} else {
			token = randomToken()
			source = "generated"
		}
	}
	if source == "generated" {
		log.Printf("сгенерирован случайный токен: %s", token)
	} else {
		log.Printf("токен взят из %s: %s", source, token)
	}

	maxStorageMB := srvCfg.MaxStorageMB
	if maxStorageSet {
		maxStorageMB = *maxStorageFlag
	}
	if maxStorageMB < 0 {
		maxStorageMB = 0
	}
	if autostartSet {
		srvCfg.AutoStartServers = *autostartFlag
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
		token:             token,
		uploadsDir:        uploadsDir,
		baseDir:           base,
		ttl:               *ttl,
		configPath:        cfgPath,
		maxStorageMB:      maxStorageMB,
		publicIP:          srvCfg.PublicIP,
		mumblePort:        srvCfg.MumblePort,
		mtxPort:           srvCfg.MTXPort,
		filePort:          srvCfg.FilePort,
		mumblePass:        srvCfg.MumblePass,
		autoStartServers:  srvCfg.AutoStartServers,
		channelCleanupMin: srvCfg.ChannelCleanupMin,
		certPath:          certPath,
		keyPath:           keyPath,
		users:             srvCfg.Users,
		invites:           srvCfg.Invites,
		files:             make(map[string]*FileMeta),
		retired:           make(map[string]*FileMeta),
		seeds:             make(map[string]map[string]time.Time),
		seedOwners:        make(map[string]map[string]string),
		watchParties:      make(map[string]*wpState),
		restartCh:         make(chan struct{}, 1),
	}
	s.loadMeta()
	s.enforceStorageLimit()
	if removed := s.reconcileFileMessages(); removed > 0 {
		log.Printf("очищено устаревших карточек файлов: %d", removed)
	}
	// Осиротевшие данные каналов, не подтверждённые клиентами после запуска,
	// ставятся на очистку по тому же таймеру (клиент отменит её, когда пришлёт
	// актуальный список каналов).
	s.startChannelCleanupOnStartup()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	autoSetup := false
	if serverNeedsInitialSetup(cfgExisted, srvCfg) && stdinIsTerminal() {
		log.Printf("первый запуск: запуск мастера настройки")
		s.runSetup(os.Stdin, os.Stdout)
		autoSetup = true
	}
	if iniPath, created, err := s.ensureDefaultMurmurIni(srvCfg.MumblePass); err != nil {
		log.Printf("не удалось подготовить mumble-server.ini: %v", err)
	} else if created {
		log.Printf("создан конфиг Mumble по умолчанию: %s", iniPath)
	}

	if !autoSetup {
		if err := s.restartHTTPServer(*addr); err != nil {
			log.Fatalf("не удалось запустить HTTPS-сервер: %v", err)
		}
		if srvCfg.AutoStartServers {
			for _, err := range s.supervisor().StartAll() {
				log.Printf("supervisor: %v", err)
			}
		} else {
			log.Printf("автозапуск Mumble/MediaMTX отключён (auto_start_servers=false)")
		}
		if strings.TrimSpace(srvCfg.PublicIP) == "" && strings.TrimSpace(srvCfg.MumblePass) == "" {
			log.Printf("Совет: введите setup для пошаговой настройки сервера")
		}
	}

	go s.runConsole(ctx)
	go s.cleanupLoop(ctx)

	select {
	case <-ctx.Done():
		log.Printf("получен сигнал завершения")
	case <-s.restartCh:
		log.Printf("перезапуск Bunker Server...")
	}
	s.stopAllServices()
	log.Printf("Bunker Server остановлен")
}

// resolveListenAddr выбирает адрес HTTPS-сервера: явный флаг -addr имеет приоритет,
// иначе при корректном сохранённом file_port используется порт из fileserver.json.
func resolveListenAddr(addrFlag string, addrSet bool, filePort int) string {
	if !addrSet && validPort(filePort) {
		return fmt.Sprintf(":%d", filePort)
	}
	return addrFlag
}

// serverNeedsInitialSetup определяет, что сервер ещё не проходил мастер настройки.
func serverNeedsInitialSetup(cfgExisted bool, cfg serverConfig) bool {
	if !cfgExisted {
		return true
	}
	return strings.TrimSpace(cfg.PublicIP) == "" && len(cfg.Users) == 0 && len(cfg.Invites) == 0
}

func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// ---------- HTTP ----------

func (s *fileServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/register" {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleRegister(w, r)
		return
	}
	owner, ok := s.authenticate(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	s.recordPresence(owner, r)

	switch {
	case r.URL.Path == "/api/upload":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleUpload(w, r)
	case r.URL.Path == "/api/share":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleShare(w, r)
	case r.URL.Path == "/api/files":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleFiles(w, r)
	case r.URL.Path == "/api/messages":
		s.handleMessages(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/files/"):
		if r.Method != http.MethodDelete {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleDeleteFile(w, r)
	case r.URL.Path == "/api/channels":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleChannelRegister(w, r)
	case r.URL.Path == "/api/channels/active":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleActiveChannels(w, r)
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

// authenticate проверяет X-Auth-Token: мастер-токен или токен зарегистрированного друга.
// Возвращает ник владельца токена (пустой для мастер-токена).
func (s *fileServer) authenticate(r *http.Request) (string, bool) {
	got := r.Header.Get("X-Auth-Token")
	if got == "" {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1 {
		return "", true
	}
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	for nick, u := range s.users {
		if u == nil || u.Token == "" {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(u.Token)) == 1 {
			return nick, true
		}
	}
	return "", false
}

func (s *fileServer) authorized(r *http.Request) bool {
	_, ok := s.authenticate(r)
	return ok
}

// ---------- История чата и защита каналов ----------

// stateDir возвращает папку для хранения истории сообщений и паролей каналов.
func (s *fileServer) stateDir() string {
	if base := strings.TrimSpace(s.baseDir); base != "" {
		return filepath.Join(base, "state")
	}
	if up := strings.TrimSpace(s.uploadsDir); up != "" {
		return filepath.Join(up, "state")
	}
	return ""
}

func validPasswordHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	for _, r := range h {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f':
		default:
			return false
		}
	}
	return true
}

// ensureHistoryStateLocked инициализирует карты и загружает пароли каналов.
// Вызывается под historyMu.
func (s *fileServer) ensureHistoryStateLocked() {
	if s.messages == nil {
		s.messages = make(map[uint32][]ChannelMessage)
	}
	if s.messagesLoaded == nil {
		s.messagesLoaded = make(map[uint32]bool)
	}
	if s.channelPasswords == nil {
		s.channelPasswords = make(map[uint32]string)
	}
	if s.presence == nil {
		s.presence = make(map[string]presenceEntry)
	}
	if s.messageVersions == nil {
		s.messageVersions = make(map[uint32]string)
	}
	if s.messageVersionNonce == "" {
		s.messageVersionNonce = randomHex(8)
	}
	if s.historyLoaded {
		return
	}
	s.historyLoaded = true
	dir := s.stateDir()
	if dir == "" {
		return
	}
	data, err := os.ReadFile(filepath.Join(dir, "channels.json"))
	if err != nil {
		return
	}
	var stored map[uint32]string
	if err := json.Unmarshal(data, &stored); err != nil {
		return
	}
	for id, hash := range stored {
		hash = strings.ToLower(strings.TrimSpace(hash))
		if id > 0 && validPasswordHash(hash) {
			s.channelPasswords[id] = hash
		}
	}
}

// loadChannelMessagesLocked подгружает сообщения канала с диска (однократно).
// Вызывается под historyMu.
func (s *fileServer) loadChannelMessagesLocked(channelID uint32) {
	if s.messagesLoaded[channelID] {
		return
	}
	s.messagesLoaded[channelID] = true
	dir := s.stateDir()
	if dir == "" {
		return
	}
	path := filepath.Join(dir, "messages", strconv.FormatUint(uint64(channelID), 10)+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var list []ChannelMessage
	if err := json.Unmarshal(data, &list); err != nil {
		return
	}
	if len(list) > maxChannelMessages {
		list = append([]ChannelMessage(nil), list[len(list)-maxChannelMessages:]...)
	}
	s.messages[channelID] = list
}

func writeJSONAtomic(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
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

func (s *fileServer) persistChannelPasswordsLocked() {
	dir := s.stateDir()
	if dir == "" {
		return
	}
	if err := writeJSONAtomic(filepath.Join(dir, "channels.json"), s.channelPasswords); err != nil {
		log.Printf("не удалось сохранить пароли каналов: %v", err)
	}
}

func (s *fileServer) persistChannelMessagesLocked(channelID uint32) {
	dir := s.stateDir()
	if dir == "" {
		return
	}
	path := filepath.Join(dir, "messages", strconv.FormatUint(uint64(channelID), 10)+".json")
	if err := writeJSONAtomic(path, s.messages[channelID]); err != nil {
		log.Printf("не удалось сохранить историю канала %d: %v", channelID, err)
	}
}

// purgeMessagesLocked удаляет сообщения, удовлетворяющие shouldRemove, во всех
// известных историях каналов, инвалидирует ETag и сохраняет изменения на диск.
// Незагруженные каналы обрабатываются прямо на диске, не занимая память.
// Вызывается под historyMu. Возвращает число удалённых сообщений.
func (s *fileServer) purgeMessagesLocked(shouldRemove func(ChannelMessage) bool) int {
	if shouldRemove == nil {
		return 0
	}
	s.ensureHistoryStateLocked()
	channels := make(map[uint32]struct{}, len(s.messages))
	for ch := range s.messages {
		channels[ch] = struct{}{}
	}
	messagesDir := ""
	if dir := s.stateDir(); dir != "" {
		messagesDir = filepath.Join(dir, "messages")
		if entries, err := os.ReadDir(messagesDir); err == nil {
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
					continue
				}
				base := strings.TrimSuffix(entry.Name(), ".json")
				id, err := strconv.ParseUint(base, 10, 32)
				if err == nil {
					channels[uint32(id)] = struct{}{}
				}
			}
		}
	}
	filter := func(list []ChannelMessage) ([]ChannelMessage, int) {
		kept := list[:0]
		removed := 0
		for _, m := range list {
			if shouldRemove(m) {
				removed++
				continue
			}
			kept = append(kept, m)
		}
		for i := len(kept); i < len(list); i++ {
			list[i] = ChannelMessage{}
		}
		return kept, removed
	}
	removedTotal := 0
	for ch := range channels {
		_, inMem := s.messages[ch]
		if s.messagesLoaded[ch] || inMem {
			list := s.messages[ch]
			if len(list) == 0 {
				continue
			}
			kept, removed := filter(list)
			if removed == 0 {
				continue
			}
			s.messages[ch] = kept
			s.bumpMessageVersionLocked(ch)
			s.persistChannelMessagesLocked(ch)
			removedTotal += removed
			continue
		}
		if messagesDir == "" {
			continue
		}
		path := filepath.Join(messagesDir, strconv.FormatUint(uint64(ch), 10)+".json")
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var list []ChannelMessage
		if err := json.Unmarshal(data, &list); err != nil || len(list) == 0 {
			continue
		}
		kept, removed := filter(list)
		if removed == 0 {
			continue
		}
		if err := writeJSONAtomic(path, kept); err != nil {
			log.Printf("не удалось сохранить историю канала %d: %v", ch, err)
			continue
		}
		s.bumpMessageVersionLocked(ch)
		removedTotal += removed
	}
	return removedTotal
}

// purgeMessagesForFiles убирает карточки удалённых файлов из истории чатов.
func (s *fileServer) purgeMessagesForFiles(ids map[string]bool) int {
	if len(ids) == 0 {
		return 0
	}
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	return s.purgeMessagesLocked(func(m ChannelMessage) bool {
		return m.FileID != "" && ids[m.FileID]
	})
}

// purgeAllFileMessages очищает все карточки файлов (команда clear).
func (s *fileServer) purgeAllFileMessages() int {
	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	return s.purgeMessagesLocked(func(m ChannelMessage) bool {
		return m.Kind == "file" || m.FileID != ""
	})
}

// reconcileFileMessages удаляет из истории сообщения о файлах, которых нет на
// сервере. Нужно после запуска, чтобы старые «осиротевшие» карточки не
// возвращались в чат после очистки хранилища.
func (s *fileServer) reconcileFileMessages() int {
	s.mu.Lock()
	present := make(map[string]bool, len(s.files))
	for id := range s.files {
		if id != "" {
			present[id] = true
		}
	}
	s.mu.Unlock()

	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	return s.purgeMessagesLocked(func(m ChannelMessage) bool {
		if m.Kind != "file" && m.FileID == "" {
			return false
		}
		return m.FileID == "" || !present[m.FileID]
	})
}

// recordPresence сохраняет голосовой канал пользователя из заголовка
// X-Voice-Channel для подтверждения активного присутствия в канале.
func (s *fileServer) recordPresence(owner string, r *http.Request) {
	raw := strings.TrimSpace(r.Header.Get("X-Voice-Channel"))
	if raw == "" {
		return
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return
	}
	s.historyMu.Lock()
	s.ensureHistoryStateLocked()
	s.presence[owner] = presenceEntry{ChannelID: uint32(v), Seen: time.Now()}
	s.historyMu.Unlock()
}

// channelAccessAllowed проверяет доступ к истории/файлам канала:
// корневой и незащищённый канал доступны всем, защищённый — при верном
// X-Channel-Password (пароль или его SHA-256) либо активном присутствии
// пользователя в этом канале.
func (s *fileServer) channelAccessAllowed(r *http.Request, channelID uint32) bool {
	if channelID == 0 {
		return true
	}
	owner, _ := s.authenticate(r)
	got := strings.TrimSpace(r.Header.Get("X-Channel-Password"))
	gotHash := ""
	if got != "" {
		sum := sha256.Sum256([]byte(got))
		gotHash = hex.EncodeToString(sum[:])
	}

	s.historyMu.Lock()
	defer s.historyMu.Unlock()
	s.ensureHistoryStateLocked()
	stored := strings.ToLower(strings.TrimSpace(s.channelPasswords[channelID]))
	if stored == "" {
		return true
	}
	if got != "" {
		gotLower := strings.ToLower(got)
		if subtle.ConstantTimeCompare([]byte(gotLower), []byte(stored)) == 1 ||
			(gotHash != "" && subtle.ConstantTimeCompare([]byte(gotHash), []byte(stored)) == 1) {
			return true
		}
	}
	if p, ok := s.presence[owner]; ok && p.ChannelID == channelID && time.Since(p.Seen) <= presenceTTL {
		return true
	}
	return false
}

// handleChannelRegister сохраняет хэш пароля защищённого канала.
func (s *fileServer) handleChannelRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ChannelID    uint32 `json:"channel_id"`
		PasswordHash string `json:"password_hash"`
		Password     string `json:"password"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.ChannelID == 0 {
		http.Error(w, "bad channel", http.StatusBadRequest)
		return
	}
	hash := strings.ToLower(strings.TrimSpace(req.PasswordHash))
	if hash == "" && req.Password != "" {
		sum := sha256.Sum256([]byte(req.Password))
		hash = hex.EncodeToString(sum[:])
	}
	if !validPasswordHash(hash) {
		http.Error(w, "bad password_hash", http.StatusBadRequest)
		return
	}
	s.historyMu.Lock()
	s.ensureHistoryStateLocked()
	s.channelPasswords[req.ChannelID] = hash
	s.persistChannelPasswordsLocked()
	s.historyMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if rs := []rune(s); len(rs) > limit {
		return string(rs[:limit])
	}
	return s
}

// ensureMessageVersionLocked возвращает версию истории канала для ETag.
// Вызывается под historyMu.
func (s *fileServer) ensureMessageVersionLocked(channelID uint32) string {
	if s.messageVersionNonce == "" {
		s.messageVersionNonce = randomHex(8)
	}
	if s.messageVersions == nil {
		s.messageVersions = make(map[uint32]string)
	}
	if v := s.messageVersions[channelID]; v != "" {
		return v
	}
	return s.bumpMessageVersionLocked(channelID)
}

// bumpMessageVersionLocked меняет версию истории канала после изменения.
// Вызывается под historyMu.
func (s *fileServer) bumpMessageVersionLocked(channelID uint32) string {
	if s.messageVersionNonce == "" {
		s.messageVersionNonce = randomHex(8)
	}
	if s.messageVersions == nil {
		s.messageVersions = make(map[uint32]string)
	}
	s.messageVersionSeq++
	v := fmt.Sprintf("%s-%d", s.messageVersionNonce, s.messageVersionSeq)
	s.messageVersions[channelID] = v
	return v
}

func etagMatches(header, etag string) bool {
	if strings.TrimSpace(header) == "" || etag == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == etag || part == "W/"+etag || part == "*" {
			return true
		}
	}
	return false
}

// messageOwnedBy проверяет, что владелец персонального токена — автор записи.
// Мастер-токен (owner == "") может управлять любой записью.
func messageOwnedBy(owner, sender string) bool {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return true
	}
	return strings.EqualFold(owner, strings.TrimSpace(sender))
}

// handleMessages обслуживает GET/POST/PATCH/DELETE /api/messages?channel=<id>.
func (s *fileServer) handleMessages(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		channelID := uint32(0)
		if raw := strings.TrimSpace(r.URL.Query().Get("channel")); raw != "" {
			parsed, err := strconv.ParseUint(raw, 10, 32)
			if err != nil {
				http.Error(w, "bad channel", http.StatusBadRequest)
				return
			}
			channelID = uint32(parsed)
		}
		if !s.channelAccessAllowed(r, channelID) {
			http.Error(w, "channel password required", http.StatusForbidden)
			return
		}
		s.historyMu.Lock()
		s.ensureHistoryStateLocked()
		s.loadChannelMessagesLocked(channelID)
		version := s.ensureMessageVersionLocked(channelID)
		etag := `"` + version + `"`
		w.Header().Set("ETag", etag)
		if etagMatches(r.Header.Get("If-None-Match"), etag) {
			s.historyMu.Unlock()
			w.WriteHeader(http.StatusNotModified)
			return
		}
		list := s.messages[channelID]
		out := make([]ChannelMessage, len(list))
		copy(out, list)
		s.historyMu.Unlock()
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].Time.Equal(out[j].Time) {
				return out[i].ID < out[j].ID
			}
			return out[i].Time.Before(out[j].Time)
		})
		writeJSON(w, http.StatusOK, out)

	case http.MethodPost:
		var msg ChannelMessage
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&msg); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		channelID := uint32(0)
		if raw := strings.TrimSpace(r.URL.Query().Get("channel")); raw != "" {
			parsed, err := strconv.ParseUint(raw, 10, 32)
			if err != nil {
				http.Error(w, "bad channel", http.StatusBadRequest)
				return
			}
			channelID = uint32(parsed)
		} else {
			channelID = msg.ChannelID
		}
		if !s.channelAccessAllowed(r, channelID) {
			http.Error(w, "channel password required", http.StatusForbidden)
			return
		}
		msg.ChannelID = channelID
		msg.Sender = truncateRunes(strings.TrimSpace(msg.Sender), 64)
		if msg.Sender == "" {
			msg.Sender = "Пользователь"
		}
		msg.Kind = strings.ToLower(strings.TrimSpace(msg.Kind))
		switch msg.Kind {
		case "text", "file", "video", "image", "audio":
		default:
			msg.Kind = "text"
		}
		msg.Text = truncateRunes(msg.Text, 4000)
		if msg.Kind == "text" && strings.TrimSpace(msg.Text) == "" {
			http.Error(w, "empty message", http.StatusBadRequest)
			return
		}
		if msg.Kind != "text" && msg.FileID == "" {
			http.Error(w, "file id required", http.StatusBadRequest)
			return
		}
		if msg.FileID != "" && !validID(msg.FileID) {
			http.Error(w, "bad file id", http.StatusBadRequest)
			return
		}
		msg.FileKind = strings.ToLower(strings.TrimSpace(msg.FileKind))
		if msg.FileKind == "" && (msg.Kind == "video" || msg.Kind == "image" || msg.Kind == "audio") {
			msg.FileKind = msg.Kind
		}
		if msg.FileName != "" {
			msg.FileName = truncateRunes(sanitizeName(msg.FileName), 200)
		}
		if msg.ID == "" || !validID(msg.ID) {
			msg.ID = randomID()
		}
		if msg.Time.IsZero() {
			msg.Time = time.Now().UTC()
		} else {
			msg.Time = msg.Time.UTC()
		}

		s.historyMu.Lock()
		s.ensureHistoryStateLocked()
		s.loadChannelMessagesLocked(channelID)
		list := s.messages[channelID]
		saved := msg
		duplicate := false
		for i := len(list) - 1; i >= 0 && i >= len(list)-40; i-- {
			old := list[i]
			if old.ID == msg.ID {
				saved = old
				duplicate = true
				break
			}
			if msg.Kind != "text" && msg.FileID != "" && old.FileID == msg.FileID && old.ChannelID == channelID {
				saved = old
				duplicate = true
				break
			}
			if msg.Kind == "text" && old.Kind == "text" && old.Sender == msg.Sender &&
				old.Text == msg.Text && absDuration(old.Time.Sub(msg.Time)) <= messageDedupeWindow {
				saved = old
				duplicate = true
				break
			}
		}
		if !duplicate {
			list = append(list, msg)
			if len(list) > maxChannelMessages {
				trimmed := make([]ChannelMessage, maxChannelMessages)
				copy(trimmed, list[len(list)-maxChannelMessages:])
				list = trimmed
			}
			s.messages[channelID] = list
			s.bumpMessageVersionLocked(channelID)
			s.persistChannelMessagesLocked(channelID)
		}
		s.historyMu.Unlock()
		writeJSON(w, http.StatusOK, saved)

	case http.MethodPatch, http.MethodPut:
		var req ChannelMessage
		if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		channelID := uint32(0)
		if raw := strings.TrimSpace(r.URL.Query().Get("channel")); raw != "" {
			parsed, err := strconv.ParseUint(raw, 10, 32)
			if err != nil {
				http.Error(w, "bad channel", http.StatusBadRequest)
				return
			}
			channelID = uint32(parsed)
		} else {
			channelID = req.ChannelID
		}
		if !s.channelAccessAllowed(r, channelID) {
			http.Error(w, "channel password required", http.StatusForbidden)
			return
		}
		if !validID(req.ID) {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		newText := truncateRunes(strings.TrimSpace(req.Text), 4000)
		if newText == "" {
			http.Error(w, "empty message", http.StatusBadRequest)
			return
		}
		owner, _ := s.authenticate(r)

		s.historyMu.Lock()
		s.ensureHistoryStateLocked()
		s.loadChannelMessagesLocked(channelID)
		list := s.messages[channelID]
		idx := -1
		for i := range list {
			if list[i].ID == req.ID {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.historyMu.Unlock()
			http.Error(w, "message not found", http.StatusNotFound)
			return
		}
		if list[idx].Kind != "text" {
			s.historyMu.Unlock()
			http.Error(w, "only text messages can be edited", http.StatusBadRequest)
			return
		}
		if !messageOwnedBy(owner, list[idx].Sender) {
			s.historyMu.Unlock()
			http.Error(w, "forbidden: not the author", http.StatusForbidden)
			return
		}
		list[idx].Text = newText
		s.messages[channelID] = list
		s.bumpMessageVersionLocked(channelID)
		s.persistChannelMessagesLocked(channelID)
		updated := list[idx]
		s.historyMu.Unlock()
		writeJSON(w, http.StatusOK, updated)

	case http.MethodDelete:
		channelID := uint32(0)
		if raw := strings.TrimSpace(r.URL.Query().Get("channel")); raw != "" {
			parsed, err := strconv.ParseUint(raw, 10, 32)
			if err != nil {
				http.Error(w, "bad channel", http.StatusBadRequest)
				return
			}
			channelID = uint32(parsed)
		}
		if !s.channelAccessAllowed(r, channelID) {
			http.Error(w, "channel password required", http.StatusForbidden)
			return
		}
		msgID := strings.TrimSpace(r.URL.Query().Get("id"))
		if !validID(msgID) {
			http.Error(w, "bad id", http.StatusBadRequest)
			return
		}
		owner, _ := s.authenticate(r)

		var fileIDToDelete string
		s.historyMu.Lock()
		s.ensureHistoryStateLocked()
		s.loadChannelMessagesLocked(channelID)
		list := s.messages[channelID]
		idx := -1
		for i := range list {
			if list[i].ID == msgID {
				idx = i
				break
			}
		}
		if idx < 0 {
			s.historyMu.Unlock()
			http.Error(w, "message not found", http.StatusNotFound)
			return
		}
		msg := list[idx]
		if !messageOwnedBy(owner, msg.Sender) {
			s.historyMu.Unlock()
			http.Error(w, "forbidden: not the author", http.StatusForbidden)
			return
		}
		fileIDToDelete = msg.FileID
		// Удаляем сообщение и, для вложений, все дубли карточки этого файла.
		kept := list[:0]
		for _, m := range list {
			if m.ID == msgID || (fileIDToDelete != "" && m.FileID == fileIDToDelete) {
				continue
			}
			kept = append(kept, m)
		}
		for i := len(kept); i < len(list); i++ {
			list[i] = ChannelMessage{}
		}
		s.messages[channelID] = kept
		s.bumpMessageVersionLocked(channelID)
		s.persistChannelMessagesLocked(channelID)
		s.historyMu.Unlock()

		if fileIDToDelete != "" {
			s.deleteFileByID(fileIDToDelete)
		}
		log.Printf("удалено сообщение %s (канал %d)", msgID, channelID)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleDeleteFile удаляет файл (видео/изображение/документ) и связанные с ним
// сообщения истории. DELETE /api/files/<id>?channel=<id>.
func (s *fileServer) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	fileID := strings.TrimPrefix(r.URL.Path, "/api/files/")
	if !validID(fileID) {
		http.Error(w, "bad id", http.StatusBadRequest)
		return
	}
	channelID := uint32(0)
	channelSpecified := false
	if raw := strings.TrimSpace(r.URL.Query().Get("channel")); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			http.Error(w, "bad channel", http.StatusBadRequest)
			return
		}
		channelID = uint32(parsed)
		channelSpecified = true
	}

	s.mu.Lock()
	meta := s.files[fileID]
	var metaCopy *FileMeta
	if meta != nil {
		cp := *meta
		metaCopy = &cp
	}
	s.mu.Unlock()
	if !channelSpecified && metaCopy != nil {
		channelID = metaCopy.ChannelID
	}
	if !channelSpecified && metaCopy == nil {
		// Без канала нельзя проверить доступ к защищённой комнате.
		http.Error(w, "channel required", http.StatusBadRequest)
		return
	}
	if !s.channelAccessAllowed(r, channelID) {
		http.Error(w, "channel password required", http.StatusForbidden)
		return
	}
	owner, _ := s.authenticate(r)

	s.historyMu.Lock()
	s.ensureHistoryStateLocked()
	s.loadChannelMessagesLocked(channelID)
	list := s.messages[channelID]
	author := ""
	if metaCopy != nil {
		author = metaCopy.Sender
	} else {
		for i := range list {
			if list[i].FileID == fileID {
				author = list[i].Sender
				break
			}
		}
	}
	foundMessages := false
	kept := list[:0]
	for _, m := range list {
		if m.FileID == fileID {
			foundMessages = true
			continue
		}
		kept = append(kept, m)
	}
	if metaCopy == nil && !foundMessages {
		s.historyMu.Unlock()
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	if !messageOwnedBy(owner, author) {
		s.historyMu.Unlock()
		http.Error(w, "forbidden: not the author", http.StatusForbidden)
		return
	}
	if foundMessages {
		for i := len(kept); i < len(list); i++ {
			list[i] = ChannelMessage{}
		}
		s.messages[channelID] = kept
		s.bumpMessageVersionLocked(channelID)
		s.persistChannelMessagesLocked(channelID)
	}
	s.historyMu.Unlock()

	deleted := false
	if metaCopy != nil {
		deleted = s.deleteFileByID(fileID)
	}
	if !deleted && !foundMessages {
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}
	log.Printf("удалён файл %s (канал %d)", fileID, channelID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// p2pToken возвращает производный от мастер-токена и ID файла токен,
// позволяющий разным друзьям обмениваться чанками по P2P.
func (s *fileServer) p2pToken(fileID string) string {
	mac := hmac.New(sha256.New, []byte(s.token))
	_, _ = mac.Write([]byte(fileID))
	return hex.EncodeToString(mac.Sum(nil))
}

// handleRegister регистрирует друга по инвайту (или мастер-токену) и
// выдаёт персональный токен FileServer и пароль MediaMTX.
func (s *fileServer) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 16*1024)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	req.Nick = strings.TrimSpace(req.Nick)
	if req.Nick == "" {
		http.Error(w, "nick required", http.StatusBadRequest)
		return
	}
	if rs := []rune(req.Nick); len(rs) > 64 {
		req.Nick = string(rs[:64])
	}
	req.CertFP = strings.ToLower(strings.TrimSpace(req.CertFP))
	req.InviteCode = strings.TrimSpace(req.InviteCode)

	s.cfgMu.Lock()
	if s.users == nil {
		s.users = make(map[string]*serverUser)
	}
	if s.invites == nil {
		s.invites = make(map[string]*serverInvite)
	}
	if existing := s.users[req.Nick]; existing != nil {
		if !strings.EqualFold(strings.TrimSpace(existing.CertFP), req.CertFP) || existing.CertFP == "" && req.CertFP != "" {
			s.cfgMu.Unlock()
			http.Error(w, "forbidden: cert_fp mismatch", http.StatusForbidden)
			return
		}
		resp := s.registerResponseLocked(req.Nick, existing)
		s.cfgMu.Unlock()
		writeJSON(w, http.StatusOK, resp)
		return
	}

	if req.InviteCode == "" {
		s.cfgMu.Unlock()
		http.Error(w, "forbidden: invite required", http.StatusForbidden)
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.InviteCode), []byte(s.token)) != 1 {
		inv := s.invites[req.InviteCode]
		if inv == nil || inv.UsesLeft <= 0 {
			s.cfgMu.Unlock()
			http.Error(w, "forbidden: invalid invite", http.StatusForbidden)
			return
		}
		inv.UsesLeft--
		if inv.UsesLeft <= 0 {
			delete(s.invites, req.InviteCode)
		}
	}

	u := &serverUser{
		Token:     "usr_" + randomHex(24),
		MTXPass:   randomHex(16),
		CertFP:    req.CertFP,
		CreatedAt: time.Now().UTC(),
	}
	s.users[req.Nick] = u
	resp := s.registerResponseLocked(req.Nick, u)
	snap := s.configSnapshotLocked()
	usersSnap := cloneUsers(s.users)
	s.cfgMu.Unlock()

	if err := s.persistConfigSnapshot(snap); err != nil {
		log.Printf("register: не удалось сохранить fileserver.json: %v", err)
	}
	if err := s.syncMediaMTXUsers(usersSnap); err != nil {
		log.Printf("register: не удалось обновить mediamtx.yml: %v", err)
	}
	if err := s.reloadService("mediamtx"); err != nil {
		log.Printf("register: не удалось перезапустить MediaMTX: %v", err)
	}
	log.Printf("register: зарегистрирован %s", req.Nick)
	writeJSON(w, http.StatusOK, resp)
}

func (s *fileServer) registerResponseLocked(nick string, u *serverUser) registerResponse {
	return registerResponse{
		Nick:       nick,
		Token:      u.Token,
		MTXAuth:    nick + ":" + u.MTXPass,
		PublicIP:   s.publicIP,
		MumblePort: s.mumblePortOrDefault(),
		MTXPort:    s.mtxPortOrDefault(),
		FilePort:   s.filePortOrDefault(),
		MumblePass: s.mumblePass,
	}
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
	if !s.channelAccessAllowed(r, channelID) {
		http.Error(w, "channel password required", http.StatusForbidden)
		return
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
	copyBuf := uploadCopyBufPool.Get().(*[]byte)
	size, copyErr := io.CopyBuffer(io.MultiWriter(f, hasher), body, *copyBuf)
	uploadCopyBufPool.Put(copyBuf)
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

const (
	maxShareMetaBytes = 32 << 20
	maxShareChunks    = 262144
	maxShareChunkSize = 64 << 20
)

// shareRequest — тело POST /api/share: метаданные локального файла без байт.
type shareRequest struct {
	Name        string   `json:"Name"`
	Size        int64    `json:"Size"`
	ChunkSize   int      `json:"ChunkSize"`
	ChunkHashes []string `json:"ChunkHashes"`
	ChannelID   uint32   `json:"ChannelID"`
	Sender      string   `json:"Sender"`
}

// handleShare регистрирует файл, который клиент раздаёт напрямую по P2P:
// сервер сохраняет только метаданные и хеши чанков, не принимая байты файла.
func (s *fileServer) handleShare(w http.ResponseWriter, r *http.Request) {
	var req shareRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxShareMetaBytes)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if !s.channelAccessAllowed(r, req.ChannelID) {
		http.Error(w, "channel password required", http.StatusForbidden)
		return
	}

	name := sanitizeName(strings.TrimSpace(req.Name))
	if name == "" {
		name = "file"
	}
	if req.Size < 0 {
		http.Error(w, "bad size", http.StatusBadRequest)
		return
	}
	if req.ChunkSize <= 0 || req.ChunkSize > maxShareChunkSize {
		http.Error(w, "bad chunk size", http.StatusBadRequest)
		return
	}
	expectedChunks := 0
	if req.Size > 0 {
		expected := (req.Size + int64(req.ChunkSize) - 1) / int64(req.ChunkSize)
		if expected > maxShareChunks {
			http.Error(w, "too many chunks", http.StatusBadRequest)
			return
		}
		expectedChunks = int(expected)
	}
	if len(req.ChunkHashes) != expectedChunks {
		http.Error(w, "chunk hashes mismatch", http.StatusBadRequest)
		return
	}
	hashes := make([]string, len(req.ChunkHashes))
	for i, h := range req.ChunkHashes {
		h = strings.ToLower(strings.TrimSpace(h))
		if len(h) != 64 {
			http.Error(w, "bad chunk hash", http.StatusBadRequest)
			return
		}
		if _, err := hex.DecodeString(h); err != nil {
			http.Error(w, "bad chunk hash", http.StatusBadRequest)
			return
		}
		hashes[i] = h
	}

	sender := strings.TrimSpace(req.Sender)
	if rs := []rune(sender); len(rs) > 64 {
		sender = string(rs[:64])
	}
	id := randomID()
	meta := &FileMeta{
		ID:          id,
		Name:        name,
		Size:        req.Size,
		ChunkSize:   req.ChunkSize,
		ChunkHashes: hashes,
		CreatedAt:   time.Now().UTC(),
		DiskName:    "",
		ChannelID:   req.ChannelID,
		Sender:      sender,
		P2POnly:     true,
	}
	if err := s.saveMeta(meta); err != nil {
		http.Error(w, "cannot save metadata", http.StatusInternalServerError)
		return
	}
	log.Printf("share: %s (%s, %d байт, чанков: %d, P2P) от %s", id, name, meta.Size, len(hashes), remoteIP(r))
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
	if !s.channelAccessAllowed(r, channelID) {
		http.Error(w, "channel password required", http.StatusForbidden)
		return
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
			P2POnly:   meta.P2POnly,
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
		if req.Buffer < 0 {
			req.Buffer = 0
		}
		if req.Buffer > 100 {
			req.Buffer = 100
		}
		req.State = normalizeWatchPartyState(req.State)
		req.Source = strings.TrimSpace(req.Source)
		if rs := []rune(req.Source); len(rs) > 64 {
			req.Source = string(rs[:64])
		}
		req.SourceID = strings.TrimSpace(req.SourceID)
		if req.SourceInfo != nil {
			clean, ok := sanitizeWatchPartySource(*req.SourceInfo)
			if !ok {
				http.Error(w, "bad source", http.StatusBadRequest)
				return
			}
			clean.AddedBy = req.Nick
			req.SourceInfo = &clean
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
	applyMemberState := func(m *wpMember) {
		if req.Source != "" {
			m.Source = req.Source
		} else if req.State == "idle" {
			m.Source = ""
		}
		if req.State != "" {
			m.State = req.State
		}
		if req.Action == "state" || req.Buffer > 0 || req.State == "idle" {
			buf := req.Buffer
			if buf < 0 {
				buf = 0
			}
			if buf > 100 {
				buf = 100
			}
			m.Buffer = buf
		}
		m.Ready = m.Progress >= 100 || m.State == "ready" || m.State == "playing" ||
			m.State == "buffering" || m.State == "local"
	}
	ensureMember := func(progress int) *wpMember {
		m := st.Members[req.Nick]
		if m == nil {
			m = &wpMember{Nick: req.Nick, State: "idle"}
			st.Members[req.Nick] = m
		}
		m.Nick = req.Nick
		m.Progress = progress
		m.Ready = progress >= 100
		applyMemberState(m)
		return m
	}
	canControl := func() bool {
		if st == nil || st.Host == "" || st.Host == req.Nick || st.FreeControl {
			return true
		}
		return false
	}
	ensureHostIfEmpty := func() {
		if st.Host == "" {
			st.Host = req.Nick
		}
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
		st.Speed = wpSpeedDefault
		st.UpdatedAt = now
		st.LastSeen = now
		st.Members = make(map[string]*wpMember)
		st.Sources = nil
		st.NextSourceID = 0
		st.FreeControl = false
		ensureMember(req.Progress)
		st.Seq++
	case "join":
		s.detachNickFromOtherWatchPartiesLocked(fileID, req.Nick, now)
		st = ensureState()
		if !st.Active || len(st.Members) == 0 {
			st.Active = true
			st.Playing = false
			st.Position = 0
			st.Speed = wpSpeedDefault
			st.UpdatedAt = now
			if len(st.Members) == 0 {
				st.Sources = nil
				st.NextSourceID = 0
				st.FreeControl = false
			}
		}
		if st.Speed <= 0 {
			st.Speed = wpSpeedDefault
		}
		ensureHostIfEmpty()
		ensureMember(req.Progress)
		st.LastSeen = now
		st.Seq++
	case "progress", "state":
		if st == nil || !st.Active {
			// Не создаём пустую комнату из запоздалого обновления состояния.
			return st, http.StatusOK, ""
		}
		if st.Members[req.Nick] == nil {
			return st, http.StatusForbidden, "not a member"
		}
		ensureMember(req.Progress)
		st.LastSeen = now
		st.Seq++
	case "source_add":
		if st == nil || !st.Active || len(st.Members) == 0 {
			return st, http.StatusConflict, "room not active"
		}
		if st.Members[req.Nick] == nil {
			return st, http.StatusForbidden, "not a member"
		}
		if req.SourceInfo == nil {
			return st, http.StatusBadRequest, "source required"
		}
		applyMemberState(st.Members[req.Nick])
		dup := false
		for _, existing := range st.Sources {
			if existing.URL == req.SourceInfo.URL {
				dup = true
				break
			}
		}
		if !dup {
			if len(st.Sources) >= 32 {
				return st, http.StatusConflict, "too many sources"
			}
			st.NextSourceID++
			src := *req.SourceInfo
			// ID всегда генерирует сервер, чтобы клиент не мог подменить
			// идентификатор существующего источника или зарезервировать "local".
			src.ID = fmt.Sprintf("src%d", st.NextSourceID)
			src.AddedBy = req.Nick
			st.Sources = append(st.Sources, src)
		}
		st.LastSeen = now
		st.Seq++
	case "source_remove":
		if st == nil || !st.Active || st.Members[req.Nick] == nil {
			return st, http.StatusForbidden, "not a member"
		}
		if !canControl() {
			for _, src := range st.Sources {
				if src.ID == req.SourceID && src.AddedBy == req.Nick {
					canControl = func() bool { return true }
					break
				}
			}
		}
		if !canControl() {
			return st, http.StatusForbidden, "control denied"
		}
		kept := st.Sources[:0]
		for _, src := range st.Sources {
			if src.ID != req.SourceID {
				kept = append(kept, src)
			}
		}
		st.Sources = kept
		// Участники, выбравшие удалённый источник, возвращаются в ожидание.
		for _, m := range st.Members {
			if m != nil && m.Source == req.SourceID {
				m.Source = ""
				m.State = "idle"
				m.Ready = m.Progress >= 100
				m.Buffer = 0
			}
		}
		st.LastSeen = now
		st.Seq++
	case "control":
		if st == nil || !st.Active || st.Members[req.Nick] == nil {
			return st, http.StatusForbidden, "not a member"
		}
		if st.Host != "" && st.Host != req.Nick {
			return st, http.StatusForbidden, "only host can change control"
		}
		ensureHostIfEmpty()
		if req.FreeControl != nil {
			st.FreeControl = *req.FreeControl
		} else {
			st.FreeControl = !st.FreeControl
		}
		st.LastSeen = now
		st.Seq++
	case "leave":
		if st == nil {
			return &wpState{Members: make(map[string]*wpMember)}, http.StatusOK, ""
		}
		s.removeWatchPartyMemberLocked(fileID, st, req.Nick, now)
	case "play":
		if st == nil || !st.Active || st.Members[req.Nick] == nil {
			return st, http.StatusForbidden, "not a member"
		}
		if !canControl() {
			return st, http.StatusForbidden, "control denied"
		}
		ensureMember(req.Progress)
		st.Playing = true
		st.Position = req.Position
		st.UpdatedAt = now
		st.LastSeen = now
		st.Seq++
	case "pause":
		if st == nil || !st.Active || st.Members[req.Nick] == nil {
			return st, http.StatusForbidden, "not a member"
		}
		if !canControl() {
			return st, http.StatusForbidden, "control denied"
		}
		ensureMember(req.Progress)
		st.Playing = false
		st.Position = req.Position
		st.UpdatedAt = now
		st.LastSeen = now
		st.Seq++
	case "seek":
		if st == nil || !st.Active || st.Members[req.Nick] == nil {
			return st, http.StatusForbidden, "not a member"
		}
		ensureMember(req.Progress)
		st.Position = req.Position
		st.UpdatedAt = now
		st.LastSeen = now
		st.Seq++
	case "speed":
		if st == nil || !st.Active || st.Members[req.Nick] == nil {
			return st, http.StatusForbidden, "not a member"
		}
		if !canControl() {
			return st, http.StatusForbidden, "control denied"
		}
		ensureMember(req.Progress)
		st.Position = req.Position
		st.Speed = normalizeWatchPartySpeed(req.Speed)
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
		st.Speed = wpSpeedDefault
		st.UpdatedAt = now
		st.Sources = nil
		st.NextSourceID = 0
		st.FreeControl = false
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
		Speed:   wpSpeedDefault,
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
	snap.FreeControl = st.FreeControl
	if len(st.Sources) > 0 {
		snap.Sources = append([]wpSource(nil), st.Sources...)
	}
	speed := normalizeWatchPartySpeed(st.Speed)
	snap.Speed = speed
	pos := st.Position
	if st.Playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds() * speed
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
	s.mu.Lock()
	meta := s.files[id]
	if meta == nil {
		meta = s.retired[id]
	}
	var metaCopy FileMeta
	haveMeta := meta != nil
	if haveMeta {
		metaCopy = *meta
	}
	s.mu.Unlock()
	if !haveMeta {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, metaResponse{
		FileMeta: metaCopy,
		Seeds:    s.activeSeeds(id),
		P2PToken: s.p2pToken(id),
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
	if meta.P2POnly {
		http.Error(w, "file is shared via P2P only", http.StatusNotFound)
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

	var buf []byte
	var pooledBuf *[]byte
	if length <= chunkSize {
		pooledBuf = chunkReadBufPool.Get().(*[]byte)
		buf = (*pooledBuf)[:length]
	} else {
		buf = make([]byte, length)
	}
	n, readErr := f.ReadAt(buf, offset)
	if readErr != nil && readErr != io.EOF {
		if pooledBuf != nil {
			chunkReadBufPool.Put(pooledBuf)
		}
		http.Error(w, "read failed", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(n))
	w.Header().Set("X-Chunk-Index", strconv.Itoa(index))
	w.Header().Set("X-Chunk-SHA256", meta.ChunkHashes[index])
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf[:n])
	if pooledBuf != nil {
		chunkReadBufPool.Put(pooledBuf)
	}
}

// handleAnnounce запоминает, что клиент раздаёт файл на указанном порту.
// Дополнительно принимает приватные LAN-адреса клиента (lan_ips), чтобы
// участники одной локальной сети могли качать напрямую, минуя сервер.
func (s *fileServer) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     string   `json:"id"`
		Port   int      `json:"port"`
		LANIPs []string `json:"lan_ips,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if !validID(req.ID) || req.Port <= 0 || req.Port > 65535 {
		http.Error(w, "bad announce", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	known := s.files[req.ID] != nil || s.retired[req.ID] != nil
	s.mu.Unlock()
	if !known {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	portStr := strconv.Itoa(req.Port)
	addr := net.JoinHostPort(remoteIP(r), portStr)
	addrs := []string{addr}
	seen := map[string]bool{addr: true}
	for _, raw := range req.LANIPs {
		if len(addrs) > 16 {
			break
		}
		ip := net.ParseIP(strings.TrimSpace(raw))
		if ip == nil || !isLANSeedIP(ip) {
			continue
		}
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		lanAddr := net.JoinHostPort(ip.String(), portStr)
		if seen[lanAddr] {
			continue
		}
		seen[lanAddr] = true
		addrs = append(addrs, lanAddr)
	}

	owner, _ := s.authenticate(r)
	now := time.Now()
	s.mu.Lock()
	if s.seeds[req.ID] == nil {
		s.seeds[req.ID] = make(map[string]time.Time)
	}
	for _, a := range addrs {
		s.seeds[req.ID][a] = now
	}
	if owner != "" {
		if s.seedOwners == nil {
			s.seedOwners = make(map[string]map[string]string)
		}
		if s.seedOwners[req.ID] == nil {
			s.seedOwners[req.ID] = make(map[string]string)
		}
		for _, a := range addrs {
			s.seedOwners[req.ID][a] = owner
		}
	}
	s.mu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"addr":  addr,
		"seeds": len(s.activeSeeds(req.ID)),
	})
}

func isLANSeedIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return false
	}
	return ip.IsPrivate()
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
		if !validID(meta.ID) || meta.ChunkSize <= 0 || (meta.DiskName == "" && !meta.P2POnly) {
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
	now := time.Now()
	for id, meta := range s.files {
		if !meta.CreatedAt.Before(cutoff) {
			continue
		}
		if meta.P2POnly {
			// Файл без серверных байт живёт, пока его кто-то раздаёт по P2P.
			live := false
			for addr, seen := range s.seeds[id] {
				if now.Sub(seen) <= seedTTL {
					live = true
					continue
				}
				delete(s.seeds[id], addr)
			}
			if live {
				continue
			}
		}
		expired = append(expired, meta)
		delete(s.files, id)
		delete(s.seeds, id)
		delete(s.seedOwners, id)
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
	if len(expired) > 0 {
		ids := make(map[string]bool, len(expired))
		for _, meta := range expired {
			ids[meta.ID] = true
		}
		s.purgeMessagesForFiles(ids)
	}

	// Освобождаем метаданные удалённых с диска файлов, когда истёк TTL
	// и никто из P2P-сидов больше не раздаёт файл.
	s.mu.Lock()
	for id, meta := range s.retired {
		if meta == nil || !meta.CreatedAt.Before(cutoff) {
			continue
		}
		live := false
		for addr, seen := range s.seeds[id] {
			if qNow.Sub(seen) <= seedTTL {
				live = true
				break
			}
			delete(s.seeds[id], addr)
		}
		if !live {
			delete(s.retired, id)
			delete(s.seeds, id)
			delete(s.seedOwners, id)
		}
	}
	s.mu.Unlock()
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
		if meta == nil || meta.P2POnly {
			// P2P-файлы не занимают серверное хранилище и не вытесняются лимитом.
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
		delete(s.seedOwners, entry.id)
		total -= entry.size
		removed = append(removed, entry)
	}
	s.mu.Unlock()

	for _, entry := range removed {
		s.removeFileArtifacts(entry.id, entry.diskName)
		log.Printf("storage limit: удалён %s (%s, %.2f МБ)", entry.id, entry.name, float64(entry.size)/(1024*1024))
	}
	if len(removed) > 0 {
		ids := make(map[string]bool, len(removed))
		for _, entry := range removed {
			ids[entry.id] = true
		}
		s.purgeMessagesForFiles(ids)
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
		delete(s.retired, id)
		delete(s.seeds, id)
		delete(s.seedOwners, id)
	}
	s.mu.Unlock()
	if meta == nil {
		return false
	}
	s.removeFileArtifacts(id, meta.DiskName)
	s.wpMu.Lock()
	delete(s.watchParties, id)
	s.wpMu.Unlock()
	s.purgeMessagesForFiles(map[string]bool{id: true})
	log.Printf("удалён файл %s (%s)", meta.ID, meta.Name)
	return true
}

// clearStorage удаляет все файлы из uploads/ и очищает состояние в памяти.
func (s *fileServer) clearStorage() int {
	s.mu.Lock()
	count := len(s.files)
	s.files = make(map[string]*FileMeta)
	s.retired = make(map[string]*FileMeta)
	s.seeds = make(map[string]map[string]time.Time)
	s.seedOwners = make(map[string]map[string]string)
	s.mu.Unlock()

	s.wpMu.Lock()
	s.watchParties = make(map[string]*wpState)
	s.wpMu.Unlock()

	removedMessages := s.purgeAllFileMessages()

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
	log.Printf("clear: удалено файлов: %d, карточек файлов в чате: %d", count, removedMessages)
	return count
}

// ---------- Консольное управление ----------

func (s *fileServer) runConsole(ctx context.Context) {
	s.runConsoleIO(ctx, os.Stdin, os.Stdout)
}

// runConsoleIO — консольный цикл с подменяемыми потоками ввода/вывода.
func (s *fileServer) runConsoleIO(ctx context.Context, in io.Reader, out io.Writer) {
	lines := make(chan string)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(in)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := scanner.Text()
			select {
			case lines <- line:
			case <-ctx.Done():
				return
			}
		}
	}()

	reader := &consoleLineReader{ctx: ctx, lines: lines}
	for {
		select {
		case <-ctx.Done():
			return
		case raw, ok := <-lines:
			if !ok {
				return
			}
			line := strings.TrimSpace(raw)
			if line == "" {
				continue
			}
			s.executeConsoleCommandWithInput(line, out, reader)
		}
	}
}

// consoleLineReader превращает поток строк сканера консоли в io.Reader для мастера setup.
type consoleLineReader struct {
	ctx     context.Context
	lines   <-chan string
	pending []byte
}

func (r *consoleLineReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if len(r.pending) > 0 {
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
	select {
	case <-r.ctx.Done():
		return 0, io.EOF
	case line, ok := <-r.lines:
		if !ok {
			return 0, io.EOF
		}
		r.pending = []byte(line + "\n")
		n := copy(p, r.pending)
		r.pending = r.pending[n:]
		return n, nil
	}
}

func (s *fileServer) executeConsoleCommand(line string, out io.Writer) {
	s.executeConsoleCommandWithInput(line, out, nil)
}

func (s *fileServer) executeConsoleCommandWithInput(line string, out io.Writer, in io.Reader) {
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) == 0 {
		return
	}
	cmd := strings.ToLower(fields[0])
	switch cmd {
	case "setup":
		if in == nil {
			fmt.Fprintln(out, "Команда setup доступна только в интерактивной консоли.")
			return
		}
		s.runSetup(in, out)
	case "status":
		_, _ = io.WriteString(out, s.formatStatus())
	case "startall":
		if errs := s.startAllServices(); len(errs) > 0 {
			for _, err := range errs {
				fmt.Fprintf(out, "Ошибка запуска: %v\n", err)
			}
			return
		}
		fmt.Fprintln(out, "Все службы запущены.")
	case "stopall":
		s.stopAllServices()
		fmt.Fprintln(out, "Все службы остановлены.")
	case "restart":
		if errs := s.restartAllServices(); len(errs) > 0 {
			for _, err := range errs {
				fmt.Fprintf(out, "Ошибка перезапуска: %v\n", err)
			}
			return
		}
		fmt.Fprintln(out, "Все службы перезапущены.")
	case "stats", "s":
		_, _ = io.WriteString(out, s.formatStats())
	case "chanttl":
		if len(fields) != 2 {
			fmt.Fprintln(out, "Использование: chanttl <минуты> | off")
			return
		}
		arg := strings.ToLower(strings.TrimSpace(fields[1]))
		minutes := 0
		if arg == "off" || arg == "выкл" {
			minutes = -1
		} else {
			n, err := strconv.Atoi(arg)
			if err != nil || n < 0 {
				fmt.Fprintln(out, "Ошибка: укажите минуты >= 0 или off")
				return
			}
			minutes = n
		}
		saveErr := s.setChannelCleanupMin(minutes)
		switch {
		case minutes < 0:
			fmt.Fprintln(out, "Автоудаление исчезнувших каналов отключено.")
		case minutes == 0:
			fmt.Fprintln(out, "Исчезнувшие каналы удаляются сразу.")
		default:
			fmt.Fprintf(out, "Автоудаление исчезнувших каналов: через %d мин.\n", minutes)
		}
		if saveErr != nil {
			fmt.Fprintf(out, "Не удалось сохранить fileserver.json: %v\n", saveErr)
		}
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
	case "setmumblepass", "mumblepass":
		if len(fields) < 2 {
			if cmd == "mumblepass" {
				fmt.Fprintln(out, "Использование: mumblepass <пароль> | clear")
			} else {
				fmt.Fprintln(out, "Использование: setmumblepass <пароль> | off")
			}
			return
		}
		pass := strings.TrimSpace(strings.Join(fields[1:], " "))
		if strings.EqualFold(pass, "off") || strings.EqualFold(pass, "clear") {
			pass = ""
		}
		s.applyMumblePassCommand(pass, out)
	case "supw":
		if len(fields) < 2 {
			fmt.Fprintln(out, "Использование: supw <пароль>")
			return
		}
		pass := strings.TrimSpace(strings.Join(fields[1:], " "))
		pass = sanitizePasswordLine(pass)
		if pass == "" {
			fmt.Fprintln(out, "Ошибка: пустой пароль SuperUser")
			return
		}
		if err := s.supervisor().Stop("mumble"); err != nil {
			fmt.Fprintf(out, "Не удалось остановить Mumble: %v\n", err)
			return
		}
		if err := s.runMumbleSupw(pass); err != nil {
			fmt.Fprintf(out, "Ошибка установки пароля SuperUser: %v\n", err)
			if startErr := s.supervisor().Start("mumble"); startErr != nil {
				fmt.Fprintf(out, "Не удалось запустить Mumble: %v\n", startErr)
			}
			return
		}
		if err := s.supervisor().Start("mumble"); err != nil {
			fmt.Fprintf(out, "Пароль SuperUser установлен, но не удалось запустить Mumble: %v\n", err)
			return
		}
		fmt.Fprintln(out, "Пароль SuperUser установлен, Mumble перезапущен.")
	case "setip":
		if len(fields) != 2 {
			fmt.Fprintln(out, "Использование: setip <IP или домен>")
			return
		}
		ip := strings.TrimSpace(fields[1])
		if ip == "" {
			fmt.Fprintln(out, "Ошибка: пустой IP")
			return
		}
		if err := s.setPublicIP(ip); err != nil {
			fmt.Fprintf(out, "Ошибка сохранения fileserver.json: %v\n", err)
			return
		}
		fmt.Fprintf(out, "Внешний IP сервера установлен: %s\n", ip)
	case "setports":
		if len(fields) != 4 {
			fmt.Fprintln(out, "Использование: setports <mumble_port> <mtx_port> <file_port>")
			return
		}
		mp, err1 := strconv.Atoi(fields[1])
		tp, err2 := strconv.Atoi(fields[2])
		fp, err3 := strconv.Atoi(fields[3])
		if err1 != nil || err2 != nil || err3 != nil || !validPort(mp) || !validPort(tp) || !validPort(fp) {
			fmt.Fprintln(out, "Ошибка: порты должны быть целыми числами 1..65535")
			return
		}
		murmurPath, mtxPath, saveErr, updErrs := s.setPorts(mp, tp, fp)
		if saveErr != nil {
			fmt.Fprintf(out, "Не удалось сохранить fileserver.json: %v\n", saveErr)
		} else {
			fmt.Fprintf(out, "Порты сохранены: Mumble %d, MediaMTX %d, файлы %d\n", mp, tp, fp)
		}
		if murmurPath != "" {
			fmt.Fprintf(out, "%s обновлён (резервная копия %s.bak)\n", murmurPath, murmurPath)
		}
		if mtxPath != "" {
			fmt.Fprintf(out, "%s обновлён (резервная копия %s.bak)\n", mtxPath, mtxPath)
		}
		for _, e := range updErrs {
			if e != nil {
				fmt.Fprintf(out, "Ошибка обновления конфигурации: %v\n", e)
			}
		}
		if errs := s.restartAllServices(); len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(out, "Ошибка перезапуска служб: %v\n", e)
			}
		} else {
			fmt.Fprintln(out, "Службы перезапущены на новых портах.")
		}
	case "invite":
		uses := 1
		ip := ""
		args := fields[1:]
		switch len(args) {
		case 0:
		case 1:
			if n, err := strconv.Atoi(args[0]); err == nil {
				uses = n
			} else {
				ip = strings.TrimSpace(args[0])
			}
		default:
			ip = strings.TrimSpace(args[0])
			n, err := strconv.Atoi(args[1])
			if err != nil {
				fmt.Fprintln(out, "Использование: invite [ip] [количество_активаций]")
				return
			}
			uses = n
		}
		if uses <= 0 || uses > 100000 {
			fmt.Fprintln(out, "Ошибка: количество активаций должно быть от 1 до 100000")
			return
		}
		code, link, err := s.createInvite(ip, uses)
		if err != nil {
			fmt.Fprintf(out, "Ошибка создания инвайта: %v\n", err)
			return
		}
		fmt.Fprintf(out, "Инвайт %s создан (активаций: %d):\n%s\n", code, uses, link)
	case "invites":
		invites := s.listInvites()
		if len(invites) == 0 {
			fmt.Fprintln(out, "Активных инвайтов нет.")
			return
		}
		s.cfgMu.Lock()
		publicIP := strings.TrimSpace(s.publicIP)
		if publicIP == "" {
			publicIP = "127.0.0.1"
		}
		mumblePort := s.mumblePortOrDefault()
		mtxPort := s.mtxPortOrDefault()
		filePort := s.filePortOrDefault()
		s.cfgMu.Unlock()
		fmt.Fprintf(out, "Активные инвайты (%d):\n", len(invites))
		for _, inv := range invites {
			link := fmt.Sprintf("md://%s:%d:%d:%d/%s",
				publicIP, mumblePort, mtxPort, filePort, inv.Code)
			fmt.Fprintf(out, "  %s | осталось активаций: %d | создан: %s\n",
				link, inv.UsesLeft, inv.CreatedAt.Local().Format("2006-01-02 15:04:05"))
		}
	case "delinvite":
		if len(fields) != 2 {
			fmt.Fprintln(out, "Использование: delinvite <CODE>")
			return
		}
		code := fields[1]
		found, err := s.deleteInvite(code)
		if !found {
			fmt.Fprintf(out, "Инвайт %s не найден.\n", code)
			return
		}
		if err != nil {
			fmt.Fprintf(out, "Инвайт %s удалён, но не удалось сохранить fileserver.json: %v\n", code, err)
		} else {
			fmt.Fprintf(out, "Инвайт %s удалён.\n", code)
		}
	case "users":
		users := s.listUsers()
		if len(users) == 0 {
			fmt.Fprintln(out, "Зарегистрированных пользователей нет.")
			return
		}
		fmt.Fprintf(out, "Зарегистрированные пользователи (%d):\n", len(users))
		for _, u := range users {
			fmt.Fprintf(out, "  %s | token: %s | mtx_pass: %s | создан: %s\n",
				u.Nick, u.Token, u.MTXPass, u.CreatedAt.Local().Format("2006-01-02 15:04:05"))
		}
	case "deluser":
		if len(fields) < 2 {
			fmt.Fprintln(out, "Использование: deluser <ник>")
			return
		}
		nick := strings.Join(fields[1:], " ")
		found, err := s.deleteUser(nick)
		if !found {
			fmt.Fprintf(out, "Пользователь %s не найден.\n", nick)
			return
		}
		if err != nil {
			fmt.Fprintf(out, "Пользователь %s удалён, но были ошибки: %v\n", nick, err)
		} else {
			fmt.Fprintf(out, "Пользователь %s удалён.\n", nick)
		}
	case "update":
		force := false
		repo := defaultServerUpdateRepo
		for _, arg := range fields[1:] {
			arg = strings.TrimSpace(arg)
			if arg == "" {
				continue
			}
			if strings.EqualFold(arg, "force") {
				force = true
				continue
			}
			repo = arg
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		err := s.updateServerBinaryWithOptions(ctx, repo, force, out)
		cancel()
		if err != nil {
			fmt.Fprintf(out, "Ошибка обновления: %v\n", err)
		}
	case "help", "?":
		_, _ = io.WriteString(out, consoleHelp())
	default:
		fmt.Fprintf(out, "Неизвестная команда %q. Введите help.\n", fields[0])
	}
}

func (s *fileServer) applyMumblePassCommand(pass string, out io.Writer) {
	pass = sanitizePasswordLine(pass)
	murmurPath, saveErr, updErr := s.setMumblePass(pass)
	if saveErr != nil {
		fmt.Fprintf(out, "Не удалось сохранить fileserver.json: %v\n", saveErr)
	} else if pass == "" {
		fmt.Fprintln(out, "Пароль Mumble отключён.")
	} else {
		fmt.Fprintln(out, "Пароль Mumble сохранён.")
	}
	if murmurPath != "" {
		fmt.Fprintf(out, "%s обновлён (резервная копия %s.bak)\n", murmurPath, murmurPath)
	}
	if updErr != nil {
		fmt.Fprintf(out, "Ошибка обновления murmur.ini: %v\n", updErr)
	}
	if err := s.reloadService("mumble"); err != nil {
		fmt.Fprintf(out, "Не удалось перезапустить Mumble: %v\n", err)
	}
}

func consoleHelp() string {
	return "Команды bunker-server:\n" +
		"  setup                            — интерактивный мастер первичной настройки\n" +
		"  status                           — статус FileServer, Mumble и MediaMTX\n" +
		"  startall / stopall / restart     — запуск, остановка и перезапуск всех служб\n" +
		"  stats, s                         — онлайн, активные просмотры и хранилище\n" +
		"  limit <МБ>, max <МБ>             — установить лимит хранения (0 — без лимита)\n" +
		"  chanttl <минуты> | off           — автоудаление истории/файлов исчезнувших каналов\n" +
		"  clear                            — удалить все файлы и очистить хранилище\n" +
		"  del <ID>                         — удалить файл по ID\n" +
		"  setip <IP или домен>             — сохранить внешний IP сервера\n" +
		"  setports <mumble> <mtx> <files>  — сохранить порты, обновить конфиги и перезапустить службы\n" +
		"  mumblepass <пароль> | clear      — задать/очистить serverpassword Mumble и перезапустить Mumble\n" +
		"  supw <пароль>                    — задать пароль SuperUser Mumble через -supw и перезапустить Mumble\n" +
		"  setmumblepass <пароль> | off     — то же, что mumblepass (совместимость)\n" +
		"  invite [ip] [активаций]          — создать инвайт-ссылку md://...\n" +
		"  invites                          — показать активные инвайты и полные ссылки\n" +
		"  delinvite <CODE>                 — удалить неиспользованный инвайт\n" +
		"  users                            — показать зарегистрированных друзей\n" +
		"  deluser <ник>                    — удалить друга и отозвать доступ\n" +
		"  update [force] [owner/repo]      — обновить bunker-server из GitHub-релиза (по умолчанию " + defaultServerUpdateRepo + ")\n" +
		"  help, ?                          — справка\n"
}

func (s *fileServer) setStorageLimit(mb int64) error {
	if mb < 0 {
		mb = 0
	}
	s.mu.Lock()
	s.maxStorageMB = mb
	s.mu.Unlock()

	saveErr := s.saveConfig()
	s.enforceStorageLimit()
	return saveErr
}

// setChannelCleanupMin сохраняет таймер очистки исчезнувших каналов
// (0 — сразу, отрицательное значение — отключено) и пересчитывает таймеры.
func (s *fileServer) setChannelCleanupMin(minutes int) error {
	if minutes < -1 {
		minutes = -1
	}
	s.cfgMu.Lock()
	s.channelCleanupMin = minutes
	snap := s.configSnapshotLocked()
	s.cfgMu.Unlock()
	saveErr := s.persistConfigSnapshot(snap)
	s.rescheduleChannelCleanups()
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
		if !meta.P2POnly {
			total += meta.Size
		}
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
			kind := ""
			if meta.P2POnly {
				kind = " | P2P"
			}
			fmt.Fprintf(&b, "  - %s | %s | %.2f МБ | %s | %s%s\n",
				meta.ID, meta.Name, float64(meta.Size)/(1024*1024), meta.Sender,
				meta.CreatedAt.Local().Format("2006-01-02 15:04:05"), kind)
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
		Subject:               pkix.Name{CommonName: "Bunker Server"},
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

// ---------- Пользователи, инвайты и конфигурация сервера ----------

type userView struct {
	Nick      string
	Token     string
	MTXPass   string
	CertFP    string
	CreatedAt time.Time
}

func validPort(p int) bool {
	return p >= 1 && p <= 65535
}

func (s *fileServer) mumblePortOrDefault() int {
	if validPort(s.mumblePort) {
		return s.mumblePort
	}
	return defaultMumblePort
}

func (s *fileServer) mtxPortOrDefault() int {
	if validPort(s.mtxPort) {
		return s.mtxPort
	}
	return defaultMTXPort
}

func (s *fileServer) filePortOrDefault() int {
	if validPort(s.filePort) {
		return s.filePort
	}
	return defaultFilePort
}

func cloneUsers(users map[string]*serverUser) map[string]*serverUser {
	out := make(map[string]*serverUser, len(users))
	for nick, u := range users {
		if u == nil {
			continue
		}
		cp := *u
		out[nick] = &cp
	}
	return out
}

func cloneInvites(invites map[string]*serverInvite) map[string]*serverInvite {
	out := make(map[string]*serverInvite, len(invites))
	for code, inv := range invites {
		if inv == nil {
			continue
		}
		cp := *inv
		out[code] = &cp
	}
	return out
}

// configSnapshotLocked собирает снимок конфигурации; вызывать под cfgMu.
func (s *fileServer) configSnapshotLocked() serverConfig {
	s.mu.Lock()
	maxStorageMB := s.maxStorageMB
	s.mu.Unlock()
	return serverConfig{
		Token:             s.token,
		MaxStorageMB:      maxStorageMB,
		PublicIP:          s.publicIP,
		MumblePort:        s.mumblePortOrDefault(),
		MTXPort:           s.mtxPortOrDefault(),
		FilePort:          s.filePortOrDefault(),
		MumblePass:        s.mumblePass,
		AutoStartServers:  s.autoStartServers,
		ChannelCleanupMin: s.channelCleanupMin,
		Users:             cloneUsers(s.users),
		Invites:           cloneInvites(s.invites),
	}
}

func (s *fileServer) persistConfigSnapshot(snap serverConfig) error {
	if strings.TrimSpace(s.configPath) == "" {
		return nil
	}
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	return saveServerConfig(s.configPath, snap)
}

func (s *fileServer) saveConfig() error {
	s.cfgMu.Lock()
	snap := s.configSnapshotLocked()
	s.cfgMu.Unlock()
	return s.persistConfigSnapshot(snap)
}

func (s *fileServer) setPublicIP(ip string) error {
	ip = strings.TrimSpace(ip)
	s.cfgMu.Lock()
	s.publicIP = ip
	snap := s.configSnapshotLocked()
	s.cfgMu.Unlock()
	return s.persistConfigSnapshot(snap)
}

// findMurmurIniPath ищет конфигурацию Mumble в рабочих каталогах сервера.
// Возвращает пустую строку, если ни один из файлов не найден.
func (s *fileServer) findMurmurIniPath() string {
	dir := s.baseDirPath()
	candidates := []string{
		filepath.Join(dir, "mumble", "mumble-server.ini"),
		filepath.Join(dir, "mumble", "murmur.ini"),
		filepath.Join(dir, "Mumble", "server", "mumble-server.ini"),
		filepath.Join(dir, "Mumble", "server", "murmur.ini"),
		filepath.Join(dir, "mumble-server.ini"),
		filepath.Join(dir, "murmur.ini"),
	}
	for _, path := range candidates {
		if fileExists(path) {
			return path
		}
	}
	return ""
}

// findMediaMTXYmlPath ищет конфигурацию MediaMTX в рабочих каталогах сервера.
// Возвращает пустую строку, если ни один из файлов не найден.
func (s *fileServer) findMediaMTXYmlPath() string {
	dir := s.baseDirPath()
	candidates := []string{
		filepath.Join(dir, "mediaMTX", "mediamtx.yml"),
		filepath.Join(dir, "mediamtx_v1.22.0", "mediamtx.yml"),
		filepath.Join(dir, "mediamtx.yml"),
	}
	for _, path := range candidates {
		if fileExists(path) {
			return path
		}
	}
	return ""
}

// setMumblePass сохраняет пароль Mumble и обновляет serverpassword= в найденном
// конфигурационном файле Mumble. Возвращает путь обновлённого файла (или "").
func (s *fileServer) setMumblePass(pass string) (string, error, error) {
	pass = sanitizePasswordLine(pass)
	if strings.EqualFold(pass, "off") || strings.EqualFold(pass, "clear") {
		pass = ""
	}
	s.cfgMu.Lock()
	s.mumblePass = pass
	snap := s.configSnapshotLocked()
	s.cfgMu.Unlock()

	saveErr := s.persistConfigSnapshot(snap)
	murmurUpdatedPath := ""
	var updErr error
	murmurPath := s.findMurmurIniPath()
	if murmurPath == "" {
		if createdPath, _, err := s.ensureDefaultMurmurIni(pass); err != nil {
			updErr = fmt.Errorf("mumble-server.ini: %w", err)
		} else if createdPath != "" {
			murmurPath = createdPath
			murmurUpdatedPath = createdPath
		}
	}
	if murmurPath != "" && murmurUpdatedPath == "" {
		if err := updateMurmurPassword(murmurPath, pass); err != nil {
			updErr = fmt.Errorf("%s: %w", murmurPath, err)
		} else {
			murmurUpdatedPath = murmurPath
		}
	}
	return murmurUpdatedPath, saveErr, updErr
}

func (s *fileServer) baseDirPath() string {
	if strings.TrimSpace(s.baseDir) != "" {
		return s.baseDir
	}
	if strings.TrimSpace(s.configPath) != "" {
		return filepath.Dir(s.configPath)
	}
	return "."
}

// setPorts сохраняет порты и обновляет найденные конфигурации Mumble и MediaMTX.
// Возвращает пути обновлённых файлов (или "" для ненайденных).
func (s *fileServer) setPorts(mumblePort, mtxPort, filePort int) (string, string, error, []error) {
	s.cfgMu.Lock()
	s.mumblePort = mumblePort
	s.mtxPort = mtxPort
	s.filePort = filePort
	snap := s.configSnapshotLocked()
	s.cfgMu.Unlock()

	saveErr := s.persistConfigSnapshot(snap)

	var updErrs []error
	murmurUpdatedPath := ""
	mtxUpdatedPath := ""

	if murmurPath := s.findMurmurIniPath(); murmurPath != "" {
		if err := updateMurmurIni(murmurPath, mumblePort); err != nil {
			updErrs = append(updErrs, fmt.Errorf("%s: %w", murmurPath, err))
		} else {
			murmurUpdatedPath = murmurPath
		}
	}
	if mtxPath := s.findMediaMTXYmlPath(); mtxPath != "" {
		if err := updateMediaMTXPorts(mtxPath, mtxPort); err != nil {
			updErrs = append(updErrs, fmt.Errorf("%s: %w", mtxPath, err))
		} else {
			mtxUpdatedPath = mtxPath
		}
	}
	return murmurUpdatedPath, mtxUpdatedPath, saveErr, updErrs
}

func generateInviteCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("INV-%04X", uint16(time.Now().UnixNano()))
	}
	for i := range buf {
		buf[i] = alphabet[int(buf[i])%len(alphabet)]
	}
	return "INV-" + string(buf)
}

func (s *fileServer) createInvite(ip string, uses int) (string, string, error) {
	ip = strings.TrimSpace(ip)
	s.cfgMu.Lock()
	if s.invites == nil {
		s.invites = make(map[string]*serverInvite)
	}
	if ip != "" {
		s.publicIP = ip
	}
	publicIP := strings.TrimSpace(s.publicIP)
	if publicIP == "" {
		publicIP = localIP()
	}
	var code string
	for {
		code = generateInviteCode()
		if _, exists := s.invites[code]; !exists {
			break
		}
	}
	inv := &serverInvite{
		Code:      code,
		UsesLeft:  uses,
		CreatedAt: time.Now().UTC(),
	}
	s.invites[code] = inv
	snap := s.configSnapshotLocked()
	link := fmt.Sprintf("md://%s:%d:%d:%d/%s",
		publicIP, snap.MumblePort, snap.MTXPort, snap.FilePort, code)
	s.cfgMu.Unlock()

	if err := s.persistConfigSnapshot(snap); err != nil {
		return code, link, err
	}
	return code, link, nil
}

// deleteInvite удаляет инвайт по коду (без учёта регистра) и сохраняет fileserver.json.
func (s *fileServer) deleteInvite(code string) (bool, error) {
	code = strings.TrimSpace(code)
	if code == "" {
		return false, nil
	}
	s.cfgMu.Lock()
	if s.invites == nil {
		s.cfgMu.Unlock()
		return false, nil
	}
	key := ""
	for k := range s.invites {
		if strings.EqualFold(k, code) {
			key = k
			break
		}
	}
	if key == "" {
		s.cfgMu.Unlock()
		return false, nil
	}
	delete(s.invites, key)
	snap := s.configSnapshotLocked()
	s.cfgMu.Unlock()
	return true, s.persistConfigSnapshot(snap)
}

func (s *fileServer) listInvites() []serverInvite {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	out := make([]serverInvite, 0, len(s.invites))
	for _, inv := range s.invites {
		if inv == nil || inv.UsesLeft <= 0 {
			continue
		}
		out = append(out, *inv)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

func (s *fileServer) listUsers() []userView {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	out := make([]userView, 0, len(s.users))
	for nick, u := range s.users {
		if u == nil {
			continue
		}
		out = append(out, userView{
			Nick:      nick,
			Token:     u.Token,
			MTXPass:   u.MTXPass,
			CertFP:    u.CertFP,
			CreatedAt: u.CreatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Nick < out[j].Nick })
	return out
}

// deleteUser удаляет пользователя, обновляет fileserver.json/mediamtx.yml
// и немедленно исключает его из Watch Party и P2P-сидов.
func (s *fileServer) deleteUser(nick string) (bool, error) {
	nick = strings.TrimSpace(nick)
	s.cfgMu.Lock()
	if s.users == nil {
		s.cfgMu.Unlock()
		return false, nil
	}
	if _, ok := s.users[nick]; !ok {
		s.cfgMu.Unlock()
		return false, nil
	}
	delete(s.users, nick)
	snap := s.configSnapshotLocked()
	usersSnap := cloneUsers(s.users)
	s.cfgMu.Unlock()

	s.revokeUserAccess(nick)

	saveErr := s.persistConfigSnapshot(snap)
	mtxErr := s.syncMediaMTXUsers(usersSnap)
	if err := s.reloadService("mediamtx"); err != nil {
		log.Printf("deluser: не удалось перезапустить MediaMTX: %v", err)
	}
	if saveErr != nil && mtxErr != nil {
		return true, fmt.Errorf("fileserver.json: %v; mediamtx.yml: %v", saveErr, mtxErr)
	}
	if saveErr != nil {
		return true, saveErr
	}
	return true, mtxErr
}

// revokeUserAccess немедленно удаляет ник из активных Watch Party и P2P-сидов.
func (s *fileServer) revokeUserAccess(nick string) {
	now := time.Now()
	s.wpMu.Lock()
	for fileID, st := range s.watchParties {
		if st == nil || st.Members == nil {
			continue
		}
		if _, ok := st.Members[nick]; !ok {
			continue
		}
		s.removeWatchPartyMemberLocked(fileID, st, nick, now)
	}
	s.wpMu.Unlock()

	s.mu.Lock()
	for fileID, owners := range s.seedOwners {
		for addr, owner := range owners {
			if owner != nick {
				continue
			}
			delete(owners, addr)
			if seedMap := s.seeds[fileID]; seedMap != nil {
				delete(seedMap, addr)
			}
		}
		if len(owners) == 0 {
			delete(s.seedOwners, fileID)
		}
	}
	s.mu.Unlock()
}

func (s *fileServer) syncMediaMTXUsers(users map[string]*serverUser) error {
	if strings.TrimSpace(s.configPath) == "" && strings.TrimSpace(s.baseDir) == "" {
		return nil
	}
	path := s.findMediaMTXYmlPath()
	if path == "" {
		return nil
	}
	return updateMediaMTXUsers(path, users)
}

func localIP() string {
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, addr := range addrs {
			if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.To4() != nil && !ipNet.IP.IsLoopback() {
				return ipNet.IP.String()
			}
		}
	}
	return "127.0.0.1"
}

func randomHex(n int) string {
	if n <= 0 {
		n = 16
	}
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func writeFileWithBackup(path string, data []byte) error {
	if old, err := os.ReadFile(path); err == nil {
		if err := os.WriteFile(path+".bak", old, 0o644); err != nil {
			return err
		}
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

var (
	murmurPortRe = regexp.MustCompile(`^(\s*port\s*=\s*)(\d+)(.*)$`)
	murmurPassRe = regexp.MustCompile(`^(\s*serverpassword\s*=\s*)([^\r\n]*)(\r?)$`)
	mtxRTSPRe    = regexp.MustCompile(`^(\s*rtspAddress\s*:\s*)(.*?)(\r?)$`)
)

func updateMurmurIni(path string, port int) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	updated := false
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if m := murmurPortRe.FindStringSubmatch(line); m != nil {
			lines[i] = m[1] + strconv.Itoa(port) + m[3]
			updated = true
			break
		}
	}
	if !updated {
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, "")
		}
		lines = append(lines, fmt.Sprintf("port=%d", port))
	}
	return writeFileWithBackup(path, []byte(strings.Join(lines, "\n")))
}

func updateMurmurPassword(path, pass string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	updated := false
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if m := murmurPassRe.FindStringSubmatch(line); m != nil {
			lines[i] = m[1] + pass + m[3]
			updated = true
			break
		}
	}
	if !updated {
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, "")
		}
		lines = append(lines, "serverpassword="+pass)
	}
	return writeFileWithBackup(path, []byte(strings.Join(lines, "\n")))
}

func updateMediaMTXPorts(path string, mtxPort int) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := strings.Split(string(raw), "\n")
	replaced := false
	for i, line := range lines {
		if m := mtxRTSPRe.FindStringSubmatch(line); m != nil {
			val := strings.TrimSpace(m[2])
			val = strings.Trim(val, `"'`)
			newVal := ":" + strconv.Itoa(mtxPort)
			if idx := strings.LastIndex(val, ":"); idx >= 0 {
				prefix := val[:idx]
				if prefix != "" {
					newVal = prefix + ":" + strconv.Itoa(mtxPort)
				}
			}
			lines[i] = m[1] + newVal + m[3]
			replaced = true
			break
		}
	}
	if !replaced {
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, "")
		}
		lines = append(lines, "rtspAddress: :"+strconv.Itoa(mtxPort))
	}
	return writeFileWithBackup(path, []byte(strings.Join(lines, "\n")))
}

func yamlScalar(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return `""`
	}
	needsQuote := strings.HasPrefix(s, "-") || strings.HasPrefix(s, "?") ||
		strings.HasPrefix(s, ":") || strings.Contains(s, ": ") ||
		strings.Contains(s, " #") || strings.HasPrefix(s, "#") ||
		strings.ContainsAny(s, "\r\n\t")
	if !needsQuote {
		return s
	}
	return strconv.Quote(s)
}

func renderMediaMTXUsers(users map[string]*serverUser) []string {
	names := make([]string, 0, len(users))
	for nick, u := range users {
		if u == nil {
			continue
		}
		names = append(names, nick)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return []string{"authInternalUsers: []"}
	}
	lines := []string{"authInternalUsers:"}
	for _, nick := range names {
		u := users[nick]
		lines = append(lines,
			"  - user: "+yamlScalar(nick),
			"    pass: "+yamlScalar(u.MTXPass),
			"    permissions:",
			"      - action: publish",
			"      - action: read",
		)
	}
	return lines
}

func updateMediaMTXUsers(path string, users map[string]*serverUser) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	start := -1
	for i, line := range lines {
		if strings.HasPrefix(line, "authInternalUsers:") {
			start = i
			break
		}
	}
	block := renderMediaMTXUsers(users)
	var out []string
	if start < 0 {
		out = append(out, lines...)
		if len(out) > 0 && out[len(out)-1] == "" {
			out = out[:len(out)-1]
		}
		out = append(out, block...)
		out = append(out, "")
	} else {
		end := start + 1
		for end < len(lines) {
			line := lines[end]
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				end++
				continue
			}
			if line[0] == ' ' || line[0] == '\t' || strings.HasPrefix(line, "-") {
				end++
				continue
			}
			break
		}
		out = append(out, lines[:start]...)
		out = append(out, block...)
		out = append(out, lines[end:]...)
	}
	newData := []byte(strings.Join(out, "\n"))
	if string(newData) == string(raw) {
		return nil
	}
	return writeFileWithBackup(path, newData)
}

// loadServerConfig читает fileserver.json (при отсутствии/ошибке возвращает настройки по умолчанию).
func loadServerConfig(path string) serverConfig {
	cfg := serverConfig{
		MumblePort:        defaultMumblePort,
		MTXPort:           defaultMTXPort,
		FilePort:          defaultFilePort,
		AutoStartServers:  true,
		ChannelCleanupMin: defaultChannelCleanupMin,
		Users:             make(map[string]*serverUser),
		Invites:           make(map[string]*serverInvite),
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return serverConfig{
			MumblePort:        defaultMumblePort,
			MTXPort:           defaultMTXPort,
			FilePort:          defaultFilePort,
			AutoStartServers:  true,
			ChannelCleanupMin: defaultChannelCleanupMin,
			Users:             make(map[string]*serverUser),
			Invites:           make(map[string]*serverInvite),
		}
	}
	if cfg.MaxStorageMB < 0 {
		cfg.MaxStorageMB = 0
	}
	if cfg.ChannelCleanupMin < -1 {
		cfg.ChannelCleanupMin = -1
	}
	cfg.PublicIP = strings.TrimSpace(cfg.PublicIP)
	cfg.MumblePass = strings.TrimSpace(cfg.MumblePass)
	if !validPort(cfg.MumblePort) {
		cfg.MumblePort = defaultMumblePort
	}
	if !validPort(cfg.MTXPort) {
		cfg.MTXPort = defaultMTXPort
	}
	if !validPort(cfg.FilePort) {
		cfg.FilePort = defaultFilePort
	}
	if cfg.Users == nil {
		cfg.Users = make(map[string]*serverUser)
	}
	if cfg.Invites == nil {
		cfg.Invites = make(map[string]*serverInvite)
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
