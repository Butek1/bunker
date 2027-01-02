package main

import (
	"context"
	"fmt"
	"os/exec"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/app"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

const (
	freeNodeID   = "free"
	userNodePref = "u:"
	chanNodePref = "ch:"
)

const (
	defaultInputDeviceLabel  = "Устройство по умолчанию"
	defaultOutputDeviceLabel = "Устройство по умолчанию"
)

// App — состояние и графический интерфейс Bunker.
type App struct {
	fyneApp fyne.App
	win     fyne.Window

	cfg      *Config
	mumble   *MumbleClient
	audio    *AudioEngine
	streamer *Streamer

	// Разделители основного окна: ширина колонки каналов, высота панели профиля
	// и пропорция между чатом и правой панелью действий.
	mainSplit    *container.Split
	sidebarSplit *container.Split
	chatSplit    *container.Split

	// Зона A: панель серверов.
	railList      *fyne.Container
	addServerBtn  *railButton
	editServerBtn *railButton

	// Зона B: дерево комнат и участников.
	sidebarTitle   *widget.Label
	tree           *widget.Tree
	closedBranches map[string]bool
	roster         *Roster
	selectedID     string
	selectedUser   *RosterUser
	selectedIsRoom bool
	selectedRoom   string
	updatingUI     bool

	// Зона B (низ): панель профиля и 5 крупных кнопок управления.
	selfAvatar         *avatarWidget
	selfNameLabel      *widget.Label
	selfStatusLabel    *widget.Label
	selfMuteBtn        *actionIconBtn
	selfDeafenBtn      *actionIconBtn
	selfStreamBtn      *actionIconBtn
	selfAudioStreamBtn *actionIconBtn
	settingsBtn        *actionIconBtn
	lastOnline         bool
	lastSpeaking       bool
	lastOnlineSet      bool

	// Зона чата: история сообщений по каналам и элементы панели.
	// voiceChannelID — голосовой канал пользователя в Mumble,
	// viewedChannelID — канал, чей чат сейчас открыт для просмотра.
	chatHistory           map[uint32][]ChatMessage
	knownChannelIDs       map[uint32]bool
	viewedChannelID       uint32
	viewedChannelIDAtomic atomic.Uint32
	voiceChannelID        uint32
	voiceChannelKnown     bool
	channelLocked         map[uint32]bool
	passwordPromptOpen    bool
	passwordPromptChannel uint32
	chatTitle             *widget.Label
	chatList              *widget.List
	chatPanel             fyne.CanvasObject
	chatEntry             *chatInputEntry
	chatSendBtn           *widget.Button
	chatPlusBtn           *widget.Button
	chatMeasurer          *widget.RichText
	chatWidth             float32
	chatLastWidth         float32

	// Активные исходящие загрузки в ленте чата.
	pendingMu        sync.Mutex
	pendingUploads   map[string]*pendingUpload
	pendingRows      map[string]*chatMessageRow // только UI-поток
	pendingUploadSeq atomic.Uint64

	// Зона файлов и Watch Party: P2P-менеджер, состояния карточек и плеер mpv.
	p2p              *P2PManager
	torrentMu        sync.Mutex
	torrents         *TorrentManager
	fileMu           sync.Mutex
	fileCards        map[string]*fileCardRuntime
	fileSeedMu       sync.Mutex
	fileSeedInFlight map[string]bool
	wpMu             sync.Mutex
	wpSessions       map[string]*watchPartyState
	wpPlayer         *mpvPartyPlayer
	wpPlayerKey      string
	soloMPVCmd       *exec.Cmd
	soloStreamStop   func()
	wpSendMu         sync.Mutex
	wpSendQueue      []wpSendJob

	// Ленивое окно «Загрузки»: виджеты создаются только при открытии
	// и освобождаются при закрытии.
	downloadsOpen     bool
	downloadsGen      int
	downloadsDialog   *dialog.CustomDialog
	downloadsRefresh  *time.Timer
	downloadsList     *fyne.Container
	downloadsScroll   *container.Scroll
	downloadsEmpty    *widget.Label
	downloadsRows     map[string]*downloadRowUI
	downloadsOrderSig string
	downloadsBtn      *widget.Button
	downloadsBtnText  string

	// Состояние установки внешних зависимостей (ffmpeg/mpv).
	depsBusy atomic.Bool

	// Кэш видеофайлов открытой комнаты для фонового опроса Watch Party.
	wpRoomMu     sync.Mutex
	wpRoomVideos []ChatMessage

	// Зона C: рабочая область.
	selTitle               *widget.Label
	selSubtitle            *widget.Label
	serverNameLabel        *widget.Label
	serverAddrLabel        *widget.Label
	connectBtn             *widget.Button
	autoCheck              *widget.Check
	streamBtn              *widget.Button
	audioStreamBtn         *widget.Button
	streamSettingsBtn      *widget.Button
	streamStatusLabel      *widget.Label
	audioStreamStatusLabel *widget.Label
	statusLabel            *widget.Label
	selHint                *widget.Label
	selAvatar              *avatarWidget
	selUserLabel           *widget.Label
	userPanel              *fyne.Container
	roomPanel              *fyne.Container
	roomDesc               *widget.Label
	muteBtn                *widget.Button
	watchBtn               *widget.Button
	listenBtn              *widget.Button
	volSlider              *widget.Slider
	volLabel               *widget.Label
	joinBtn                *widget.Button
	leaveBtn               *widget.Button
	createRoomBtn          *widget.Button

	// Окно добавления/изменения сервера.
	serverWin fyne.Window

	// Единое окно «Настройки».
	settingsWin             fyne.Window
	settingsOpen            bool
	settingsDone            chan struct{}
	settingsSection         string
	settingsRight           *fyne.Container
	settingsScroll          *container.Scroll
	settingsPages           map[string]fyne.CanvasObject
	settingsNavBtns         map[string]*widget.Button
	micSelect               *widget.Select
	micRefreshBtn           *widget.Button
	modeSelect              *widget.Select
	listenCheck             *widget.Check
	vuMeter                 *VUMeter
	silenceSlider           *widget.Slider
	speechSlider            *widget.Slider
	holdSlider              *widget.Slider
	silenceLabel            *widget.Label
	speechLabel             *widget.Label
	holdLabel               *widget.Label
	audioBitrateSlider      *widget.Slider
	audioBitrateLabel       *widget.Label
	audioPacketSelect       *widget.Select
	forceTCPCheck           *widget.Check
	outSelect               *widget.Select
	outRefreshBtn           *widget.Button
	masterSlider            *widget.Slider
	masterLabel             *widget.Label
	bufferSlider            *widget.Slider
	bufferLabel             *widget.Label
	jitterSlider            *widget.Slider
	jitterLabel             *widget.Label
	jitterWarning           *widget.Label
	streamBufferSlider      *widget.Slider
	streamBufferLabel       *widget.Label
	streamSourceSelect      *widget.Select
	streamAudioSelect       *widget.Select
	streamWindowAudioCheck  *widget.Check
	streamAudioHint         *widget.Label
	audioStreamDeviceSelect *widget.Select
	streamSources           []captureSource
	streamEncSelect         *widget.Select
	streamPlayerSelect      *widget.Select
	streamResSelect         *widget.Select
	streamFPSSlider         *widget.Slider
	streamBitSlider         *widget.Slider
	streamFPSLabel          *widget.Label
	streamBitLabel          *widget.Label

	// Обновления клиента в окне «Настройки».
	updateBusy         atomic.Bool
	networkStatusLabel *widget.Label
	updateVersionLabel *widget.Label
	updateStatusLabel  *widget.Label
	updateCheckBtn     *widget.Button

	// Состояние.
	connected             bool
	connectedAtomic       atomic.Bool
	connecting            bool
	disconnecting         bool
	streaming             bool
	streamURL             string
	streamingAudio        bool
	audioStreamURL        string
	audioDeviceDialogOpen bool
	closing               atomic.Bool
	registering           atomic.Bool

	// Сигналы пробуждения фоновых циклов и их завершения при закрытии приложения.
	done         chan struct{}
	roomFeedWake chan struct{}
	wpPollWake   chan struct{}

	// Ленивый жизненный цикл аудиоустройств: активны только при подключении
	// к Mumble или при открытом окне настроек.
	audioStateMu sync.Mutex
	audioDesired bool
	audioApplied bool
	audioSyncing bool

	// Время последней попытки авторегистрации на файловом сервере (UI-поток).
	lastRegisterAttempt time.Time

	// Время последнего сохранения геометрии окна mpv (UI-поток).
	streamGeomLastSave time.Time

	// Сообщение в строке статуса (успех/ошибка действия).
	statusNote      string
	statusNoteErr   bool
	pendingJoinNote string

	// Переподключение к новому активному серверу после отключения.
	pendingConnectAfterDisconnect bool

	// Автоматическое переподключение при неожиданном обрыве связи с Mumble.
	reconnectPending bool
	reconnectActive  bool
	reconnectGen     int

	// Текущая попытка подключения фоновая (авто-вход или автопереподключение):
	// ошибки показываются статусом, без модального окна.
	connectBackground bool

	// Сериализация смены микрофона.
	micOpMu sync.Mutex
	micReq  atomic.Int64
}

// wakeRoomFeed неблокирующе будит цикл обновления ленты комнаты.
func (a *App) wakeRoomFeed() {
	if a == nil {
		return
	}
	select {
	case a.roomFeedWake <- struct{}{}:
	default:
	}
}

// wakeWatchPartyPoll неблокирующе будит цикл опроса Watch Party.
func (a *App) wakeWatchPartyPoll() {
	if a == nil {
		return
	}
	select {
	case a.wpPollWake <- struct{}{}:
	default:
	}
}

// roomFeedActive сообщает, есть ли смысл опрашивать ленту комнаты:
// только при активном подключении к Mumble и наличии P2P-менеджера.
func (a *App) roomFeedActive() bool {
	return a != nil && !a.closing.Load() && a.connectedAtomic.Load() && a.p2p != nil
}

func main() {
	debug.SetGCPercent(50)
	debug.SetMemoryLimit(120 * 1024 * 1024)
	cfg := LoadConfig()

	a := &App{
		cfg:            cfg,
		closedBranches: make(map[string]bool),
		roster:         emptyRoster(),
		chatHistory:    make(map[uint32][]ChatMessage),
		channelLocked:  make(map[uint32]bool),
		pendingUploads: make(map[string]*pendingUpload),
		pendingRows:    make(map[string]*chatMessageRow),
		fileCards:      make(map[string]*fileCardRuntime),
		wpSessions:     make(map[string]*watchPartyState),
		done:           make(chan struct{}),
		roomFeedWake:   make(chan struct{}, 1),
		wpPollWake:     make(chan struct{}, 1),
	}

	// Fyne: тёмная тема в цветах Discord.
	a.fyneApp = app.New()
	a.fyneApp.Settings().SetTheme(&discordTheme{Theme: theme.DarkTheme()})

	// Аудиодвижок и клиент Mumble.
	a.audio = NewAudioEngine()
	a.mumble = NewMumbleClient(a.audio)
	a.audio.SetResolver(a.mumble)
	a.audio.SetClient(a.mumble)
	a.audio.SetVoiceSettings(cfg.VoiceMode, cfg.VADSilenceDB, cfg.VADSpeechDB, cfg.VADHoldSec)
	a.audio.SetMasterOutputVolume(cfg.MasterOutputVolume)
	a.audio.SetSelfMuted(cfg.SelfMuted)
	a.audio.SetSelfDeafened(cfg.SelfDeafened)
	a.audio.SetPacketDurationMs(cfg.AudioPacketMs)
	a.audio.SetJitterBufferMs(cfg.JitterBufferMs)
	a.mumble.SetAudioBitrate(cfg.AudioBitrateKbps)
	a.mumble.SetAudioPacketMs(cfg.AudioPacketMs)
	a.mumble.SetForceTCPAudio(cfg.ForceTCPAudio)

	// Применяем сохранённые персональные громкости и мьюты.
	for nick, vol := range cfg.UserVolumes {
		a.audio.SetUserVolume(nick, vol)
	}
	for nick, muted := range cfg.UserMuted {
		a.audio.SetUserMuted(nick, muted)
	}

	// Менеджер трансляций ffmpeg/ffplay.
	a.streamer = NewStreamer()
	a.streamer.OnStreamExit = func(err error, logTail string) {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.handleStreamExit(err, logTail)
		})
	}
	a.streamer.OnAudioStreamExit = func(err error, logTail string) {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.handleAudioStreamExit(err, logTail)
		})
	}
	a.streamer.OnGeometryChange = a.queueStreamWindowGeometry
	a.streamer.OnViewerClosed = func(target string) {
		a.flushStreamWindowGeometry()
	}
	a.streamer.OnViewerExit = func(target string, err error, logTail string) {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.applyStreamWindowGeometry(a.cfg.StreamWindowGeometry, true)
			if err == nil {
				return
			}
			msg := fmt.Sprintf("Просмотр стрима «%s» завершился с ошибкой: %v", target, err)
			if logTail != "" {
				msg += "\n\n" + logTail
			}
			dialog.ShowInformation("Просмотр стрима", msg, a.win)
		})
	}
	a.streamer.OnAudioViewerClosed = func(target string) {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.refreshUserNodeByNick(target)
		})
	}
	a.streamer.OnAudioViewerExit = func(target string, err error, logTail string) {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			if err == nil {
				return
			}
			msg := fmt.Sprintf("Прослушивание аудиострима «%s» завершилось с ошибкой: %v", target, err)
			if logTail != "" {
				msg += "\n\n" + logTail
			}
			dialog.ShowInformation("Аудиотрансляция", msg, a.win)
		})
	}

	// Колбэки Mumble вызываются из фоновых горутин — все обновления UI только через fyne.Do.
	a.mumble.SetCallbacks(MumbleCallbacks{
		OnConnectionChange: func(connected bool, reason string) {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.handleConnectionChange(connected, reason)
			})
		},
		OnRosterChange: func() {
			if a.closing.Load() {
				return
			}
			r := a.mumble.CurrentRoster()
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.applyRoster(r)
			})
		},
		OnStatusMessage: func(text string, isError bool) {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.setStatusNote(text, isError)
			})
		},
		OnChatMessage: func(msg ChatMessage) {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.handleChatMessage(msg)
			})
		},
		OnSpeakingChange: func(session uint32, speaking bool) {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.refreshSpeakingRow(session)
			})
		},
		OnChannelCreated: func(channelID uint32, name, password string) {
			if a.closing.Load() {
				return
			}
			password = strings.TrimSpace(password)
			if password == "" || a.p2p == nil {
				return
			}
			a.p2p.SetChannelPassword(channelID, password)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if err := a.p2p.RegisterChannel(ctx, channelID, password); err != nil && !a.closing.Load() {
					fyne.Do(func() {
						if a.closing.Load() {
							return
						}
						a.setStatusNote("Не удалось включить защиту канала на сервере: "+err.Error(), true)
					})
				}
			}()
		},
	})

	// P2P-менеджер файлов: локальная раздача чанков и announce каждые 25 секунд.
	a.p2p = NewP2PManager()
	a.p2p.SetUnauthorizedHandler(func() {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.autoRegisterWithFileServer(true)
		})
	})
	a.syncP2PConfig()
	p2pStartErr := a.p2p.Start()

	a.buildUI()
	a.win.SetOnClosed(a.shutdown)
	if p2pStartErr != nil {
		a.notifyAfterStart("Файловый сервер", p2pStartErr)
	}
	// Возобновляем незавершённые загрузки, не поставленные на паузу.
	a.p2p.ResumeActiveDownloads()

	// Аудиоустройства запускаются лениво — при подключении к Mumble или
	// открытии окна настроек (syncAudioDevices). В простое они не активны.

	// Живые индикаторы (точка статуса, рамка VAD на аватаре).
	go a.uiTickerLoop()
	// Периодическое сохранение размеров окна и положений разделителей.
	go a.windowStateLoop()
	// Периодическое обновление числа сидов у файлов в открытом чате.
	go a.fileSeedsLoop()
	// Фоновая лента файлов комнаты с FileServer.
	go a.roomFeedLoop()
	// Фоновая синхронизация Watch Party через FileServer.
	go a.watchPartyPollLoop()
	// Проверка обновлений Bunker на GitHub при запуске.
	go a.startAutomaticUpdateCheck()

	// Авто-вход при старте, если включён в настройках.
	if cfg.AutoOnline {
		time.AfterFunc(600*time.Millisecond, func() {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				if a.cfg.AutoOnline && !a.connected && !a.connecting {
					a.startAutoConnect()
				}
			})
		})
	}

	a.win.ShowAndRun()
}

// notifyAfterStart показывает диалог ошибки после запуска цикла Fyne.
func (a *App) notifyAfterStart(title string, err error) {
	if err == nil {
		return
	}
	go func() {
		time.Sleep(700 * time.Millisecond)
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			dialog.ShowInformation(title, err.Error(), a.win)
		})
	}()
}

// uiTickerLoop обновляет живые индикаторы в UI-потоке.
func (a *App) uiTickerLoop() {
	ticker := time.NewTicker(80 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.refreshLiveIndicators()
		})
	}
}

// windowStateLoop раз в секунду сохраняет изменившиеся размеры окна и
// положения разделителей (в Fyne 2.8 у окна нет SetOnChanged).
func (a *App) windowStateLoop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.saveWindowState()
		})
	}
}

// saveWindowState сохраняет в config.json актуальные размеры основного окна
// (в том числе компактные, от 400×400) и положения всех разделителей.
func (a *App) saveWindowState() bool {
	changed := false
	if a.win != nil {
		if sz := a.win.Canvas().Size(); sz.Width >= 400 && sz.Height >= 400 {
			w, h := int(sz.Width), int(sz.Height)
			if a.cfg.WinWidth != w || a.cfg.WinHeight != h {
				a.cfg.WinWidth = w
				a.cfg.WinHeight = h
				changed = true
			}
		}
	}
	if a.mainSplit != nil {
		off := clampFloat(a.mainSplit.Offset, 0.12, 0.60)
		if a.cfg.SidebarOffset != off {
			a.cfg.SidebarOffset = off
			changed = true
		}
	}
	if a.sidebarSplit != nil {
		off := clampFloat(a.sidebarSplit.Offset, 0.50, 0.92)
		if a.cfg.UserPanelOffset != off {
			a.cfg.UserPanelOffset = off
			changed = true
		}
	}
	if a.chatSplit != nil {
		off := clampFloat(a.chatSplit.Offset, 0.35, 0.85)
		if a.cfg.ChatSplitOffset != off {
			a.cfg.ChatSplitOffset = off
			changed = true
		}
	}
	if changed {
		a.saveConfig()
	}
	return changed
}

// refreshLiveIndicators обновляет точку статуса и рамку активности голоса.
func (a *App) refreshLiveIndicators() {
	if a.selfAvatar == nil {
		return
	}
	online := a.connected
	speaking := a.audio.IsVoiceActive()
	if !a.lastOnlineSet || a.lastOnline != online || a.lastSpeaking != speaking {
		a.lastOnlineSet = true
		a.lastOnline = online
		a.lastSpeaking = speaking
		a.selfAvatar.SetOnline(online)
		a.selfAvatar.SetSpeaking(speaking)
	}
}

// ---------- Профиль (панель пользователя) ----------

// updateSelfPanel синхронизирует панель профиля и нижние кнопки с состоянием.
func (a *App) updateSelfPanel() {
	if a.selfNameLabel == nil {
		return
	}
	name := strings.TrimSpace(a.cfg.Nickname)
	if name == "" {
		name = "user"
	}
	if a.connected && a.roster != nil {
		if u, ok := a.roster.Users[a.roster.SelfSession]; ok && u.Name != "" {
			name = u.Name
		}
	}

	if a.selfNameLabel.Text != name {
		a.selfNameLabel.SetText(name)
	}
	a.selfAvatar.SetInitials(initialsOf(name))
	status := normalizeUserStatus(a.cfg.UserStatus)
	a.selfAvatar.SetStatus(status)

	statusText := userStatusText(status)
	statusImportance := widget.SuccessImportance
	if !a.connected {
		statusText = "Не в сети"
		statusImportance = widget.LowImportance
	} else {
		switch status {
		case UserStatusAFK:
			statusImportance = widget.WarningImportance
		case UserStatusDND:
			statusImportance = widget.DangerImportance
		}
	}
	if a.selfStatusLabel != nil {
		if a.selfStatusLabel.Text != statusText {
			a.selfStatusLabel.SetText(statusText)
		}
		if a.selfStatusLabel.Importance != statusImportance {
			a.selfStatusLabel.Importance = statusImportance
			a.selfStatusLabel.Refresh()
		}
	}
	a.lastOnlineSet = false
	a.refreshLiveIndicators()

	// 1. Кнопка мута микрофона.
	muted := a.audio.IsSelfMuted()
	if muted {
		a.selfMuteBtn.SetIcon("🔇")
		a.selfMuteBtn.SetActive(true)
	} else {
		a.selfMuteBtn.SetIcon("🎤")
		a.selfMuteBtn.SetActive(false)
	}

	// 2. Кнопка мута звука / наушников.
	deafened := a.audio.IsSelfDeafened()
	if deafened {
		a.selfDeafenBtn.SetIcon("🔕")
		a.selfDeafenBtn.SetActive(true)
	} else {
		a.selfDeafenBtn.SetIcon("🎧")
		a.selfDeafenBtn.SetActive(false)
	}

	// 3. Кнопка стрима экрана.
	if a.selfStreamBtn != nil {
		if a.streaming {
			a.selfStreamBtn.SetIcon("⏹")
			a.selfStreamBtn.SetActive(true)
		} else {
			a.selfStreamBtn.SetIcon("🖥")
			a.selfStreamBtn.SetActive(false)
		}
		if a.connected || a.streaming {
			a.selfStreamBtn.Enable()
		} else {
			a.selfStreamBtn.Disable()
		}
	}

	// 4. Кнопка отдельной аудиотрансляции.
	if a.selfAudioStreamBtn != nil {
		if a.streamingAudio {
			a.selfAudioStreamBtn.SetIcon("⏹")
			a.selfAudioStreamBtn.SetActive(true)
		} else {
			a.selfAudioStreamBtn.SetIcon("🎵")
			a.selfAudioStreamBtn.SetActive(false)
		}
		if a.connected || a.streamingAudio {
			a.selfAudioStreamBtn.Enable()
		} else {
			a.selfAudioStreamBtn.Disable()
		}
	}
}

// showQuickNickDialog открывает быстрое редактирование ника по правому клику на панель профиля.
func (a *App) showQuickNickDialog() {
	entry := widget.NewEntry()
	entry.SetText(a.cfg.Nickname)
	entry.SetPlaceHolder("user1")
	content := container.NewVBox(
		widget.NewLabel("Ваш ник (применится при следующем подключении):"),
		entry,
	)
	var dlg *dialog.ConfirmDialog
	entry.OnSubmitted = func(string) {
		if dlg != nil {
			dlg.Confirm()
		}
	}
	dlg = dialog.NewCustomConfirm("Ник", "Сохранить", "Отмена", content, func(ok bool) {
		if !ok {
			return
		}
		nick := strings.TrimSpace(entry.Text)
		if nick == "" {
			a.setStatusNote("Ошибка: ник не может быть пустым", true)
			return
		}
		a.cfg.Nickname = nick
		a.saveConfig()
		a.updateSelfPanel()
		if a.connected {
			a.setStatusNote("Новый ник применится после переподключения", false)
		}
	}, a.win)
	dlg.Show()
	a.win.Canvas().Focus(entry)
}

// setUserStatus применяет пользовательский статус: сохраняет его в конфиг,
// обновляет панель профиля и отправляет комментарий профиля в Mumble.
func (a *App) setUserStatus(status string) {
	status = normalizeUserStatus(status)
	a.cfg.UserStatus = status
	a.saveConfig()
	a.updateSelfPanel()
	go func() { _ = a.mumble.SetUserStatus(status) }()
}

// showStatusMenu открывает меню выбора пользовательского статуса
// с настоящими цветными кружками (canvas.Circle + canvas.Text).
func (a *App) showStatusMenu(pos fyne.Position) {
	var pop *widget.PopUp
	choose := func(status string) {
		if pop != nil {
			pop.Hide()
		}
		a.setUserStatus(status)
	}
	content := container.NewPadded(container.NewVBox(
		newStatusMenuItem("В сети", UserStatusOnline, func() { choose(UserStatusOnline) }),
		newStatusMenuItem("Отошёл", UserStatusAFK, func() { choose(UserStatusAFK) }),
		newStatusMenuItem("Не беспокоить", UserStatusDND, func() { choose(UserStatusDND) }),
	))
	pop = widget.NewPopUp(content, a.win.Canvas())
	pos.Y -= pop.MinSize().Height + 4
	if pos.Y < 0 {
		pos.Y = 0
	}
	pop.ShowAtPosition(pos)
}

// toggleSelfMute переключает локальный мьют микрофона.
func (a *App) toggleSelfMute() {
	muted := !a.audio.IsSelfMuted()
	a.audio.SetSelfMuted(muted)
	a.cfg.SelfMuted = muted
	a.saveConfig()
	a.updateSelfPanel()
}

// toggleSelfDeafen переключает полное глушение входящего звука.
func (a *App) toggleSelfDeafen() {
	deafened := !a.audio.IsSelfDeafened()
	a.audio.SetSelfDeafened(deafened)
	a.cfg.SelfDeafened = deafened
	a.saveConfig()
	a.updateSelfPanel()
}

// ---------- Микрофон ----------

// syncAudioDevices приводит активность аудиоустройств в соответствие с
// состоянием приложения: звук нужен только при подключении к Mumble или
// при открытом окне настроек. В простое устройства и контекст miniaudio
// не инициализируются/останавливаются.
func (a *App) syncAudioDevices() {
	if a == nil || a.audio == nil {
		return
	}
	want := !a.closing.Load() && (a.connected || a.settingsOpen)
	a.audioStateMu.Lock()
	if a.audioDesired == want {
		a.audioStateMu.Unlock()
		return
	}
	a.audioDesired = want
	if a.audioSyncing {
		a.audioStateMu.Unlock()
		return
	}
	a.audioSyncing = true
	a.audioStateMu.Unlock()
	go a.audioSyncLoop()
}

func (a *App) audioSyncLoop() {
	for {
		a.audioStateMu.Lock()
		want := a.audioDesired
		if want == a.audioApplied {
			a.audioSyncing = false
			a.audioStateMu.Unlock()
			return
		}
		a.audioStateMu.Unlock()

		if want {
			if !a.closing.Load() {
				a.startAudioDevices()
			}
		} else {
			a.stopAudioDevices()
		}

		a.audioStateMu.Lock()
		a.audioApplied = want
		if a.audioDesired == a.audioApplied {
			a.audioSyncing = false
			a.audioStateMu.Unlock()
			return
		}
		a.audioStateMu.Unlock()
	}
}

func (a *App) startAudioDevices() {
	if a.audio == nil {
		return
	}
	if !a.audio.HasPlayback() {
		if err := a.audio.StartPlayback(a.cfg.SelectedOutputDevice, a.cfg.OutputBufferMs); err != nil {
			a.showAudioError(err)
		}
	}
	if a.audio.InitError() == nil && !a.audio.HasCapture() {
		a.applyMicrophone(a.cfg.SelectedMic)
	}
}

func (a *App) stopAudioDevices() {
	if a.audio == nil {
		return
	}
	a.stopMicrophone()
	a.audio.StopPlayback()
}

// stopMicrophone отменяет отложенный запуск захвата и останавливает его.
func (a *App) stopMicrophone() {
	a.micReq.Add(1)
	a.micOpMu.Lock()
	if a.audio != nil {
		a.audio.StopCapture()
	}
	a.micOpMu.Unlock()
}

// applyMicrophone запускает захват с выбранного микрофона в фоне.
// Запросы сериализуются, применяется только последний выбор.
func (a *App) applyMicrophone(name string) {
	if a.audio.InitError() != nil {
		return
	}
	gen := a.micReq.Add(1)
	go func() {
		a.micOpMu.Lock()
		defer a.micOpMu.Unlock()
		if a.micReq.Load() != gen || a.closing.Load() {
			return
		}
		if err := a.audio.StartCapture(name); err != nil {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				dialog.ShowError(err, a.win)
			})
		}
	}()
}

// ---------- Конфигурация и завершение ----------

func (a *App) saveConfig() {
	_ = SaveConfig(a.cfg)
}

// applyStreamWindowGeometry обновляет сохранённую геометрию окна mpv и
// записывает config.json не чаще раза в 2 секунды (force — при закрытии окна).
func (a *App) applyStreamWindowGeometry(geom string, force bool) {
	geom = strings.TrimSpace(geom)
	if a.cfg == nil || geom == "" {
		return
	}
	changed := a.cfg.StreamWindowGeometry != geom
	if changed {
		a.cfg.StreamWindowGeometry = geom
	}
	if !force && (!changed || time.Since(a.streamGeomLastSave) < 2*time.Second) {
		return
	}
	a.streamGeomLastSave = time.Now()
	a.saveConfig()
}

// queueStreamWindowGeometry применяет геометрию окна mpv в UI-потоке.
func (a *App) queueStreamWindowGeometry(geom string) {
	if a == nil || a.closing.Load() {
		return
	}
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		a.applyStreamWindowGeometry(geom, false)
	})
}

// flushStreamWindowGeometry принудительно сохраняет геометрию при закрытии окна.
func (a *App) flushStreamWindowGeometry() {
	if a == nil || a.closing.Load() {
		return
	}
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		a.applyStreamWindowGeometry(a.cfg.StreamWindowGeometry, true)
	})
}

// shutdown корректно останавливает захват экрана, аудиодвижок и отключается от Mumble.
func (a *App) shutdown() {
	if !a.closing.CompareAndSwap(false, true) {
		return
	}
	if a.done != nil {
		close(a.done)
	}

	a.closeDownloadsWindow()
	a.closeSettings()
	if a.settingsWin != nil {
		a.settingsWin.Close()
		a.settingsWin = nil
	}
	if a.serverWin != nil {
		a.serverWin.Close()
		a.serverWin = nil
	}

	a.saveWindowState()
	a.applyStreamWindowGeometry(a.cfg.StreamWindowGeometry, true)
	a.cancelAutoReconnect()
	a.cancelPendingUploads()

	a.stopAllVideoPlayers("")

	if a.streamer != nil {
		a.streamer.StopStream()
		a.streamer.StopAudioStream()
		a.streamer.StopAllViewers()
		a.streamer.StopAllAudioViewers()
	}

	if a.p2p != nil {
		a.p2p.Stop()
	}
	a.torrentMu.Lock()
	tm := a.torrents
	a.torrents = nil
	a.torrentMu.Unlock()
	if tm != nil {
		tm.Close()
	}

	if a.mumble != nil {
		_ = a.mumble.SetStreamingStates(false, false)
		a.mumble.Disconnect()
	}

	if a.audio != nil {
		a.audio.Close()
	}
}

// uiParent возвращает актуальное родительское окно для диалогов.
func (a *App) uiParent() fyne.Window {
	if a.settingsWin != nil && a.settingsOpen {
		return a.settingsWin
	}
	return a.win
}
