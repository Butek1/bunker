package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ServerEntry — сохранённый сервер (Mumble + MediaMTX) для панели серверов.
type ServerEntry struct {
	ID              string `json:"ID"`
	Name            string `json:"Name"`
	MumbleAddr      string `json:"MumbleAddr"`
	MediaMTXIP      string `json:"MediaMTXIP"`
	MediaMTXAuth    string `json:"MediaMTXAuth"` // "user:pass" для RTSP, пусто — без авторизации
	FileServerPort  int    `json:"FileServerPort"`
	FileServerToken string `json:"FileServerToken"`
	InviteCode      string `json:"InviteCode"`
	MumblePass      string `json:"MumblePass"`
}

// Порты по умолчанию для инвайт-ссылок md://IP:64738:8554:8443/CODE.
const (
	InviteDefaultMumblePort = 64738
	InviteDefaultMTXPort    = 8554
	InviteDefaultFilePort   = 8443
)

// InviteLink — разобранная умная инвайт-ссылка md://IP:MumblePort:MTXPort:FilePort/CODE.
type InviteLink struct {
	IP         string
	Host       string
	MumblePort int
	MTXPort    int
	FilePort   int
	Code       string
}

// parseInviteLink разбирает md://IP:64738:8554:8443/INV-1234 и сокращённый
// вариант md://IP/INV-1234 (порты по умолчанию 64738, 8554, 8443).
func parseInviteLink(raw string) (InviteLink, error) {
	var link InviteLink
	raw = strings.TrimSpace(raw)
	if len(raw) < len("md://") || !strings.EqualFold(raw[:len("md://")], "md://") {
		return link, errors.New("ссылка должна начинаться с md://")
	}
	rest := raw[len("md://"):]
	slash := strings.Index(rest, "/")
	if slash < 0 {
		return link, errors.New("в ссылке нет кода приглашения")
	}
	authority := strings.TrimSpace(rest[:slash])
	code := strings.TrimSpace(rest[slash+1:])
	if i := strings.IndexAny(code, "?#"); i >= 0 {
		code = code[:i]
	}
	code = strings.Trim(strings.TrimSpace(code), "/")
	if authority == "" || code == "" {
		return link, errors.New("ссылка должна содержать IP и код приглашения")
	}

	host := ""
	ports := []string{}
	if strings.HasPrefix(authority, "[") {
		end := strings.Index(authority, "]")
		if end < 0 {
			return link, errors.New("некорректный IPv6-адрес в ссылке")
		}
		host = authority[1:end]
		tail := authority[end+1:]
		if tail != "" {
			if !strings.HasPrefix(tail, ":") {
				return link, errors.New("некорректные порты в ссылке")
			}
			ports = strings.Split(tail[1:], ":")
			if len(ports) != 3 {
				return link, errors.New("ожидается формат md://IP:mumble_port:mtx_port:file_port/CODE")
			}
		}
	} else {
		parts := strings.Split(authority, ":")
		switch len(parts) {
		case 1:
			host = parts[0]
		case 4:
			host = parts[0]
			ports = parts[1:]
		default:
			return link, errors.New("ожидается формат md://IP:mumble_port:mtx_port:file_port/CODE")
		}
	}
	host = strings.TrimSpace(host)
	if host == "" || strings.ContainsAny(host, " \t\r\n") {
		return link, errors.New("некорректный IP или домен в ссылке")
	}

	mumblePort, mtxPort, filePort := InviteDefaultMumblePort, InviteDefaultMTXPort, InviteDefaultFilePort
	if len(ports) == 3 {
		vals := make([]int, 3)
		for i, p := range ports {
			n, err := strconv.Atoi(strings.TrimSpace(p))
			if err != nil || n < 1 || n > 65535 {
				return link, fmt.Errorf("некорректный порт в ссылке: %q", p)
			}
			vals[i] = n
		}
		mumblePort, mtxPort, filePort = vals[0], vals[1], vals[2]
	}
	link = InviteLink{
		IP:         host,
		Host:       host,
		MumblePort: mumblePort,
		MTXPort:    mtxPort,
		FilePort:   filePort,
		Code:       code,
	}
	return link, nil
}

// Config хранит все пользовательские настройки Bunker.
// Файл config.json лежит рядом с исполняемым файлом программы.
type Config struct {
	MumbleAddr               string `json:"MumbleAddr"`
	MediaMTXIP               string `json:"MediaMTXIP"`
	Nickname                 string `json:"Nickname"`
	SelectedMic              string `json:"SelectedMic"`
	AutoOnline               bool   `json:"AutoOnline"`
	StreamFPS                int    `json:"StreamFPS"`
	StreamBitrate            int    `json:"StreamBitrate"`
	StreamEncoder            string `json:"StreamEncoder"`
	StreamPlayer             string `json:"StreamPlayer"`                          // "mpv" или "ffplay"
	StreamResolution         string `json:"StreamResolution"`                      // "auto", "1920x1080", "1600x900", "1280x720"
	StreamSource             string `json:"StreamSource"`                          // "desktop", "monitor:<index>" или "window:<заголовок>"
	StreamAudioDevice        string `json:"StreamAudioDevice"`                     // имя устройства dshow для видеострима; пусто — без звука
	StreamCaptureWindowAudio bool   `json:"stream_capture_window_audio,omitempty"` // захватывать звук выбранного окна напрямую (WASAPI Process Loopback)
	AudioStreamDevice        string `json:"AudioStreamDevice"`                     // имя устройства dshow для отдельной аудиотрансляции

	// Геометрия окна mpv при просмотре стримов экрана: "WxH+X+Y".
	StreamWindowGeometry string `json:"stream_window_geometry,omitempty"`

	// Буфер просмотра стрима (mpv): 0..5 с, по умолчанию 0.5 с.
	// Значения > 0.5 с включают кеш и предзагрузку для сглаживания провалов связи.
	StreamBufferSec float64 `json:"stream_buffer_sec,omitempty"`

	// Ограничения скорости P2P/файлов в КБ/с. 0 — без ограничений.
	DownloadLimitKBps int `json:"download_limit_kbps,omitempty"`
	UploadLimitKBps   int `json:"upload_limit_kbps,omitempty"`
	// Отдельное ограничение скачивания встроенного BitTorrent-движка (КБ/с).
	// 0 — без ограничений.
	TorrentMaxDownloadKBps int `json:"torrent_max_download_kbps,omitempty"`

	// P2P-раздача: 0 — случайный свободный порт, 1..65535 — фиксированный.
	// UPnP автоматически пробрасывает этот порт на роутере (TCP).
	P2PFixedPort int  `json:"p2p_fixed_port,omitempty"`
	P2PUPnP      bool `json:"p2p_upnp,omitempty"`

	// Режим просмотра видео, которое ещё не скачано:
	// "stream" — качать и смотреть одновременно (по умолчанию),
	// "download" — сначала скачать полностью, затем открыть.
	VideoWatchMode string `json:"video_watch_mode,omitempty"`

	// Серверы (панель серверов слева) и активный сервер.
	Servers        []ServerEntry `json:"Servers"`
	ActiveServerID string        `json:"ActiveServerID"`

	// Входящий звук (вывод).
	SelectedOutputDevice string `json:"SelectedOutputDevice"`
	MasterOutputVolume   int    `json:"MasterOutputVolume"`         // 0..200 %, по умолчанию 100
	OutputBufferMs       int    `json:"OutputBufferMs"`             // 10..150 мс, по умолчанию 50
	JitterBufferMs       int    `json:"jitter_buffer_ms,omitempty"` // 10..2500 мс, по умолчанию 50

	// Оптимизация голосовой связи для мобильного/нестабильного интернета.
	AudioBitrateKbps int  `json:"audio_bitrate_kbps,omitempty"` // 16..96 кбит/с, по умолчанию 40
	AudioPacketMs    int  `json:"audio_packet_ms,omitempty"`    // 10, 20 или 40 мс, по умолчанию 20
	ForceTCPAudio    bool `json:"force_tcp_audio,omitempty"`    // голос только поверх TCP/TLS

	// Собственный микрофон / наушники.
	SelfMuted    bool `json:"SelfMuted"`
	SelfDeafened bool `json:"SelfDeafened"`

	// Пользовательский статус: "online" (В сети), "afk" (Отошёл), "dnd" (Не беспокоить).
	UserStatus string `json:"UserStatus"`

	// Передача звука (VAD, режим «Амплитуда»).
	VoiceMode    string  `json:"VoiceMode"`    // "vad" (активация по голосу) или "always" (непрерывно)
	VADSilenceDB float64 `json:"VADSilenceDB"` // порог закрытия (уровень тишины), -60.0..0.0 dB
	VADSpeechDB  float64 `json:"VADSpeechDB"`  // порог открытия (уровень речи), -60.0..0.0 dB
	VADHoldSec   float64 `json:"VADHoldSec"`   // удержание голоса, 0.0..2.0 с

	UserVolumes map[string]int  `json:"UserVolumes"`
	UserMuted   map[string]bool `json:"UserMuted"`
	WinWidth    int             `json:"WinWidth"`
	WinHeight   int             `json:"WinHeight"`

	// Положение разделителей и размер окна настроек.
	SidebarOffset   float64 `json:"SidebarOffset"`   // 0.12..0.60, по умолчанию 0.24
	UserPanelOffset float64 `json:"UserPanelOffset"` // 0.50..0.92, по умолчанию 0.82
	ChatSplitOffset float64 `json:"ChatSplitOffset"` // 0.35..0.85, по умолчанию 0.68 (чат / правая панель)
	SettingsWinW    int     `json:"SettingsWinW"`    // по умолчанию 780
	SettingsWinH    int     `json:"SettingsWinH"`    // по умолчанию 520
	ServerWinW      int     `json:"ServerWinW"`      // по умолчанию 680
	ServerWinH      int     `json:"ServerWinH"`      // по умолчанию 600

	// Размер окна выбора файла; 0 — использовать размер Fyne по умолчанию.
	FileDialogW int `json:"FileDialogW,omitempty"`
	FileDialogH int `json:"FileDialogH,omitempty"`
}

const (
	minJitterBufferMs      = 10
	maxJitterBufferMs      = 2500
	defaultJitterBufferMs  = 50
	minStreamBufferSec     = 0.5
	maxStreamBufferSec     = 5.0
	defaultStreamBufferSec = 0.5
)

// DefaultConfig возвращает настройки по умолчанию.
func DefaultConfig() *Config {
	return &Config{
		MumbleAddr:               "127.0.0.1:64738",
		MediaMTXIP:               "127.0.0.1",
		Nickname:                 "user1",
		SelectedMic:              "",
		AutoOnline:               false,
		StreamFPS:                30,
		StreamBitrate:            4500,
		StreamEncoder:            "x264",
		StreamPlayer:             StreamPlayerMPV,
		StreamResolution:         StreamResolutionAuto,
		StreamSource:             StreamSourceDesktop,
		StreamAudioDevice:        "",
		StreamCaptureWindowAudio: true,
		AudioStreamDevice:        "",
		StreamBufferSec:          defaultStreamBufferSec,
		VideoWatchMode:           VideoWatchModeStream,

		SelectedOutputDevice: "",
		MasterOutputVolume:   100,
		OutputBufferMs:       50,
		JitterBufferMs:       defaultJitterBufferMs,
		AudioBitrateKbps:     40,
		AudioPacketMs:        20,
		ForceTCPAudio:        false,
		SelfMuted:            false,
		SelfDeafened:         false,
		UserStatus:           UserStatusOnline,

		VoiceMode:    VoiceModeVAD,
		VADSilenceDB: -45.0,
		VADSpeechDB:  -35.0,
		VADHoldSec:   0.20,

		UserVolumes: map[string]int{},
		UserMuted:   map[string]bool{},
		WinWidth:    1180,
		WinHeight:   780,

		SidebarOffset:   0.24,
		UserPanelOffset: 0.82,
		ChatSplitOffset: 0.68,
		SettingsWinW:    780,
		SettingsWinH:    520,
		ServerWinW:      680,
		ServerWinH:      600,
	}
}

// Пользовательские статусы («В сети», «Отошёл», «Не беспокоить»).
const (
	UserStatusOnline = "online"
	UserStatusAFK    = "afk"
	UserStatusDND    = "dnd"
)

// Плееры для просмотра трансляций экрана.
const (
	StreamPlayerMPV    = "mpv"
	StreamPlayerFFplay = "ffplay"
)

// Режимы просмотра видео, которое ещё не полностью скачано.
const (
	VideoWatchModeStream   = "stream"   // качать и смотреть одновременно
	VideoWatchModeDownload = "download" // сначала скачать, потом посмотреть
)

// normalizeVideoWatchMode приводит значение к "stream" или "download".
// По умолчанию используется "stream" («качать и смотреть»).
func normalizeVideoWatchMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case VideoWatchModeDownload:
		return VideoWatchModeDownload
	default:
		return VideoWatchModeStream
	}
}

// normalizeAudioPacketMs приводит длительность исходящего пакета к 10, 20 или 40 мс.
func normalizeAudioPacketMs(ms int) int {
	switch ms {
	case 10, 40:
		return ms
	default:
		return 20
	}
}

// normalizeStreamPlayer приводит значение к "mpv" или "ffplay" (по умолчанию "mpv").
func normalizeStreamPlayer(player string) string {
	switch strings.ToLower(strings.TrimSpace(player)) {
	case StreamPlayerFFplay:
		return StreamPlayerFFplay
	default:
		return StreamPlayerMPV
	}
}

// Разрешения трансляции экрана.
const (
	StreamResolutionAuto  = "auto"
	StreamResolution1080p = "1920x1080"
	StreamResolution900p  = "1600x900"
	StreamResolution720p  = "1280x720"
)

// Источники видео для трансляции экрана.
const (
	StreamSourceDesktop     = "desktop"
	StreamSourceMonitorPref = "monitor:"
	StreamSourceWindowPref  = "window:"
)

// normalizeStreamResolution приводит значение к одному из допустимых разрешений
// (по умолчанию "auto" — родное разрешение экрана).
func normalizeStreamResolution(resolution string) string {
	switch strings.ToLower(strings.TrimSpace(resolution)) {
	case StreamResolution1080p:
		return StreamResolution1080p
	case StreamResolution900p:
		return StreamResolution900p
	case StreamResolution720p:
		return StreamResolution720p
	default:
		return StreamResolutionAuto
	}
}

// normalizeUserStatus приводит значение статуса к одному из допустимых:
// "online", "afk", "dnd". Неизвестные значения становятся "online".
func normalizeUserStatus(status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case UserStatusAFK:
		return UserStatusAFK
	case UserStatusDND:
		return UserStatusDND
	default:
		return UserStatusOnline
	}
}

// userStatusText возвращает подпись статуса для интерфейса.
func userStatusText(status string) string {
	switch normalizeUserStatus(status) {
	case UserStatusAFK:
		return "Отошёл"
	case UserStatusDND:
		return "Не беспокоить"
	default:
		return "В сети"
	}
}

// configPath возвращает путь к config.json рядом с exe.
func configPath() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "config.json")
	}
	if wd, err := os.Getwd(); err == nil {
		return filepath.Join(wd, "config.json")
	}
	return "config.json"
}

// MarshalJSON сохраняет значение StreamCaptureWindowAudio даже при false,
// несмотря на omitempty, чтобы снятая галочка не сбрасывалась в true после
// перезапуска приложения.
func (c Config) MarshalJSON() ([]byte, error) {
	type configAlias Config
	aux := struct {
		*configAlias
		StreamCaptureWindowAudio bool `json:"stream_capture_window_audio"`
	}{
		configAlias:              (*configAlias)(&c),
		StreamCaptureWindowAudio: c.StreamCaptureWindowAudio,
	}
	return json.Marshal(aux)
}

// normalizeConfig исправляет пустые/некорректные значения после загрузки.
func normalizeConfig(c *Config) {
	def := DefaultConfig()

	if strings.TrimSpace(c.MumbleAddr) == "" {
		c.MumbleAddr = def.MumbleAddr
	}
	if strings.TrimSpace(c.MediaMTXIP) == "" {
		c.MediaMTXIP = def.MediaMTXIP
	}
	if strings.TrimSpace(c.Nickname) == "" {
		c.Nickname = def.Nickname
	}

	if c.StreamFPS == 0 {
		c.StreamFPS = def.StreamFPS
	}
	if c.StreamFPS < 5 {
		c.StreamFPS = 5
	}
	if c.StreamFPS > 60 {
		c.StreamFPS = 60
	}

	if c.StreamBitrate == 0 {
		c.StreamBitrate = def.StreamBitrate
	}
	if c.StreamBitrate < 500 {
		c.StreamBitrate = 500
	}
	if c.StreamBitrate > 10000 {
		c.StreamBitrate = 10000
	}

	if !isSupportedEncoder(c.StreamEncoder) {
		c.StreamEncoder = def.StreamEncoder
	}
	c.StreamPlayer = normalizeStreamPlayer(c.StreamPlayer)
	c.StreamResolution = normalizeStreamResolution(c.StreamResolution)
	c.StreamSource = strings.TrimSpace(c.StreamSource)
	if c.StreamSource == "" {
		c.StreamSource = def.StreamSource
	} else if c.StreamSource != StreamSourceDesktop &&
		!strings.HasPrefix(c.StreamSource, StreamSourceMonitorPref) &&
		!strings.HasPrefix(c.StreamSource, StreamSourceWindowPref) {
		c.StreamSource = def.StreamSource
	}
	c.StreamAudioDevice = strings.TrimSpace(c.StreamAudioDevice)
	c.AudioStreamDevice = strings.TrimSpace(c.AudioStreamDevice)
	c.StreamWindowGeometry = strings.TrimSpace(c.StreamWindowGeometry)
	if c.StreamBufferSec == 0 {
		c.StreamBufferSec = def.StreamBufferSec
	}
	if c.StreamBufferSec < 0 {
		c.StreamBufferSec = 0
	}
	if c.StreamBufferSec > maxStreamBufferSec {
		c.StreamBufferSec = maxStreamBufferSec
	}

	if c.DownloadLimitKBps < 0 {
		c.DownloadLimitKBps = 0
	}
	if c.UploadLimitKBps < 0 {
		c.UploadLimitKBps = 0
	}
	if c.TorrentMaxDownloadKBps < 0 {
		c.TorrentMaxDownloadKBps = 0
	}
	if c.TorrentMaxDownloadKBps > 10_000_000 {
		c.TorrentMaxDownloadKBps = 10_000_000
	}
	if c.P2PFixedPort < 0 || c.P2PFixedPort > 65535 {
		c.P2PFixedPort = 0
	}

	// Серверы: при первом запуске (или миграции старого config.json)
	// создаём запись из текущих MumbleAddr/MediaMTXIP.
	if len(c.Servers) == 0 {
		c.Servers = []ServerEntry{{
			ID:             "default",
			Name:           "Mumble",
			MumbleAddr:     c.MumbleAddr,
			MediaMTXIP:     c.MediaMTXIP,
			FileServerPort: 8443,
		}}
	}
	usedIDs := make(map[string]bool, len(c.Servers))
	for i := range c.Servers {
		s := &c.Servers[i]
		s.ID = strings.TrimSpace(s.ID)
		if s.ID == "" || usedIDs[s.ID] {
			base := "srv-" + strconv.Itoa(i+1)
			id := base
			for n := 2; usedIDs[id]; n++ {
				id = base + "-" + strconv.Itoa(n)
			}
			s.ID = id
		}
		usedIDs[s.ID] = true
		s.Name = strings.TrimSpace(s.Name)
		if s.Name == "" {
			s.Name = "Сервер " + strconv.Itoa(i+1)
		}
		s.MumbleAddr = strings.TrimSpace(s.MumbleAddr)
		if s.MumbleAddr == "" {
			s.MumbleAddr = def.MumbleAddr
		}
		s.MediaMTXIP = strings.TrimSpace(s.MediaMTXIP)
		if s.MediaMTXIP == "" {
			s.MediaMTXIP = def.MediaMTXIP
		}
		s.MediaMTXAuth = strings.TrimSpace(s.MediaMTXAuth)
		if s.FileServerPort == 0 || s.FileServerPort < 1 || s.FileServerPort > 65535 {
			s.FileServerPort = 8443
		}
		s.FileServerToken = strings.TrimSpace(s.FileServerToken)
		s.InviteCode = strings.TrimSpace(s.InviteCode)
		s.MumblePass = strings.TrimSpace(s.MumblePass)
	}
	c.ActiveServerID = strings.TrimSpace(c.ActiveServerID)
	activeIdx := -1
	for i := range c.Servers {
		if c.Servers[i].ID == c.ActiveServerID {
			activeIdx = i
			break
		}
	}
	if activeIdx < 0 {
		activeIdx = 0
		c.ActiveServerID = c.Servers[0].ID
	}
	// Верхнеуровневые поля всегда отражают активный сервер.
	c.MumbleAddr = c.Servers[activeIdx].MumbleAddr
	c.MediaMTXIP = c.Servers[activeIdx].MediaMTXIP

	if c.MasterOutputVolume < 0 {
		c.MasterOutputVolume = 0
	}
	if c.MasterOutputVolume > 200 {
		c.MasterOutputVolume = 200
	}
	if c.OutputBufferMs == 0 {
		c.OutputBufferMs = def.OutputBufferMs
	}
	if c.OutputBufferMs < 10 {
		c.OutputBufferMs = 10
	}
	if c.OutputBufferMs > 150 {
		c.OutputBufferMs = 150
	}
	if c.JitterBufferMs == 0 {
		c.JitterBufferMs = def.JitterBufferMs
	}
	if c.JitterBufferMs < minJitterBufferMs {
		c.JitterBufferMs = minJitterBufferMs
	}
	if c.JitterBufferMs > maxJitterBufferMs {
		c.JitterBufferMs = maxJitterBufferMs
	}

	if c.AudioBitrateKbps == 0 {
		c.AudioBitrateKbps = def.AudioBitrateKbps
	}
	if c.AudioBitrateKbps < 16 {
		c.AudioBitrateKbps = 16
	}
	if c.AudioBitrateKbps > 96 {
		c.AudioBitrateKbps = 96
	}
	c.AudioPacketMs = normalizeAudioPacketMs(c.AudioPacketMs)

	c.UserStatus = normalizeUserStatus(c.UserStatus)
	c.VideoWatchMode = normalizeVideoWatchMode(c.VideoWatchMode)

	switch c.VoiceMode {
	case VoiceModeVAD, VoiceModeAlways:
	default:
		c.VoiceMode = def.VoiceMode
	}
	c.VADSilenceDB = clampFloat(c.VADSilenceDB, micDBFloor, micDBCeil)
	c.VADSpeechDB = clampFloat(c.VADSpeechDB, micDBFloor, micDBCeil)
	c.VADHoldSec = clampFloat(c.VADHoldSec, 0, 2)

	if c.UserVolumes == nil {
		c.UserVolumes = map[string]int{}
	}
	for nick, vol := range c.UserVolumes {
		if vol < 0 {
			vol = 0
		}
		if vol > 200 {
			vol = 200
		}
		if vol == 100 {
			delete(c.UserVolumes, nick)
		} else {
			c.UserVolumes[nick] = vol
		}
	}

	if c.UserMuted == nil {
		c.UserMuted = map[string]bool{}
	}
	for nick, muted := range c.UserMuted {
		if !muted {
			delete(c.UserMuted, nick)
		}
	}

	if c.WinWidth < 400 {
		c.WinWidth = def.WinWidth
	}
	if c.WinHeight < 400 {
		c.WinHeight = def.WinHeight
	}

	if c.SidebarOffset < 0.12 || c.SidebarOffset > 0.60 {
		c.SidebarOffset = def.SidebarOffset
	}
	if c.UserPanelOffset < 0.50 || c.UserPanelOffset > 0.92 {
		c.UserPanelOffset = def.UserPanelOffset
	}
	if c.ChatSplitOffset < 0.35 || c.ChatSplitOffset > 0.85 {
		c.ChatSplitOffset = def.ChatSplitOffset
	}
	if c.SettingsWinW < 400 {
		c.SettingsWinW = def.SettingsWinW
	}
	if c.SettingsWinH < 300 {
		c.SettingsWinH = def.SettingsWinH
	}
	if c.ServerWinW < 480 {
		c.ServerWinW = def.ServerWinW
	}
	if c.ServerWinH < 320 {
		c.ServerWinH = def.ServerWinH
	}
	if c.FileDialogW < fileDialogMinW || c.FileDialogH < fileDialogMinH {
		c.FileDialogW = 0
		c.FileDialogH = 0
	}
}

// LoadConfig читает config.json рядом с exe. При ошибке возвращает настройки по умолчанию.
func LoadConfig() *Config {
	c := DefaultConfig()
	data, err := os.ReadFile(configPath())
	if err != nil {
		return c
	}
	loaded := *c
	if err := json.Unmarshal(data, &loaded); err != nil {
		return DefaultConfig()
	}
	if loaded.UserVolumes == nil {
		loaded.UserVolumes = map[string]int{}
	}
	if loaded.UserMuted == nil {
		loaded.UserMuted = map[string]bool{}
	}
	if loaded.Servers == nil {
		loaded.Servers = []ServerEntry{}
	}
	normalizeConfig(&loaded)
	return &loaded
}

// SaveConfig сохраняет настройки в config.json рядом с exe.
func SaveConfig(c *Config) error {
	if c == nil {
		return nil
	}
	normalizeConfig(c)
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}

	path := configPath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		if err := os.Rename(tmp, path); err == nil {
			return nil
		}
		_ = os.Remove(tmp)
	}
	// Резервный вариант — прямая запись (например, если rename не удался).
	return os.WriteFile(path, data, 0o644)
}
