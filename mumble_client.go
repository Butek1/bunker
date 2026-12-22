package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"layeh.com/gumble/gumble"
	"layeh.com/gumble/gumbleutil"
	_ "layeh.com/gumble/opus" // регистрирует Opus-кодек для gumble
)

// RosterUser — снимок состояния пользователя для UI и микшера.
// Снимок неизменяемый: при каждом событии создаётся новый.
type RosterUser struct {
	Session   uint32
	Name      string
	ChannelID uint32
	Comment   string
	Streaming bool
	Status    string // "online", "afk", "dnd"
	SelfMuted bool
	Muted     bool
	Deafened  bool
	IsSelf    bool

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
// Kind: "text" — обычный текст, "file" — карточка файла/видео.
type ChatMessage struct {
	ID        string
	ChannelID uint32 // 0 — корневое лобби «В сети»
	Sender    string // ник отправителя; "Сервер" если e.Sender == nil
	Kind      string // "text" по умолчанию, "file" — вложение
	Text      string // текст, очищенный от HTML-тегов
	Time      time.Time
	IsSelf    bool

	// Поля файлового вложения (Kind == "file").
	FileID   string
	FileKind string // "video" | "image" | "file"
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
}

// outgoingPipe — буфер между аудиопотоком захвата и gumble.AudioOutgoing().
// Захват никогда не блокируется: при переполнении буфера кадры отбрасываются.
type outgoingPipe struct {
	queue chan gumble.AudioBuffer
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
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
		defer close(sink) // закрытие sink завершает поток gumble и сбрасывает последний кадр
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
func (p *outgoingPipe) Send(buf gumble.AudioBuffer) {
	if p == nil || len(buf) == 0 {
		return
	}
	select {
	case p.queue <- buf:
	default:
		// Очередь переполнена — пропускаем кадр, чтобы не тормозить аудиопоток.
	}
}

// Close останавливает горутину-отправитель и закрывает канал gumble.AudioOutgoing().
func (p *outgoingPipe) Close() {
	if p == nil {
		return
	}
	p.once.Do(func() {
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
	if e == nil || e.C == nil || e.User == nil {
		return
	}
	session := e.User.Session
	go func() {
		for {
			select {
			case pkt, ok := <-e.C:
				if !ok {
					return
				}
				if pkt != nil && len(pkt.AudioBuffer) > 0 {
					l.mc.audio.AddIncoming(session, pkt.AudioBuffer)
				}
			case <-l.stop:
				// Соединение закрывается. Некоторое время продолжаем вычитывать канал,
				// чтобы не заблокировать readRoutine gumble, но звук уже не микшируем.
				drain := time.NewTimer(2 * time.Second)
				for {
					select {
					case <-e.C:
					case <-drain.C:
						drain.Stop()
						return
					}
				}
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

	// Собственный комментарий профиля: статус и флаг стрима.
	// commentMu сериализует отправку SetComment, чтобы последний комментарий
	// всегда отражал актуальную пару (status, streaming).
	statusMu  sync.Mutex
	status    string // "online", "afk", "dnd"
	streaming bool
	commentMu sync.Mutex

	outMu    sync.Mutex
	outgoing *outgoingPipe

	stateMu          sync.RWMutex
	roster           *Roster
	selfSession      uint32
	selfChannel      uint32
	pendingJoin      string
	pendingSince     time.Time
	commentRequested map[uint32]string

	callbacks MumbleCallbacks
}

// NewMumbleClient создаёт клиент Mumble, связанный с аудиодвижком.
func NewMumbleClient(audio *AudioEngine) *MumbleClient {
	return &MumbleClient{
		audio:            audio,
		status:           UserStatusOnline,
		commentRequested: make(map[uint32]string),
	}
}

// SetCallbacks задаёт обработчики событий. Вызывать до Connect().
func (m *MumbleClient) SetCallbacks(cb MumbleCallbacks) {
	m.callbacks = cb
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
// Блокирующая функция: вызывайте из отдельной горутины.
func (m *MumbleClient) Connect(addr, nick string) error {
	addr = strings.TrimSpace(addr)
	nick = strings.TrimSpace(nick)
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

	cfg := gumble.NewConfig()
	cfg.Username = nick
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
	_ = c.Disconnect()
	return true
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
func (m *MumbleClient) SendAudio(buf gumble.AudioBuffer) {
	m.outMu.Lock()
	p := m.outgoing
	m.outMu.Unlock()
	if p != nil {
		p.Send(buf)
	}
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
// Если канала нет — создаёт временный канал в корне (Root.Add(name, true))
// и после события ChannelChangeCreated автоматически переходит в него.
func (m *MumbleClient) JoinOrCreateChannel(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return errors.New("название комнаты не может быть пустым")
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
		// и отправляем запрос на временный канал в корне.
		m.stateMu.Lock()
		m.pendingJoin = name
		m.pendingSince = time.Now()
		m.stateMu.Unlock()
		root.Add(name, true)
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

	c.Do(func() {
		if c.Self == nil || c.Self.Channel == nil || c.Self.Channel.IsRoot() {
			return
		}
		if root := c.Channels[0]; root != nil {
			c.Self.Move(root)
		}
	})
	return nil
}

// SendChannelMessage отправляет текстовое сообщение в текущий канал
// пользователя (client.Self.Channel) через gumble.TextMessage.
func (m *MumbleClient) SendChannelMessage(text string) error {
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
		if c.Self == nil || c.Self.Channel == nil {
			return
		}
		ch := c.Self.Channel
		c.Send(&gumble.TextMessage{
			Channels: []*gumble.Channel{ch},
			Message:  html.EscapeString(text),
		})
		sent = true
	})
	if !sent {
		return errors.New("текущий канал недоступен")
	}
	return nil
}

// selfComment формирует комментарий профиля: "[STATUS:ONLINE]" / "[STATUS:AFK]" /
// "[STATUS:DND]", а при активном стриме добавляет через пробел " [STREAM]".
func selfComment(status string, streaming bool) string {
	code := "ONLINE"
	switch normalizeUserStatus(status) {
	case UserStatusAFK:
		code = "AFK"
	case UserStatusDND:
		code = "DND"
	}
	comment := "[STATUS:" + code + "]"
	if streaming {
		comment += " [STREAM]"
	}
	return comment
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
	comment := selfComment(m.status, m.streaming)
	m.statusMu.Unlock()

	c.Do(func() {
		if c.Self != nil {
			c.Self.SetComment(comment)
		}
	})
	return nil
}

// SetStreamingStatus включает/выключает флаг стрима "[STREAM]" в комментарии
// профиля (с сохранением текущего пользовательского статуса).
func (m *MumbleClient) SetStreamingStatus(active bool) error {
	m.statusMu.Lock()
	m.streaming = active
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

	m.stateMu.Lock()
	m.roster = emptyRoster()
	m.selfSession = 0
	m.selfChannel = 0
	m.pendingJoin = ""
	m.pendingSince = time.Time{}
	m.commentRequested = make(map[uint32]string)
	m.stateMu.Unlock()

	m.rebuildRoster(e.Client)
	m.syncOutgoing()
	m.notifyConnection(true, "")
}

func (m *MumbleClient) handleDisconnect(e *gumble.DisconnectEvent, al *mumbleAudioListener) {
	al.Stop()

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

	m.stateMu.Lock()
	m.roster = emptyRoster()
	m.selfSession = 0
	m.selfChannel = 0
	m.pendingJoin = ""
	m.pendingSince = time.Time{}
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

// handlePermissionDenied обрабатывает отказ сервера (например, при создании комнаты).
// Ошибка выводится в нижнюю строку статуса; ожидание перехода сбрасывается.
func (m *MumbleClient) handlePermissionDenied(e *gumble.PermissionDeniedEvent) {
	if e == nil {
		return
	}
	m.stateMu.Lock()
	pending := m.pendingJoin
	m.pendingJoin = ""
	m.pendingSince = time.Time{}
	m.stateMu.Unlock()

	reason := describePermissionDenied(e)
	if pending != "" {
		m.notifyStatus(fmt.Sprintf("Не удалось создать комнату «%s»: %s", pending, reason), true)
	} else {
		m.notifyStatus("Сервер отклонил действие: "+reason, true)
	}
}

// handleTextMessage обрабатывает входящее текстовое сообщение Mumble:
// определяет канал, отправителя и признак «своё», очищает HTML и передаёт
// ChatMessage в UI через колбэк OnChatMessage.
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
	if id, kind, size, name, ok := parseFileChatPayload(text); ok {
		msg.Kind = "file"
		msg.Text = ""
		msg.FileID = id
		msg.FileKind = kind
		msg.FileSize = size
		msg.FileName = name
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
	default:
		return "file"
	}
}

// formatFileChatPayload формирует служебное сообщение карточки файла:
// [FILE:<id>|<kind>|<size>|<name>].
func formatFileChatPayload(id, kind string, size int64, name string) string {
	if kind != "video" && kind != "image" {
		kind = "file"
	}
	name = strings.Map(func(r rune) rune {
		switch r {
		case '|', '\n', '\r', '\t', '<', '>', '&':
			return '_'
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" {
		name = "file"
	}
	if rs := []rune(name); len(rs) > 120 {
		name = string(rs[:120])
	}
	return fmt.Sprintf("[FILE:%s|%s|%d|%s]", id, kind, size, name)
}

// parseFileChatPayload разбирает служебное сообщение [FILE:...].
func parseFileChatPayload(text string) (id, kind string, size int64, name string, ok bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "[FILE:") || !strings.HasSuffix(text, "]") {
		return "", "", 0, "", false
	}
	inner := text[len("[FILE:") : len(text)-1]
	parts := strings.SplitN(inner, "|", 4)
	if len(parts) != 4 {
		return "", "", 0, "", false
	}
	id = strings.TrimSpace(parts[0])
	if id == "" {
		return "", "", 0, "", false
	}
	kind = strings.ToLower(strings.TrimSpace(parts[1]))
	if kind != "video" && kind != "image" {
		kind = "file"
	}
	parsedSize, err := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
	if err != nil || parsedSize < 0 {
		return "", "", 0, "", false
	}
	name = strings.TrimSpace(parts[3])
	if name == "" {
		name = "file"
	}
	return id, kind, parsedSize, name, true
}

// describePermissionDenied превращает ответ PermissionDenied от сервера в понятный текст.
func describePermissionDenied(e *gumble.PermissionDeniedEvent) string {
	switch e.Type {
	case gumble.PermissionDeniedPermission:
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
		expired := pending != "" && !m.pendingSince.IsZero() && time.Since(m.pendingSince) > pendingJoinTTL
		match := pending != "" && !expired && e.Channel.Name == pending
		if match || expired {
			m.pendingJoin = ""
			m.pendingSince = time.Time{}
		}
		m.stateMu.Unlock()

		if match {
			// Канал создан сервером по нашему запросу — переходим в него.
			ch := e.Channel
			e.Client.Do(func() {
				if e.Client.Self != nil && e.Client.Self.Channel != ch && e.Client.Channels[ch.ID] != nil {
					e.Client.Self.Move(ch)
				}
			})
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

	// Пользователям, у которых комментарий пришёл только хэшем, запрашиваем текст.
	// Так мы узнаём статус "[STREAM]" у других участников.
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
		Subject:               pkix.Name{CommonName: "MiniDiscord client"},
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
			ru := RosterUser{
				Session:     u.Session,
				Name:        u.Name,
				ChannelID:   ch.ID,
				Comment:     u.Comment,
				Streaming:   strings.Contains(u.Comment, "[STREAM]"),
				Status:      statusFromComment(u.Comment),
				SelfMuted:   u.SelfMuted,
				Muted:       u.Muted,
				Deafened:    u.Deafened,
				IsSelf:      u.Session == selfSession,
				commentHash: append([]byte(nil), u.CommentHash...),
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
