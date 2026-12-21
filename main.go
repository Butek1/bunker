package main

import (
	"fmt"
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

// App — состояние и графический интерфейс MiniDiscord.
type App struct {
	fyneApp fyne.App
	win     fyne.Window

	cfg      *Config
	mumble   *MumbleClient
	audio    *AudioEngine
	streamer *Streamer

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

	// Зона B (низ): панель профиля.
	selfAvatar      *avatarWidget
	selfNickBtn     *widget.Button
	selfStatusLabel *widget.Label
	selfRoomLabel   *widget.Label
	selfMuteBtn     *widget.Button
	selfDeafenBtn   *widget.Button
	settingsBtn     *widget.Button
	lastOnline      bool
	lastSpeaking    bool
	lastOnlineSet   bool

	// Зона C: рабочая область.
	selTitle          *widget.Label
	selSubtitle       *widget.Label
	serverNameLabel   *widget.Label
	serverAddrLabel   *widget.Label
	connectBtn        *widget.Button
	autoCheck         *widget.Check
	streamBtn         *widget.Button
	streamSettingsBtn *widget.Button
	streamStatusLabel *widget.Label
	statusLabel       *widget.Label
	selHint           *widget.Label
	selAvatar         *avatarWidget
	selUserLabel      *widget.Label
	userPanel         *fyne.Container
	roomPanel         *fyne.Container
	roomDesc          *widget.Label
	muteBtn           *widget.Button
	watchBtn          *widget.Button
	volSlider         *widget.Slider
	volLabel          *widget.Label
	joinBtn           *widget.Button
	leaveBtn          *widget.Button
	createRoomBtn     *widget.Button

	// Единое окно «Настройки».
	settingsWin     fyne.Window
	settingsOpen    bool
	settingsDone    chan struct{}
	settingsSection string
	settingsRight   *fyne.Container
	settingsScroll  *container.Scroll
	settingsPages   map[string]fyne.CanvasObject
	settingsNavBtns map[string]*widget.Button
	micSelect       *widget.Select
	micRefreshBtn   *widget.Button
	modeSelect      *widget.Select
	listenCheck     *widget.Check
	vuMeter         *VUMeter
	silenceSlider   *widget.Slider
	speechSlider    *widget.Slider
	holdSlider      *widget.Slider
	silenceLabel    *widget.Label
	speechLabel     *widget.Label
	holdLabel       *widget.Label
	outSelect       *widget.Select
	outRefreshBtn   *widget.Button
	masterSlider    *widget.Slider
	masterLabel     *widget.Label
	bufferSlider    *widget.Slider
	bufferLabel     *widget.Label
	streamEncSelect *widget.Select
	streamFPSSlider *widget.Slider
	streamBitSlider *widget.Slider
	streamFPSLabel  *widget.Label
	streamBitLabel  *widget.Label

	// Состояние.
	connected     bool
	connecting    bool
	disconnecting bool
	streaming     bool
	streamURL     string
	closing       atomic.Bool

	// Сообщение в строке статуса (успех/ошибка действия).
	statusNote      string
	statusNoteErr   bool
	pendingJoinNote string

	// Переподключение к новому активному серверу после отключения.
	pendingConnectAfterDisconnect bool

	// Сериализация смены микрофона.
	micOpMu sync.Mutex
	micReq  atomic.Int64
}

// nodeLabel — подпись узла дерева. Реализует Tappable и SecondaryTappable,
// поэтому поддерживает выбор по левому клику и контекстное меню по правому.
type nodeLabel struct {
	*widget.Label
	tree *widget.Tree
	app  *App
	uid  string
}

func (l *nodeLabel) Tapped(*fyne.PointEvent) {
	if l.tree != nil && l.uid != "" {
		l.tree.Select(l.uid)
	}
}

func (l *nodeLabel) TappedSecondary(e *fyne.PointEvent) {
	if l.app != nil && l.uid != "" {
		l.app.showContextMenu(l.uid, e.AbsolutePosition)
	}
}

func main() {
	cfg := LoadConfig()

	a := &App{
		cfg:            cfg,
		closedBranches: make(map[string]bool),
		roster:         emptyRoster(),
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
	a.streamer.OnViewerExit = func(target string, err error, logTail string) {
		if err == nil || a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			msg := fmt.Sprintf("Просмотр стрима «%s» завершился с ошибкой: %v", target, err)
			if logTail != "" {
				msg += "\n\n" + logTail
			}
			dialog.ShowInformation("Просмотр стрима", msg, a.win)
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
	})

	a.buildUI()
	a.win.SetOnClosed(a.shutdown)

	// Запуск воспроизведения и захвата микрофона.
	if err := a.audio.InitError(); err != nil {
		a.notifyAfterStart("Аудио", err)
	} else {
		if err := a.audio.StartPlayback(cfg.SelectedOutputDevice, cfg.OutputBufferMs); err != nil {
			a.notifyAfterStart("Воспроизведение звука", err)
		}
		a.applyMicrophone(cfg.SelectedMic)
	}

	// Живые индикаторы (точка статуса, рамка VAD на аватаре).
	go a.uiTickerLoop()

	// Авто-вход при старте, если включён в настройках.
	if cfg.AutoOnline {
		time.AfterFunc(600*time.Millisecond, func() {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				if a.cfg.AutoOnline && !a.connected && !a.connecting {
					a.startConnect()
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

// updateSelfPanel синхронизирует панель профиля с конфигом и ростором.
func (a *App) updateSelfPanel() {
	if a.selfNickBtn == nil {
		return
	}
	name := strings.TrimSpace(a.cfg.Nickname)
	if name == "" {
		name = "user"
	}
	room := ""
	if a.connected {
		if a.roster != nil {
			if u, ok := a.roster.Users[a.roster.SelfSession]; ok {
				if u.Name != "" {
					name = u.Name
				}
				if u.ChannelID != 0 {
					if ch, exists := a.findChannel(u.ChannelID); exists {
						room = ch.Name
					}
				}
			}
		}
	}

	if a.selfNickBtn.Text != name {
		a.selfNickBtn.SetText(name)
	}
	a.selfAvatar.SetInitials(initialsOf(name))
	status := normalizeUserStatus(a.cfg.UserStatus)
	a.selfAvatar.SetStatus(status)

	// Подпись под ником: статус («В сети» / «Отошёл» / «Не беспокоить»)
	// и, если мы в комнате, её название.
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
	if a.selfRoomLabel != nil {
		if a.selfRoomLabel.Text != room {
			a.selfRoomLabel.SetText(room)
		}
		if room == "" {
			a.selfRoomLabel.Hide()
		} else {
			a.selfRoomLabel.Show()
		}
	}
	a.lastOnlineSet = false
	a.refreshLiveIndicators()

	// Кнопки микрофона/наушников.
	muted := a.audio.IsSelfMuted()
	deafened := a.audio.IsSelfDeafened()
	if muted {
		a.selfMuteBtn.SetText("🔇")
		a.selfMuteBtn.Importance = widget.DangerImportance
	} else {
		a.selfMuteBtn.SetText("🎤")
		a.selfMuteBtn.Importance = widget.LowImportance
	}
	a.selfMuteBtn.Refresh()
	if deafened {
		a.selfDeafenBtn.SetText("🔕")
		a.selfDeafenBtn.Importance = widget.DangerImportance
	} else {
		a.selfDeafenBtn.SetText("🎧")
		a.selfDeafenBtn.Importance = widget.LowImportance
	}
	a.selfDeafenBtn.Refresh()
}

// showQuickNickDialog открывает быстрое редактирование ника по клику на панель профиля.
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

// showStatusMenu открывает меню выбора пользовательского статуса.
func (a *App) showStatusMenu(pos fyne.Position) {
	menu := fyne.NewMenu("",
		fyne.NewMenuItem("🟢 В сети", func() { a.setUserStatus(UserStatusOnline) }),
		fyne.NewMenuItem("🟡 Отошёл", func() { a.setUserStatus(UserStatusAFK) }),
		fyne.NewMenuItem("⛔ Не беспокоить", func() { a.setUserStatus(UserStatusDND) }),
	)
	pop := widget.NewPopUpMenu(menu, a.win.Canvas())
	// Открываем меню над аватаром (панель профиля находится у нижнего края окна).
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

// shutdown корректно останавливает захват экрана, аудиодвижок и отключается от Mumble.
func (a *App) shutdown() {
	if !a.closing.CompareAndSwap(false, true) {
		return
	}

	// Закрываем окно настроек (выключает локальную прослушку).
	a.closeSettings()
	// Скрытое окно настроек остаётся в списке окон Fyne, и без его закрытия
	// цикл приложения не завершится после закрытия главного окна.
	if a.settingsWin != nil {
		a.settingsWin.Close()
		a.settingsWin = nil
	}

	// Сохраняем настройки и размер окна.
	if a.win != nil {
		if sz := a.win.Canvas().Size(); sz.Width >= 640 && sz.Height >= 480 {
			a.cfg.WinWidth = int(sz.Width)
			a.cfg.WinHeight = int(sz.Height)
		}
	}
	a.saveConfig()

	// Останавливаем ffmpeg и все окна ffplay.
	if a.streamer != nil {
		a.streamer.StopStream()
		a.streamer.StopAllViewers()
	}

	// Снимаем статус стрима и отключаемся от Mumble.
	if a.mumble != nil {
		_ = a.mumble.SetStreamingStatus(false)
		a.mumble.Disconnect()
	}

	// Останавливаем аудио (микрофон и воспроизведение).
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
