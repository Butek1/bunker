package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"layeh.com/gumble/gumble"
	"layeh.com/gumble/gumbleutil"
	_ "layeh.com/gumble/opus"
)

// RosterUser — снимок состояния пользователя для UI и микшера.
// Снимок неизменяемый: при каждом событии создаётся новый.
type RosterUser struct {
	Session        uint32
	Name           string
	ChannelID      uint32
	Comment        string
	StreamingVideo bool   // активен видеострим (экран)
	StreamingAudio bool   // активен отдельный аудиострим
	Status         string // "online", "afk", "dnd"
	SelfMuted      bool
	Muted          bool
	Deafened       bool
	IsSelf         bool

	commentHash []byte
}

// RosterChannel — комната (канал Mumble) и её участники.
type RosterChannel struct {
	ID        uint32
	Name      string
	Temporary bool
	Users     []RosterUser
}

// Roster — потокобезопасный снимок дерева комнат и пользователей.
type Roster struct {
	SelfSession uint32
	Channels    []RosterChannel
	RootUsers   []RosterUser
	Users       map[uint32]RosterUser
}

// ChatMessage — сообщение текстового чата Mumble.
// Kind: "text" — обычный текст, "file" — карточка файла/видео/аудио.
type ChatMessage struct {
	ID        string
	ChannelID uint32 // 0 — корневое лобби «В сети»
	Sender    string // ник отправителя; "Сервер" если e.Sender == nil
	Kind      string // "text" по умолчанию, "file" — вложение
	Text      string // текст сообщения, очищенный от HTML-тегов
	Time      time.Time
	IsSelf    bool
	// Synced — клиентский признак: сообщение подтверждено серверной историей.
	// Не передаётся на сервер и не сериализуется в JSON.
	Synced bool `json:"-"`

	// Поля файлового вложения (Kind == "file").
	FileID   string
	FileKind string // "video" | "image" | "audio" | "file"
	FileSize int64
	FileName string
}

// MumbleCallbacks — обработчики событий Mumble. Вызываются из фоновых горутин!
type MumbleCallbacks struct {
	// OnConnectionChange: connected=true при успешном входе; connected=false при выходе/ошибке,
	// reason непустой для ошибок и неожиданных обрывов.
	OnConnectionChange func(connected bool, reason string)
	// OnRosterChange вызывается при любом изменении состава каналов/пользователей.
	OnRosterChange func()
	// OnStatusMessage вызывается при событиях комнат: успешное создание,
	// отказ сервера (PermissionDenied) и т.п. Вызывается из фоновых горутин.
	OnStatusMessage func(text string, isError bool)
	// OnChatMessage вызывается при получении текстового сообщения чата.
	// Вызывается из фоновой горутины gumble.
	OnChatMessage func(msg ChatMessage)
	// OnChannelCreated вызывается после создания канала на сервере Mumble.
	// password непустой, если канал создан защищённым паролем.
	OnChannelCreated func(channelID uint32, name, password string)
	// OnSpeakingChange вызывается только при смене состояния «говорит/молчит»
	// для конкретной сессии (false->true и true->false). Вызывается из фоновой горутины.
	OnSpeakingChange func(session uint32, speaking bool)
}

const (
	// speakingTimeout — сколько держится индикатор речи после последнего
	// ненулевого голосового пакета или кадра захвата микрофона.
	speakingTimeout = 250 * time.Millisecond
	// speakingPollInterval — период лёгкой проверки устаревания индикаторов
	// речи; монитор работает только при активном подключении к Mumble.
	speakingPollInterval = 100 * time.Millisecond
)

// outgoingPipe — буфер между аудиопотоком захвата и gumble.AudioOutgoing().
// Захват никогда не блокируется: при переполнении буфера кадры отбрасываются.
type outgoingPipe struct {
	queue  chan gumble.AudioBuffer
	stop   chan struct{}
	done   chan struct{}
	once   sync.Once
	closed atomic.Bool
}

func newOutgoingPipe(c *gumble.Client) *outgoingPipe {
	p := &outgoingPipe{
		queue: make(chan gumble.AudioBuffer, 32),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
	sink := c.AudioOutgoing()
	go func() {
		defer close(p.done)
		defer close(sink) // закрытие sink завершает поток gumble и сбрасывает состояние Opus-кодера
		for {
			select {
			case <-p.stop:
				return
			case buf := <-p.queue:
				select {
				case sink <- buf:
				case <-p.stop:
					return
				}
			}
		}
	}()
	return p
}

// Send неблокирующе ставит буфер в очередь отправки.
// Возвращает true, если кадр принят очередью (буфер теперь удерживается gumble).
func (p *outgoingPipe) Send(buf gumble.AudioBuffer) bool {
	if p == nil || len(buf) == 0 || p.closed.Load() {
		return false
	}
	select {
	case <-p.stop:
		return false
	default:
	}
	select {
	case <-p.stop:
		return false
	case p.queue <- buf:
		return true
	default:
	}
	// Очередь переполнена: отбрасываем самый старый кадр, чтобы не копить
	// устаревший звук и задержку, и кладём свежий кадр.
	select {
	case <-p.queue:
	default:
	}
	select {
	case <-p.stop:
		return false
	case p.queue <- buf:
		return true
	default:
		return false
	}
}

// Close останавливает горутину-отправитель и закрывает канал gumble.AudioOutgoing().
func (p *outgoingPipe) Close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		p.closed.Store(true)
		close(p.stop)
		<-p.done
	})
}

// mumbleAudioListener принимает входящие аудиопотоки gumble.
// Для каждого пользователя запускается горутина чтения gumble.AudioBuffer.
type mumbleAudioListener struct {
	mc   *MumbleClient
	stop chan struct{}
	once sync.Once
}

func (l *mumbleAudioListener) Stop() {
	if l == nil {
		return
	}
	l.once.Do(func() { close(l.stop) })
}

// OnAudioStream вызывается gumble при старте потока от пользователя.
func (l *mumbleAudioListener) OnAudioStream(e *gumble.AudioStreamEvent) {
	if e == nil || e.C == nil || e.User == nil || l.mc == nil {
		return
	}
	session := e.User.Session
	mc := l.mc
	audio := mc.audio
	go func() {
		for {
			select {
			case pkt, ok := <-e.C:
				if !ok {
					return
				}
				if audio != nil && pkt != nil && len(pkt.AudioBuffer) > 0 {
					if audioPacketHasSignal(pkt.AudioBuffer) {
						mc.MarkSpeaking(session)
					}
					audio.AddIncoming(session, pkt.AudioBuffer)
				}
			case <-l.stop:
				// Соединение закрывается. Канал потока буферизован и отправка
				// в него неблокирующая, поэтому досушивать его не нужно:
				// выходим сразу и освобождаем горутину/буферы.
				return
			}
		}
	}()
}

// MumbleClient — обёртка над gumble-клиентом: подключение, комнаты, статус стрима,
// входящий и исходящий звук.
type MumbleClient struct {
	audio *AudioEngine

	mu         sync.Mutex
	client     *gumble.Client
	connecting bool
	connected  bool

	// Собственный комментарий профиля: статус и независимые флаги
	// видео-/аудиотрансляции. commentMu сериализует отправку SetComment,
	// чтобы последний комментарий всегда отражал актуальное состояние.
	statusMu       sync.Mutex
	status         string // "online", "afk", "dnd"
	streamingVideo bool
	streamingAudio bool
	commentMu      sync.Mutex

	outMu    sync.Mutex
	outgoing *outgoingPipe

	// Оптимизация голосовой связи для мобильного/нестабильного интернета.
	voiceMu            sync.Mutex
	audioBitrateKbps   int  // целевой битрейт Opus (16..96)
	audioPacketMs      int  // длительность исходящего пакета (10/20/40 мс)
	forceTCPAudio      bool // голос только поверх TLS/TCP
	serverMaxBandwidth int  // MaxBandwidth сервера в бит/с; 0 = неизвестно

	// Индикаторы речи участников (по session Mumble). Карты создаются
	// лениво и очищаются при отключении; монитор устаревания работает
	// только пока клиент подключён.
	speakMu      sync.Mutex
	lastSpoke    map[uint32]time.Time
	speaking     map[uint32]bool
	speakingStop chan struct{}

	stateMu             sync.RWMutex
	roster              *Roster
	selfSession         uint32
	selfChannel         uint32
	pendingJoin         string
	pendingSince        time.Time
	pendingTemporary    bool // создаваемая комната временная (для текста ошибки PermissionDenied)
	pendingJoinPassword string
	commentRequested    map[uint32]string

	tokensMu sync.Mutex
	tokens   []string

	// Последний канал, в который успешно входил пользователь.
	// Переживает сетевой обрыв и авто-переподключение; сбрасывается только
	// при явном отключении или ручном выходе в корневой канал.
	lastChannelID   uint32
	lastChannelName string

	callbacks MumbleCallbacks
}

// NewMumbleClient создаёт клиент Mumble, связанный с аудиодвижком.
func NewMumbleClient(audio *AudioEngine) *MumbleClient {
	return &MumbleClient{
		audio:            audio,
		status:           UserStatusOnline,
		audioBitrateKbps: 40,
		audioPacketMs:    20,
		commentRequested: make(map[uint32]string),
	}
}

// effectiveAudioBitrateKbps вычисляет эффективный битрейт Opus с учётом
// серверного ограничения MaxBandwidth (бит/с). 0 — ограничение неизвестно.
func effectiveAudioBitrateKbps(configuredKbps, maxBandwidthBps int) int {
	kbps := clampInt(configuredKbps, 16, 96)
	if maxBandwidthBps > 0 {
		if limit := maxBandwidthBps / 1000; limit < kbps {
			kbps = limit
		}
	}
	if kbps < 6 {
		kbps = 6
	}
	if kbps > 96 {
		kbps = 96
	}
	return kbps
}

// audioEncodingLocked возвращает битрейт (бит/с), максимальный размер
// полезной нагрузки Opus-пакета и длительность пакета (мс).
func (m *MumbleClient) audioEncodingLocked() (bitrateBps, dataBytes, packetMs int) {
	kbps := effectiveAudioBitrateKbps(m.audioBitrateKbps, m.serverMaxBandwidth)
	packetMs = normalizeAudioPacketMs(m.audioPacketMs)
	bitrateBps = kbps * 1000
	dataBytes = kbps * packetMs / 8
	if dataBytes < 1 {
		dataBytes = 1
	}
	return bitrateBps, dataBytes, packetMs
}

// SetAudioBitrate задаёт целевой битрейт Opus (16..96 кбит/с). При активном
// подключении применяется сразу, с учётом серверного MaxBandwidth.
func (m *MumbleClient) SetAudioBitrate(kbps int) {
	if m == nil {
		return
	}
	kbps = clampInt(kbps, 16, 96)
	m.voiceMu.Lock()
	changed := m.audioBitrateKbps != kbps
	m.audioBitrateKbps = kbps
	m.voiceMu.Unlock()
	if changed {
		m.applyAudioEncoding()
	}
}

// SetAudioPacketMs задаёт длительность исходящего аудиопакета (10/20/40 мс).
// На лету обновляет параметры gumble; длительность захвата выставляет
// AudioEngine.SetPacketDurationMs.
func (m *MumbleClient) SetAudioPacketMs(ms int) {
	if m == nil {
		return
	}
	ms = normalizeAudioPacketMs(ms)
	m.voiceMu.Lock()
	changed := m.audioPacketMs != ms
	m.audioPacketMs = ms
	m.voiceMu.Unlock()
	if changed {
		m.applyAudioEncoding()
	}
}

// SetForceTCPAudio включает принудительный TCP/TLS для голоса. В текущем
// gumble-форке голос и так идёт только через TLS/TCP, поэтому настройка
// применяется при следующем подключении (без разрыва активной сессии).
func (m *MumbleClient) SetForceTCPAudio(enabled bool) {
	if m == nil {
		return
	}
	m.voiceMu.Lock()
	m.forceTCPAudio = enabled
	m.voiceMu.Unlock()
}

// ForceTCPAudio сообщает, включён ли принудительный TCP/TLS для голоса.
func (m *MumbleClient) ForceTCPAudio() bool {
	if m == nil {
		return false
	}
	m.voiceMu.Lock()
	defer m.voiceMu.Unlock()
	return m.forceTCPAudio
}

// applyAudioEncoding применяет битрейт, размер Opus-пакета и интервал к
// активному gumble-клиенту (в том числе на лету, без переподключения).
func (m *MumbleClient) applyAudioEncoding() {
	if m == nil {
		return
	}
	m.voiceMu.Lock()
	bitrateBps, dataBytes, packetMs := m.audioEncodingLocked()
	m.voiceMu.Unlock()

	m.mu.Lock()
	c := m.client
	connected := m.connected
	m.mu.Unlock()
	if !connected || c == nil {
		return
	}
	c.Do(func() {
		if c.Config != nil {
			c.Config.SetAudioInterval(time.Duration(packetMs) * time.Millisecond)
			c.Config.SetAudioDataBytes(dataBytes)
		}
		if enc := c.AudioEncoder; enc != nil {
			if setter, ok := enc.(interface{ SetBitrate(int) }); ok {
				setter.SetBitrate(bitrateBps)
			}
		}
	})
}

// SetCallbacks задаёт обработчики событий. Вызывать до Connect().
func (m *MumbleClient) SetCallbacks(cb MumbleCallbacks) {
	m.callbacks = cb
}

// audioPacketHasSignal сообщает, содержит ли декодированный пакет ненулевые
// сэмплы (цифровая тишина не должна подсвечивать говорящего).
func audioPacketHasSignal(samples []int16) bool {
	for _, s := range samples {
		if s != 0 {
			return true
		}
	}
	return false
}

// MarkSpeaking отмечает голосовую активность участника по session.
// При переходе «молчит -> говорит» вызывает OnSpeakingChange.
func (m *MumbleClient) MarkSpeaking(session uint32) {
	if m == nil {
		return
	}
	m.speakMu.Lock()
	if m.lastSpoke == nil {
		m.lastSpoke = make(map[uint32]time.Time)
	}
	if m.speaking == nil {
		m.speaking = make(map[uint32]bool)
	}
	m.lastSpoke[session] = time.Now()
	if m.speaking[session] {
		m.speakMu.Unlock()
		return
	}
	m.speaking[session] = true
	cb := m.callbacks.OnSpeakingChange
	m.speakMu.Unlock()
	if cb != nil {
		cb(session, true)
	}
}

// MarkSelfSpeaking отмечает передачу собственного микрофона для сессии
// текущего пользователя. Вызывается из аудиопотока захвата.
func (m *MumbleClient) MarkSelfSpeaking() {
	if m == nil {
		return
	}
	m.stateMu.RLock()
	self := m.selfSession
	m.stateMu.RUnlock()
	if self != 0 {
		m.MarkSpeaking(self)
	}
}

// IsSpeaking сообщает, говорил ли участник в течение последних 250 мс.
func (m *MumbleClient) IsSpeaking(session uint32) bool {
	if m == nil {
		return false
	}
	m.speakMu.Lock()
	last, ok := m.lastSpoke[session]
	m.speakMu.Unlock()
	return ok && time.Since(last) < speakingTimeout
}

// startSpeakingMonitor запускает проверку устаревания индикаторов речи.
// Работает только при активном подключении (останавливается в handleDisconnect).
func (m *MumbleClient) startSpeakingMonitor() {
	m.speakMu.Lock()
	if m.speakingStop != nil {
		close(m.speakingStop)
	}
	m.lastSpoke = make(map[uint32]time.Time)
	m.speaking = make(map[uint32]bool)
	stop := make(chan struct{})
	m.speakingStop = stop
	m.speakMu.Unlock()
	go m.speakingLoop(stop)
}

func (m *MumbleClient) stopSpeakingMonitor() {
	m.speakMu.Lock()
	if m.speakingStop != nil {
		close(m.speakingStop)
		m.speakingStop = nil
	}
	m.lastSpoke = nil
	m.speaking = nil
	m.speakMu.Unlock()
}

func (m *MumbleClient) speakingLoop(stop <-chan struct{}) {
	ticker := time.NewTicker(speakingPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			m.expireSpeaking(now)
		}
	}
}

// expireSpeaking снимает индикатор речи с участников, у которых истекло
// 250 мс с последней голосовой активности, и уведомляет UI о переходе.
func (m *MumbleClient) expireSpeaking(now time.Time) {
	var expiredBuf [8]uint32
	expired := expiredBuf[:0]
	m.speakMu.Lock()
	for session := range m.speaking {
		last, ok := m.lastSpoke[session]
		if ok && now.Sub(last) < speakingTimeout {
			continue
		}
		delete(m.speaking, session)
		delete(m.lastSpoke, session)
		expired = append(expired, session)
	}
	cb := m.callbacks.OnSpeakingChange
	m.speakMu.Unlock()
	if cb != nil {
		for _, session := range expired {
			cb(session, false)
		}
	}
}

func (m *MumbleClient) tokensSnapshot() []string {
	m.tokensMu.Lock()
	defer m.tokensMu.Unlock()
	if len(m.tokens) == 0 {
		return nil
	}
	out := make([]string, len(m.tokens))
	copy(out, m.tokens)
	return out
}

// AddAccessToken добавляет Access Token (пароль защищённого канала) в сессию
// Mumble и запоминает его для следующих подключений.
func (m *MumbleClient) AddAccessToken(token string) {
	if m == nil {
		return
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return
	}
	m.tokensMu.Lock()
	for _, t := range m.tokens {
		if t == token {
			m.tokensMu.Unlock()
			return
		}
	}
	m.tokens = append(m.tokens, token)
	list := append([]string(nil), m.tokens...)
	m.tokensMu.Unlock()

	m.mu.Lock()
	c := m.client
	ok := m.connected
	m.mu.Unlock()
	if !ok || c == nil {
		return
	}
	c.Do(func() {
		if c.Config != nil {
			c.Config.Tokens = gumble.AccessTokens(list)
		}
		c.Send(gumble.AccessTokens(list))
	})
}

// buildProtectedChannelACL создаёт ACL защищённого канала: вход запрещён
// группе all и разрешён группе #<пароль> (владельцам Access Token).
func buildProtectedChannelACL(ch *gumble.Channel, password string) *gumble.ACL {
	if ch == nil {
		return nil
	}
	token := strings.TrimSpace(password)
	if token == "" {
		return nil
	}
	return &gumble.ACL{
		Channel:  ch,
		Inherits: true,
		Rules: []*gumble.ACLRule{
			{
				AppliesCurrent: true,
				Group:          &gumble.ACLGroup{Name: gumble.ACLGroupEveryone},
				Denied:         gumble.PermissionEnter,
			},
			{
				AppliesCurrent: true,
				Group:          &gumble.ACLGroup{Name: "#" + token},
				Granted:        gumble.PermissionEnter,
			},
		},
	}
}

func (m *MumbleClient) notifyConnection(connected bool, reason string) {
	if cb := m.callbacks.OnConnectionChange; cb != nil {
		cb(connected, reason)
	}
}

func (m *MumbleClient) notifyStatus(text string, isError bool) {
	if cb := m.callbacks.OnStatusMessage; cb != nil && text != "" {
		cb(text, isError)
	}
}

var chatMsgSeq atomic.Uint64

// nextChatMessageID возвращает уникальный идентификатор сообщения чата.
func nextChatMessageID() string {
	return fmt.Sprintf("%d-%d", time.Now().UnixNano(), chatMsgSeq.Add(1))
}

// chatMessageMaxLen — максимальная длина текста сообщения чата (защита памяти).
const chatMessageMaxLen = 4000

var (
	chatHTMLBreakRe = regexp.MustCompile(`(?i)<br\s*/?>`)
	chatHTMLParaRe  = regexp.MustCompile(`(?i)</?p(?:\s[^>]*)?>`)
	chatHTMLTagRe   = regexp.MustCompile(`<[^>]*>`)
)

// cleanChatHTML очищает текст сообщения Mumble от HTML-разметки:
// <p>, </p>, <br>, <br/> заменяются на перенос строки, остальные теги удаляются,
// HTML-сущности декодируются, длина ограничивается chatMessageMaxLen символами.
func cleanChatHTML(s string) string {
	if s == "" {
		return ""
	}
	s = chatHTMLBreakRe.ReplaceAllString(s, "\n")
	s = chatHTMLParaRe.ReplaceAllString(s, "\n")
	s = chatHTMLTagRe.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\u00a0", " ")

	lines := strings.Split(s, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	s = strings.TrimSpace(strings.Join(lines, "\n"))

	if runes := []rune(s); len(runes) > chatMessageMaxLen {
		s = string(runes[:chatMessageMaxLen])
	}
	return s
}

// IsConnected сообщает, есть ли активное подключение к Mumble.
func (m *MumbleClient) IsConnected() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.connected
}

// Connect подключается к серверу Mumble через gumble.DialWithDialer с InsecureSkipVerify.
// mumblePass — необязательный пароль сервера (serverpassword из murmur.ini).
// Блокирующая функция: вызывайте из отдельной горутины.
func (m *MumbleClient) Connect(addr, nick, mumblePass string) error {
	addr = strings.TrimSpace(addr)
	nick = strings.TrimSpace(nick)
	mumblePass = strings.TrimSpace(mumblePass)
	if addr == "" {
		err := errors.New("не указан адрес сервера Mumble")
		m.notifyConnection(false, err.Error())
		return err
	}
	if nick == "" {
		err := errors.New("не указан ник")
		m.notifyConnection(false, err.Error())
		return err
	}

	m.mu.Lock()
	if m.connected || m.connecting {
		m.mu.Unlock()
		m.notifyConnection(false, "уже подключено или идёт подключение")
		return errors.New("уже подключено или идёт подключение")
	}
	m.connecting = true
	m.mu.Unlock()

	al := &mumbleAudioListener{mc: m, stop: make(chan struct{})}

	m.voiceMu.Lock()
	m.serverMaxBandwidth = 0
	_, dataBytes, packetMs := m.audioEncodingLocked()
	forceTCP := m.forceTCPAudio
	m.voiceMu.Unlock()

	cfg := gumble.NewConfig()
	cfg.Username = nick
	cfg.AudioInterval = time.Duration(packetMs) * time.Millisecond
	cfg.AudioDataBytes = dataBytes
	cfg.ForceTCP = forceTCP
	if mumblePass != "" {
		cfg.Password = mumblePass
	}
	if tokens := m.tokensSnapshot(); len(tokens) > 0 {
		cfg.Tokens = gumble.AccessTokens(tokens)
	}
	// Указываем протокол Mumble 1.4.0 (major<<16 | minor<<8 | patch), иначе
	// gumble представляется как 1.3.0 и Murmur присылает в чат предупреждение
	// о неподдерживаемом ChannelListener.
	cfg.Version = 1<<16 | 4<<8 | 0
	cfg.AttachAudio(al)
	cfg.Attach(gumbleutil.Listener{
		Connect: func(e *gumble.ConnectEvent) {
			m.handleConnect(e)
		},
		Disconnect: func(e *gumble.DisconnectEvent) {
			m.handleDisconnect(e, al)
		},
		UserChange: func(e *gumble.UserChangeEvent) {
			m.handleUserChange(e)
		},
		ChannelChange: func(e *gumble.ChannelChangeEvent) {
			m.handleChannelChange(e)
		},
		PermissionDenied: func(e *gumble.PermissionDeniedEvent) {
			m.handlePermissionDenied(e)
		},
		TextMessage: func(e *gumble.TextMessageEvent) {
			m.handleTextMessage(e)
		},
		ServerConfig: func(e *gumble.ServerConfigEvent) {
			m.handleServerConfig(e)
		},
	})

	// Клиентский сертификат: многие серверы (в т.ч. Murmur с изменённым ACL)
	// отклоняют создание каналов от клиентов без сертификата (MissingCertificate).
	tlsConfig := &tls.Config{InsecureSkipVerify: true}
	if cert, certErr := loadOrCreateClientCert(); certErr == nil {
		tlsConfig.Certificates = []tls.Certificate{cert}
	}

	dialer := &net.Dialer{Timeout: 8 * time.Second}
	_, err := gumble.DialWithDialer(dialer, addr, cfg, tlsConfig)
	if err != nil {
		al.Stop()
		m.mu.Lock()
		m.connecting = false
		m.mu.Unlock()
		reason := fmt.Sprintf("Не удалось подключиться к %s: %v", addr, err)
		m.notifyConnection(false, reason)
		return err
	}

	m.mu.Lock()
	m.connecting = false
	m.mu.Unlock()
	return nil
}

// Disconnect инициирует отключение от сервера. Возвращает false, если подключения не было.
// Событие Disconnect придёт асинхронно (handleDisconnect).
func (m *MumbleClient) Disconnect() bool {
	m.mu.Lock()
	c := m.client
	m.mu.Unlock()
	if c == nil {
		return false
	}
	// Явное отключение пользователем сбрасывает запомненный канал:
	// при следующем подключении возвращаться в него не нужно.
	m.clearLastChannel()
	_ = c.Disconnect()
	return true
}

// clearLastChannel очищает запомненный последний канал пользователя.
func (m *MumbleClient) clearLastChannel() {
	m.stateMu.Lock()
	m.lastChannelID = 0
	m.lastChannelName = ""
	m.stateMu.Unlock()
}

// CanTransmit сообщает, можно ли отправлять звук:
// клиент подключён и пользователь находится НЕ в корневом канале.
func (m *MumbleClient) CanTransmit() bool {
	m.mu.Lock()
	ok := m.connected && m.client != nil
	m.mu.Unlock()
	if !ok {
		return false
	}
	m.stateMu.RLock()
	ch := m.selfChannel
	m.stateMu.RUnlock()
	return ch != 0
}

// SendAudio отправляет буфер PCM (48000 Hz, mono, int16) в client.AudioOutgoing().
// Неблокирующая; при отсутствии активного канала отправки кадр отбрасывается.
// Возвращает true, если кадр принят к отправке.
func (m *MumbleClient) SendAudio(buf gumble.AudioBuffer) bool {
	m.outMu.Lock()
	p := m.outgoing
	m.outMu.Unlock()
	if p != nil {
		return p.Send(buf)
	}
	return false
}

// syncOutgoing открывает client.AudioOutgoing() при входе в комнату и закрывает при выходе.
func (m *MumbleClient) syncOutgoing() {
	m.mu.Lock()
	c := m.client
	connected := m.connected
	m.mu.Unlock()

	m.stateMu.RLock()
	inChannel := m.selfChannel != 0
	m.stateMu.RUnlock()

	m.outMu.Lock()
	defer m.outMu.Unlock()
	switch {
	case connected && c != nil && inChannel && m.outgoing == nil:
		m.outgoing = newOutgoingPipe(c)
	case (!connected || !inChannel) && m.outgoing != nil:
		m.outgoing.Close()
		m.outgoing = nil
	}
}

// pendingJoinTTL — сколько ждём от сервера событие создания заказанного канала.
const pendingJoinTTL = 20 * time.Second

// JoinOrCreateChannel переходит в канал с указанным именем.
// Если канала нет — создаёт канал в корне с указанным признаком temporary
// (Root.Add(name, temporary)) и после события ChannelChangeCreated
// автоматически переходит в него. Необязательный password задаёт пароль
// защищённого канала (Access Token = пароль, ACL для @all запрещает вход).
func (m *MumbleClient) JoinOrCreateChannel(name string, temporary bool, password ...string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("название комнаты не может быть пустым")
	}
	pass := ""
	if len(password) > 0 {
		pass = strings.TrimSpace(password[0])
	}
	if pass != "" {
		// Создателю/входящему сразу добавляем токен в сессию.
		m.AddAccessToken(pass)
	}

	m.mu.Lock()
	c := m.client
	ok := m.connected
	m.mu.Unlock()
	if !ok || c == nil {
		return errors.New("вы не подключены к серверу")
	}

	var (
		found      *gumble.Channel
		noRoot     bool
		createSent bool
	)

	c.Do(func() {
		// В gumble нет метода Root(): корневой канал всегда имеет ID 0.
		root := c.Channels[0]
		if root == nil {
			noRoot = true
			return
		}
		if ch := findChannelByName(root, name); ch != nil {
			found = ch
			return
		}
		// Канала нет — запоминаем, что создание инициировали мы сами,
		// и отправляем запрос на канал в корне с выбранным Temporary.
		m.stateMu.Lock()
		m.pendingJoin = name
		m.pendingSince = time.Now()
		m.pendingTemporary = temporary
		m.pendingJoinPassword = pass
		m.stateMu.Unlock()
		root.Add(name, temporary)
		createSent = true
	})

	if noRoot {
		return errors.New("на сервере не найден корневой канал")
	}
	if createSent {
		// Переход выполнит handleChannelChange при получении ChannelChangeCreated.
		return nil
	}
	if found == nil {
		return errors.New("не удалось перейти в комнату")
	}

	moved := false
	c.Do(func() {
		if c.Self == nil || c.Channels[found.ID] != found {
			return
		}
		if c.Self.Channel != found {
			c.Self.Move(found)
		}
		moved = true
	})
	if !moved {
		return errors.New("комната была удалена до перехода")
	}
	return nil
}

// LeaveChannel переводит пользователя обратно в корневой канал (Root).
func (m *MumbleClient) LeaveChannel() error {
	m.mu.Lock()
	c := m.client
	ok := m.connected
	m.mu.Unlock()
	if !ok || c == nil {
		return errors.New("вы не подключены к серверу")
	}

	atRoot := false
	c.Do(func() {
		if c.Self == nil || c.Self.Channel == nil || c.Self.Channel.IsRoot() {
			atRoot = true
			return
		}
		if root := c.Channels[0]; root != nil {
			c.Self.Move(root)
			atRoot = true
		}
	})
	if atRoot {
		// Ручной переход в корневой канал сбрасывает запомненный канал.
		m.clearLastChannel()
	}
	return nil
}

// SendChannelMessage отправляет текстовое сообщение в текущий канал
// пользователя (client.Self.Channel) через gumble.TextMessage.
func (m *MumbleClient) SendChannelMessage(text string) error {
	_, channelID, _, _ := m.SelfInfo()
	return m.SendChannelMessageTo(channelID, text)
}

// SendChannelMessageTo отправляет текстовое сообщение в указанный канал
// Mumble (channelID=0 — корневой канал), не меняя голосовой канал.
func (m *MumbleClient) SendChannelMessageTo(channelID uint32, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("пустое сообщение")
	}

	m.mu.Lock()
	c := m.client
	ok := m.connected
	m.mu.Unlock()
	if !ok || c == nil {
		return errors.New("вы не подключены к серверу")
	}

	sent := false
	c.Do(func() {
		if c.Self == nil {
			return
		}
		ch := c.Channels[channelID]
		if ch == nil {
			return
		}
		c.Send(&gumble.TextMessage{
			Channels: []*gumble.Channel{ch},
			Message:  html.EscapeString(text),
		})
		sent = true
	})
	if !sent {
		return errors.New("канал недоступен")
	}
	return nil
}

// selfComment формирует комментарий профиля: "[STATUS:ONLINE]" / "[STATUS:AFK]" /
// "[STATUS:DND]" и независимые флаги "[STREAM]" (видео) и "[STREAM:AUDIO]"
// (аудио). Старый маркер [STREAM] сохранён для совместимости с прежними
// клиентами Bunker.
func selfComment(status string, streamingVideo, streamingAudio bool) string {
	code := "ONLINE"
	switch normalizeUserStatus(status) {
	case UserStatusAFK:
		code = "AFK"
	case UserStatusDND:
		code = "DND"
	}
	comment := "[STATUS:" + code + "]"
	if streamingVideo {
		comment += " [STREAM]"
	}
	if streamingAudio {
		comment += " [STREAM:AUDIO]"
	}
	return comment
}

// streamFlagsFromComment извлекает независимые флаги видео- и аудиотрансляции
// из комментария Mumble. Старый [STREAM] без суффикса считается видеостримом.
func streamFlagsFromComment(comment string) (video, audio bool) {
	video = strings.Contains(comment, "[STREAM]") || strings.Contains(comment, "[STREAM:VIDEO]")
	audio = strings.Contains(comment, "[STREAM:AUDIO]")
	return video, audio
}

// statusFromComment извлекает пользовательский статус из комментария Mumble.
func statusFromComment(comment string) string {
	switch {
	case strings.Contains(comment, "[STATUS:DND]"):
		return UserStatusDND
	case strings.Contains(comment, "[STATUS:AFK]"):
		return UserStatusAFK
	default:
		return UserStatusOnline
	}
}

// syncSelfComment отправляет актуальный комментарий профиля (статус + стрим)
// через client.Self.SetComment. Если клиент не подключён — возвращает ошибку.
func (m *MumbleClient) syncSelfComment() error {
	m.mu.Lock()
	c := m.client
	ok := m.connected
	m.mu.Unlock()
	if !ok || c == nil {
		return errors.New("вы не подключены к серверу")
	}

	m.commentMu.Lock()
	defer m.commentMu.Unlock()

	m.statusMu.Lock()
	comment := selfComment(m.status, m.streamingVideo, m.streamingAudio)
	m.statusMu.Unlock()

	c.Do(func() {
		if c.Self != nil {
			c.Self.SetComment(comment)
		}
	})
	return nil
}

// SetStreamingStatus включает/выключает флаг видеострима "[STREAM]" в
// комментарии профиля (с сохранением статуса и флага аудиотрансляции).
func (m *MumbleClient) SetStreamingStatus(active bool) error {
	m.statusMu.Lock()
	m.streamingVideo = active
	m.statusMu.Unlock()
	return m.syncSelfComment()
}

// SetAudioStreamingStatus включает/выключает флаг аудиотрансляции
// "[STREAM:AUDIO]" в комментарии профиля.
func (m *MumbleClient) SetAudioStreamingStatus(active bool) error {
	m.statusMu.Lock()
	m.streamingAudio = active
	m.statusMu.Unlock()
	return m.syncSelfComment()
}

// SetStreamingStates атомарно применяет оба флага трансляции и отправляет
// актуальный комментарий профиля.
func (m *MumbleClient) SetStreamingStates(video, audio bool) error {
	m.statusMu.Lock()
	m.streamingVideo = video
	m.streamingAudio = audio
	m.statusMu.Unlock()
	return m.syncSelfComment()
}

// SetUserStatus устанавливает пользовательский статус ("online", "afk", "dnd")
// и отправляет обновлённый комментарий профиля.
func (m *MumbleClient) SetUserStatus(status string) error {
	status = normalizeUserStatus(status)
	m.statusMu.Lock()
	m.status = status
	m.statusMu.Unlock()
	return m.syncSelfComment()
}

// SelfInfo возвращает информацию о себе из текущего снимка.
func (m *MumbleClient) SelfInfo() (nick string, channelID uint32, channelName string, inChannel bool) {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	if m.roster == nil {
		return "", 0, "", false
	}
	u, ok := m.roster.Users[m.selfSession]
	if !ok {
		return "", 0, "", false
	}
	nick = u.Name
	channelID = u.ChannelID
	if channelID != 0 {
		for _, ch := range m.roster.Channels {
			if ch.ID == channelID {
				channelName = ch.Name
				break
			}
		}
	}
	return nick, channelID, channelName, channelID != 0
}

// CurrentRoster возвращает текущий неизменяемый снимок дерева.
func (m *MumbleClient) CurrentRoster() *Roster {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	if m.roster == nil {
		return emptyRoster()
	}
	return m.roster
}

// ResolveUser реализует UserResolver для микшера audio.go:
// возвращает ник и признак того, что пользователь находится в одной комнате с нами.
func (m *MumbleClient) ResolveUser(session uint32) (string, bool) {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	if m.roster == nil {
		return "", false
	}
	u, ok := m.roster.Users[session]
	if !ok {
		return "", false
	}
	return u.Name, u.ChannelID == m.selfChannel
}

// ---------- Обработчики событий gumble ----------

func (m *MumbleClient) handleConnect(e *gumble.ConnectEvent) {
	m.mu.Lock()
	m.client = e.Client
	m.connected = true
	m.connecting = false
	m.mu.Unlock()

	if e.MaximumBitrate != nil {
		m.voiceMu.Lock()
		m.serverMaxBandwidth = *e.MaximumBitrate
		m.voiceMu.Unlock()
	}
	m.applyAudioEncoding()

	// Автоматически регистрируем сертификат нового пользователя на сервере Mumble.
	e.Client.Do(func() {
		if e.Client.Self != nil && !e.Client.Self.IsRegistered() {
			e.Client.Self.Register()
		}
	})

	m.stateMu.Lock()
	m.roster = emptyRoster()
	m.selfSession = 0
	m.selfChannel = 0
	m.pendingJoin = ""
	m.pendingSince = time.Time{}
	m.pendingTemporary = false
	m.pendingJoinPassword = ""
	m.commentRequested = make(map[uint32]string)
	m.stateMu.Unlock()

	m.rebuildRoster(e.Client)
	// ServerSync получен и список каналов актуален: возвращаемся в последний
	// канал, если он существует (после сетевого обрыва и переподключения).
	m.restoreLastChannel(e.Client)
	m.syncOutgoing()
	m.startSpeakingMonitor()
	m.notifyConnection(true, "")
}

func (m *MumbleClient) handleDisconnect(e *gumble.DisconnectEvent, al *mumbleAudioListener) {
	al.Stop()
	m.stopSpeakingMonitor()

	m.mu.Lock()
	if m.client == e.Client {
		m.client = nil
	}
	m.connected = false
	m.connecting = false
	m.mu.Unlock()

	m.outMu.Lock()
	if m.outgoing != nil {
		m.outgoing.Close()
		m.outgoing = nil
	}
	m.outMu.Unlock()

	m.voiceMu.Lock()
	m.serverMaxBandwidth = 0
	m.voiceMu.Unlock()

	m.stateMu.Lock()
	m.roster = emptyRoster()
	m.selfSession = 0
	m.selfChannel = 0
	m.pendingJoin = ""
	m.pendingSince = time.Time{}
	m.pendingTemporary = false
	m.pendingJoinPassword = ""
	m.commentRequested = make(map[uint32]string)
	m.stateMu.Unlock()

	m.audio.ClearMixBuffers()

	if cb := m.callbacks.OnRosterChange; cb != nil {
		cb()
	}

	reason := ""
	if e.Type != gumble.DisconnectUser {
		reason = disconnectReason(e)
	}
	m.notifyConnection(false, reason)
}

// handleServerConfig обновляет серверный лимит MaxBandwidth и применяет
// параметры кодирования (в т.ч. при получении CodecVersion с энкодером Opus).
func (m *MumbleClient) handleServerConfig(e *gumble.ServerConfigEvent) {
	if e == nil {
		return
	}
	if e.MaximumBitrate != nil {
		m.voiceMu.Lock()
		m.serverMaxBandwidth = *e.MaximumBitrate
		m.voiceMu.Unlock()
	}
	m.applyAudioEncoding()
}

// handlePermissionDenied обрабатывает отказ сервера (например, при создании комнаты).
// Ошибка выводится в нижнюю строку статуса; ожидание перехода сбрасывается.
func (m *MumbleClient) handlePermissionDenied(e *gumble.PermissionDeniedEvent) {
	if e == nil {
		return
	}
	m.stateMu.Lock()
	pending := m.pendingJoin
	temporary := m.pendingTemporary
	m.pendingJoin = ""
	m.pendingSince = time.Time{}
	m.pendingTemporary = false
	m.pendingJoinPassword = ""
	m.stateMu.Unlock()

	if pending != "" {
		m.notifyStatus(describeCreateChannelDenied(e, pending, temporary), true)
		return
	}
	m.notifyStatus("Сервер отклонил действие: "+describePermissionDenied(e), true)
}

// describeCreateChannelDenied формирует понятное сообщение об отказе создания канала.
func describeCreateChannelDenied(e *gumble.PermissionDeniedEvent, name string, temporary bool) string {
	reason := describePermissionDenied(e)
	kind := "комнату"
	if !temporary {
		kind = "постоянную комнату"
		if e != nil && e.Type == gumble.PermissionDeniedPermission {
			reason = "недостаточно прав для создания постоянного канала на сервере"
		}
	}
	return fmt.Sprintf("Не удалось создать %s «%s»: %s", kind, name, reason)
}

// handleTextMessage обрабатывает входящее текстовое сообщение Mumble:
// определяет канал, отправителя и признак «своё», очищает HTML и передаёт
// ChatMessage — сообщение чата для UI (передаётся в OnChatMessage).
func (m *MumbleClient) handleTextMessage(e *gumble.TextMessageEvent) {
	if e == nil || e.Client == nil {
		return
	}
	client := e.Client

	text := cleanChatHTML(e.Message)
	if text == "" {
		return
	}

	sender := "Сервер"
	isSelf := false
	if e.Sender != nil {
		sender = e.Sender.Name
		if sender == "" {
			sender = "Сервер"
		}
		if client.Self != nil && (e.Sender == client.Self || e.Sender.Session == client.Self.Session) {
			isSelf = true
		}
	}

	var channelID uint32
	switch {
	case len(e.Channels) > 0 && e.Channels[0] != nil:
		channelID = e.Channels[0].ID
	case client.Self != nil && client.Self.Channel != nil:
		channelID = client.Self.Channel.ID
	}

	msg := ChatMessage{
		ID:        nextChatMessageID(),
		ChannelID: channelID,
		Sender:    sender,
		Kind:      "text",
		Text:      text,
		Time:      time.Now(),
		IsSelf:    isSelf,
	}
	if cb := m.callbacks.OnChatMessage; cb != nil {
		cb(msg)
	}
}

// fileKindForName определяет тип вложения по расширению файла.
func fileKindForName(name string) string {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(name))) {
	case ".mp4", ".mkv", ".webm", ".avi", ".mov":
		return "video"
	case ".png", ".jpg", ".jpeg", ".webp", ".gif":
		return "image"
	case ".mp3", ".wav", ".flac", ".ogg", ".oga", ".opus",
		".m4a", ".aac", ".wma", ".aiff", ".aif", ".ape":
		return "audio"
	default:
		return "file"
	}
}

// describePermissionDenied превращает ответ PermissionDenied от сервера в понятный текст.
func describePermissionDenied(e *gumble.PermissionDeniedEvent) string {
	switch e.Type {
	case gumble.PermissionDeniedPermission:
		if e.Permission&gumble.PermissionMakeChannel != 0 {
			return "недостаточно прав для создания комнаты на сервере"
		}
		if e.Permission&gumble.PermissionMakeTemporaryChannel != 0 {
			return "недостаточно прав для создания временной комнаты на сервере"
		}
		if e.Permission&gumble.PermissionWrite != 0 {
			return "недостаточно прав для создания комнаты на сервере"
		}
		return "недостаточно прав"
	case gumble.PermissionDeniedSuperUser:
		return "требуются права суперпользователя"
	case gumble.PermissionDeniedInvalidChannelName:
		return "недопустимое название комнаты"
	case gumble.PermissionDeniedTextTooLong:
		return "слишком длинное название"
	case gumble.PermissionDeniedTemporaryChannel:
		return "сервер запрещает временные каналы"
	case gumble.PermissionDeniedMissingCertificate:
		return "серверу не подошёл клиентский сертификат"
	case gumble.PermissionDeniedInvalidUserName:
		return "недопустимый ник"
	case gumble.PermissionDeniedChannelFull:
		return "комната переполнена"
	case gumble.PermissionDeniedNestingLimit:
		return "превышен допустимый уровень вложенности каналов"
	case gumble.PermissionDeniedChannelCountLimit:
		return "на сервере достигнут лимит количества каналов"
	default:
		if e.String != "" {
			return e.String
		}
		return fmt.Sprintf("сервер отклонил запрос (код %d)", int(e.Type))
	}
}

func (m *MumbleClient) handleUserChange(e *gumble.UserChangeEvent) {
	if e.User != nil && e.Type.Has(gumble.UserChangeDisconnected) {
		m.audio.RemoveStream(e.User.Session)
	}
	m.rebuildRoster(e.Client)
}

func (m *MumbleClient) handleChannelChange(e *gumble.ChannelChangeEvent) {
	if e.Channel != nil && e.Type.Has(gumble.ChannelChangeCreated) {
		m.stateMu.Lock()
		pending := m.pendingJoin
		password := m.pendingJoinPassword
		expired := pending != "" && !m.pendingSince.IsZero() && time.Since(m.pendingSince) > pendingJoinTTL
		match := pending != "" && !expired && e.Channel.Name == pending
		if match || expired {
			m.pendingJoin = ""
			m.pendingSince = time.Time{}
			m.pendingTemporary = false
			m.pendingJoinPassword = ""
		}
		m.stateMu.Unlock()

		if match {
			// Канал создан сервером по нашему запросу — настраиваем защиту,
			// добавляем токен создателю и переходим в него.
			ch := e.Channel
			if password != "" {
				m.AddAccessToken(password)
			}
			e.Client.Do(func() {
				if e.Client.Self != nil && e.Client.Self.Channel != ch && e.Client.Channels[ch.ID] != nil {
					e.Client.Self.Move(ch)
				}
				if acl := buildProtectedChannelACL(ch, password); acl != nil {
					e.Client.Send(acl)
				}
			})
			if cb := m.callbacks.OnChannelCreated; cb != nil {
				cb(ch.ID, ch.Name, password)
			}
			m.notifyStatus(fmt.Sprintf("Комната «%s» создана", pending), false)
		}
	}
	m.rebuildRoster(e.Client)
}

// rebuildRoster строит новый снимок дерева, обновляет состояние и уведомляет UI.
func (m *MumbleClient) rebuildRoster(c *gumble.Client) {
	if c == nil {
		return
	}

	var r *Roster
	c.Do(func() {
		r = buildRoster(c)
	})
	if r == nil {
		r = emptyRoster()
	}

	m.stateMu.Lock()
	prevSelfCh := m.selfChannel
	selfCh := uint32(0)
	if u, ok := r.Users[r.SelfSession]; ok {
		selfCh = u.ChannelID
	}
	if m.commentRequested == nil {
		m.commentRequested = make(map[uint32]string)
	}
	m.roster = r
	m.selfSession = r.SelfSession
	m.selfChannel = selfCh
	if selfCh != 0 {
		// Запоминаем последний канал, в который успешно вошёл пользователь
		// (включая смену названия канала при переименовании).
		for i := range r.Channels {
			if r.Channels[i].ID == selfCh {
				m.lastChannelID = r.Channels[i].ID
				m.lastChannelName = r.Channels[i].Name
				break
			}
		}
	}

	// Пользователям, у которых комментарий пришёл только хэшем, запрашиваем текст.
	// Так мы узнаём статусы "[STREAM]" и "[STREAM:AUDIO]" у других участников.
	var request []uint32
	for sess, u := range r.Users {
		if u.Comment == "" && len(u.commentHash) > 0 {
			h := string(u.commentHash)
			if m.commentRequested[sess] != h {
				m.commentRequested[sess] = h
				request = append(request, sess)
			}
		}
	}
	m.stateMu.Unlock()

	for _, sess := range request {
		c.Do(func() {
			if u := c.Users[sess]; u != nil && u.Comment == "" {
				u.RequestComment()
			}
		})
	}

	if selfCh != prevSelfCh {
		// Сменилась комната: переоткрываем/закрываем исходящий аудиоканал и чистим микшер.
		m.syncOutgoing()
		m.audio.ClearMixBuffers()
	}

	if cb := m.callbacks.OnRosterChange; cb != nil {
		cb()
	}
}

// ---------- Клиентский сертификат ----------

// clientCertPath возвращает путь к файлу клиентского сертификата рядом с config.json (и exe).
func clientCertPath() string {
	return filepath.Join(filepath.Dir(configPath()), "client_cert.pem")
}

// ClientCertFingerprint возвращает SHA-256 отпечаток постоянного клиентского
// сертификата (нижний hex). Используется для привязки ника при регистрации на сервере.
func ClientCertFingerprint() string {
	cert, err := loadOrCreateClientCert()
	if err != nil || len(cert.Certificate) == 0 {
		return ""
	}
	sum := sha256.Sum256(cert.Certificate[0])
	return hex.EncodeToString(sum[:])
}

// loadOrCreateClientCert загружает постоянный самоподписанный клиентский сертификат
// из client_cert.pem рядом с exe. Если файла нет или он повреждён — создаёт новый.
// Сертификат нужен, чтобы серверы, требующие сертификат для создания каналов,
// принимали запросы от нашего клиента.
func loadOrCreateClientCert() (tls.Certificate, error) {
	path := clientCertPath()
	if data, err := os.ReadFile(path); err == nil {
		certPEM, keyPEM := splitCertPEM(data)
		if len(certPEM) > 0 && len(keyPEM) > 0 {
			if cert, err := tls.X509KeyPair(certPEM, keyPEM); err == nil {
				return cert, nil
			}
		}
	}

	certPEM, keyPEM, err := generateClientCert()
	if err != nil {
		return tls.Certificate{}, err
	}
	combined := make([]byte, 0, len(certPEM)+len(keyPEM))
	combined = append(combined, certPEM...)
	combined = append(combined, keyPEM...)
	_ = os.WriteFile(path, combined, 0o600)

	return tls.X509KeyPair(certPEM, keyPEM)
}

// splitCertPEM выделяет из PEM-файла сертификат и закрытый ключ.
func splitCertPEM(data []byte) (certPEM, keyPEM []byte) {
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		switch {
		case block.Type == "CERTIFICATE":
			certPEM = append(certPEM, pem.EncodeToMemory(block)...)
		case strings.HasSuffix(block.Type, "PRIVATE KEY"):
			keyPEM = append(keyPEM, pem.EncodeToMemory(block)...)
		}
	}
	return certPEM, keyPEM
}

// generateClientCert создаёт самоподписанный клиентский сертификат (ECDSA P-256) для TLS.
func generateClientCert() (certPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Bunker client"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// ---------- Вспомогательные функции ----------

func emptyRoster() *Roster {
	return &Roster{Users: map[uint32]RosterUser{}}
}

func disconnectReason(e *gumble.DisconnectEvent) string {
	reason := strings.TrimSpace(e.String)
	switch e.Type {
	case gumble.DisconnectKicked:
		if reason != "" {
			return "Вас исключили с сервера: " + reason
		}
		return "Вас исключили с сервера"
	case gumble.DisconnectBanned:
		if reason != "" {
			return "Вы забанены на сервере: " + reason
		}
		return "Вы забанены на сервере"
	default:
		if reason != "" {
			return "Соединение с сервером потеряно: " + reason
		}
		return "Соединение с сервером потеряно"
	}
}

// restoreLastChannel возвращает пользователя в последний канал после
// переподключения. Вызывается после ServerSync, когда список каналов актуален.
// Если канал с прежним ID отсутствует, ищет единственный канал с прежним именем.
// Если подходящего канала нет — остаётся в корне и очищает запомненный канал.
func (m *MumbleClient) restoreLastChannel(c *gumble.Client) {
	if c == nil {
		return
	}
	m.stateMu.RLock()
	id := m.lastChannelID
	name := m.lastChannelName
	m.stateMu.RUnlock()
	if id == 0 && strings.TrimSpace(name) == "" {
		return
	}

	var (
		checked bool
		target  *gumble.Channel
	)
	c.Do(func() {
		if c.Self == nil {
			return
		}
		checked = true
		target = findChannelForRestore(c.Channels, id, name)
		if target == nil {
			return
		}
		if c.Self.Channel != target {
			c.Self.Move(target)
		}
	})
	if !checked {
		return
	}

	m.stateMu.Lock()
	if target == nil {
		m.lastChannelID = 0
		m.lastChannelName = ""
	} else {
		m.lastChannelID = target.ID
		m.lastChannelName = target.Name
	}
	m.stateMu.Unlock()
}

// findChannelForRestore ищет канал для возврата после переподключения:
// сначала по ID, затем по имени — но только если такой канал ровно один.
func findChannelForRestore(channels map[uint32]*gumble.Channel, id uint32, name string) *gumble.Channel {
	if id != 0 {
		if ch := channels[id]; ch != nil && !ch.IsRoot() {
			return ch
		}
	}
	if strings.TrimSpace(name) == "" {
		return nil
	}
	var (
		match *gumble.Channel
		count int
	)
	for _, ch := range channels {
		if ch == nil || ch.IsRoot() || ch.Name != name {
			continue
		}
		match = ch
		count++
	}
	if count == 1 {
		return match
	}
	return nil
}

// findChannelByName ищет канал по имени среди всех потомков ch (сам ch не проверяется).
func findChannelByName(ch *gumble.Channel, name string) *gumble.Channel {
	if ch == nil {
		return nil
	}
	for _, child := range ch.Children {
		if child == nil || child.IsRoot() {
			continue
		}
		if child.Name == name {
			return child
		}
		if found := findChannelByName(child, name); found != nil {
			return found
		}
	}
	return nil
}

// buildRoster формирует снимок дерева из данных gumble. Вызывать внутри client.Do.
func buildRoster(c *gumble.Client) *Roster {
	r := emptyRoster()
	if c == nil || c.Self == nil {
		return r
	}
	selfSession := c.Self.Session
	r.SelfSession = selfSession

	addUsers := func(ch *gumble.Channel) []RosterUser {
		list := make([]RosterUser, 0, len(ch.Users))
		for _, u := range ch.Users {
			if u == nil {
				continue
			}
			streamingVideo, streamingAudio := streamFlagsFromComment(u.Comment)
			ru := RosterUser{
				Session:        u.Session,
				Name:           u.Name,
				ChannelID:      ch.ID,
				Comment:        u.Comment,
				StreamingVideo: streamingVideo,
				StreamingAudio: streamingAudio,
				Status:         statusFromComment(u.Comment),
				SelfMuted:      u.SelfMuted,
				Muted:          u.Muted,
				Deafened:       u.Deafened,
				IsSelf:         u.Session == selfSession,
				commentHash:    append([]byte(nil), u.CommentHash...),
			}
			list = append(list, ru)
			r.Users[ru.Session] = ru
		}
		sort.Slice(list, func(i, j int) bool {
			a, b := strings.ToLower(list[i].Name), strings.ToLower(list[j].Name)
			if a == b {
				return list[i].Session < list[j].Session
			}
			return a < b
		})
		return list
	}

	root := c.Channels[0]
	if root == nil {
		return r
	}
	r.RootUsers = addUsers(root)

	var walk func(ch *gumble.Channel)
	walk = func(ch *gumble.Channel) {
		for _, child := range ch.Children {
			if child == nil || child.IsRoot() {
				continue
			}
			r.Channels = append(r.Channels, RosterChannel{
				ID:        child.ID,
				Name:      child.Name,
				Temporary: child.Temporary,
				Users:     addUsers(child),
			})
			walk(child)
		}
	}
	walk(root)

	sort.Slice(r.Channels, func(i, j int) bool {
		a, b := strings.ToLower(r.Channels[i].Name), strings.ToLower(r.Channels[j].Name)
		if a == b {
			return r.Channels[i].ID < r.Channels[j].ID
		}
		return a < b
	})
	return r
}
