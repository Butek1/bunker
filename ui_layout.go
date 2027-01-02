package main

import (
	"fmt"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

const (
	railWidth    float32 = 64
	sidebarWidth float32 = 260
)

// ---------- Построение интерфейса ----------

func (a *App) buildUI() {
	a.win = a.fyneApp.NewWindow("Bunker")
	a.win.Resize(fyne.NewSize(float32(a.cfg.WinWidth), float32(a.cfg.WinHeight)))
	a.win.CenterOnScreen()

	rail := container.New(fixedWidthLayout{railWidth}, a.buildServerRail())
	sidebar := a.buildSidebar()
	chatPanel := a.buildChatPanel()
	a.chatPanel = chatPanel
	workspace := a.buildWorkspace()

	// Вложенные HSplit: чат | правая панель действий, затем каналы | (чат + действия).
	a.chatSplit = container.NewHSplit(chatPanel, workspace)
	a.chatSplit.SetOffset(a.cfg.ChatSplitOffset)
	a.mainSplit = container.NewHSplit(sidebar, a.chatSplit)
	a.mainSplit.SetOffset(a.cfg.SidebarOffset)

	// Зоны слева направо: (A) панель серверов | (B) каналы и профиль | (C) чат комнаты | (D) действия и стримы.
	root := container.NewBorder(nil, nil, rail, nil, a.mainSplit)
	a.win.SetContent(root)

	// Перетаскивание файлов в область чата и вставка вложений из буфера.
	a.win.SetOnDropped(a.handleChatDrop)
	a.win.Canvas().AddShortcut(&fyne.ShortcutPaste{}, func(fyne.Shortcut) {
		if a.closing.Load() {
			return
		}
		a.tryPasteClipboardAttachment()
	})

	a.updateServerUI()
	a.updateSelfPanel()
	a.updateRoomButtons()
	a.updateStreamUI()
	a.showEmptySelection()
	a.updateStatus()
}

// buildSidebar строит зону B: заголовок сервера, дерево и панель профиля.
func (a *App) buildSidebar() fyne.CanvasObject {
	// Заголовок текущего сервера + кнопка «+» (создать комнату).
	a.sidebarTitle = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.sidebarTitle.Truncation = fyne.TextTruncateEllipsis
	a.createRoomBtn = widget.NewButton("+", func() { a.showCreateRoomDialog() })
	a.createRoomBtn.Importance = widget.LowImportance
	header := container.NewBorder(nil, nil, nil, a.createRoomBtn, container.NewPadded(a.sidebarTitle))
	headerArea := container.NewBorder(nil, hLine(discordServersBg), nil, nil, header)

	// Дерево комнат и участников.
	a.tree = widget.NewTree(
		func(uid widget.TreeNodeID) []widget.TreeNodeID { return a.treeChildren(uid) },
		func(uid widget.TreeNodeID) bool { return a.treeIsBranch(uid) },
		func(branch bool) fyne.CanvasObject {
			return newNodeRow()
		},
		func(uid widget.TreeNodeID, branch bool, o fyne.CanvasObject) {
			row, ok := o.(*nodeRow)
			if !ok {
				return
			}
			row.app = a
			row.tree = a.tree
			row.uid = uid
			text, dotColor, showDot, speaking := a.nodeRowData(uid)
			row.SetRow(text, dotColor, showDot, speaking)
		},
	)
	a.tree.OnSelected = func(uid widget.TreeNodeID) {
		a.applySelection(uid)
	}
	a.tree.OnUnselected = func(uid widget.TreeNodeID) {
		if a.selectedID == uid {
			a.applySelection("")
		}
	}
	a.tree.OnBranchClosed = func(uid widget.TreeNodeID) {
		a.closedBranches[uid] = true
	}
	a.tree.OnBranchOpened = func(uid widget.TreeNodeID) {
		delete(a.closedBranches, uid)
	}

	// VSplit позволяет мышкой менять высоту панели профиля.
	treeArea := container.NewBorder(nil, nil, nil, nil, a.tree)
	userPanel := a.buildUserPanel()
	a.sidebarSplit = container.NewVSplit(treeArea, userPanel)
	a.sidebarSplit.SetOffset(a.cfg.UserPanelOffset)

	return coloredPanel(discordChannelsBg, container.NewBorder(headerArea, nil, nil, nil, a.sidebarSplit))
}

// buildUserPanel строит нижнюю панель профиля (#232428):
// верхний ряд — аватар, ник и статус; нижний ряд — 5 крупных кнопок управления.
func (a *App) buildUserPanel() fyne.CanvasObject {
	a.selfAvatar = newAvatarWidget(initialsOf(a.cfg.Nickname), 42, true)
	a.selfAvatar.SetStatus(a.cfg.UserStatus)
	a.selfAvatar.SetOnTap(func(e *fyne.PointEvent) {
		a.showStatusMenu(e.AbsolutePosition)
	})
	a.selfNameLabel = widget.NewLabelWithStyle(a.cfg.Nickname, fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.selfNameLabel.Truncation = fyne.TextTruncateEllipsis

	a.selfStatusLabel = widget.NewLabel("Не в сети")
	a.selfStatusLabel.Importance = widget.LowImportance
	a.selfStatusLabel.SizeName = theme.SizeNameCaptionText
	a.selfStatusLabel.Truncation = fyne.TextTruncateEllipsis

	nickBox := container.NewVBox(a.selfNameLabel, a.selfStatusLabel)

	// Левый клик по блоку пользователя (как и по аватару) открывает меню смены статуса,
	// правый клик — быстрое редактирование ника.
	userBlock := container.NewBorder(nil, nil, container.NewCenter(a.selfAvatar), nil, nickBox)
	userRow := newTapArea(userBlock, func(e *fyne.PointEvent) {
		a.showStatusMenu(e.AbsolutePosition)
	}, func(*fyne.PointEvent) {
		a.showQuickNickDialog()
	})

	// Нижний ряд: 5 крупных кнопок (высота 40px, размер иконки 20px).
	a.selfMuteBtn = newActionIconBtn("🎤", 40, 20, func() { a.toggleSelfMute() })
	a.selfDeafenBtn = newActionIconBtn("🎧", 40, 20, func() { a.toggleSelfDeafen() })
	a.selfStreamBtn = newActionIconBtn("🖥", 40, 20, func() { a.toggleStream() })
	a.selfStreamBtn.Disable()
	a.selfAudioStreamBtn = newActionIconBtn("🎵", 40, 20, func() { a.toggleAudioStream() })
	a.selfAudioStreamBtn.Disable()
	a.settingsBtn = newActionIconBtn("⚙", 40, 20, func() { a.openSettings("") })

	buttonsRow := container.NewGridWithColumns(5,
		a.selfMuteBtn,
		a.selfDeafenBtn,
		a.selfStreamBtn,
		a.selfAudioStreamBtn,
		a.settingsBtn,
	)

	stack := container.NewVBox(userRow, container.NewPadded(buttonsRow))
	panel := coloredPanel(discordUserBg, container.NewPadded(stack))
	return container.NewBorder(hLine(discordServersBg), nil, nil, nil, panel)
}

// buildWorkspace строит зону C: заголовок, карточки сервера/стрима/действий и статус.
func (a *App) buildWorkspace() fyne.CanvasObject {
	a.selTitle = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.selTitle.SizeName = theme.SizeNameHeadingText
	a.selTitle.Truncation = fyne.TextTruncateEllipsis
	a.selSubtitle = mutedLabel("")
	a.selSubtitle.Truncation = fyne.TextTruncateEllipsis
	header := container.NewBorder(nil, hLine(discordCardBorder), nil, nil,
		container.NewPadded(container.NewVBox(a.selTitle, a.selSubtitle)))

	// Карточка сервера: имя, адреса, подключение, авто-вход.
	a.serverNameLabel = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.serverNameLabel.Truncation = fyne.TextTruncateEllipsis
	a.serverAddrLabel = mutedLabel("")
	a.serverAddrLabel.Truncation = fyne.TextTruncateEllipsis
	a.autoCheck = widget.NewCheck("Авто-вход", func(checked bool) {
		a.cfg.AutoOnline = checked
		a.saveConfig()
	})
	a.autoCheck.SetChecked(a.cfg.AutoOnline)
	a.connectBtn = widget.NewButton("Войти в сеть", func() { a.onConnectClick() })
	a.connectBtn.Importance = widget.HighImportance
	connectBox := container.NewVBox(a.connectBtn, a.autoCheck)
	serverCard := makeCard(container.NewVBox(
		cardTitle("Сервер"),
		container.NewBorder(nil, nil, nil, connectBox, container.NewVBox(a.serverNameLabel, a.serverAddrLabel)),
	))

	// Карточка трансляции экрана и отдельной аудиотрансляции.
	a.streamStatusLabel = mutedLabel("Стрим не запущен")
	a.streamStatusLabel.Wrapping = fyne.TextWrapWord
	a.streamBtn = widget.NewButton("Начать стрим экрана", func() { a.toggleStream() })
	a.streamBtn.Importance = widget.HighImportance
	a.audioStreamStatusLabel = mutedLabel("Аудиотрансляция не запущена")
	a.audioStreamStatusLabel.Wrapping = fyne.TextWrapWord
	a.audioStreamBtn = widget.NewButton("Начать аудиотрансляцию", func() { a.toggleAudioStream() })
	a.audioStreamBtn.Importance = widget.HighImportance
	a.streamSettingsBtn = widget.NewButton("⚙ Настройки стрима", func() { a.openSettings("stream") })
	a.streamSettingsBtn.Importance = widget.LowImportance
	streamCard := makeCard(container.NewVBox(
		cardTitle("Трансляции"),
		a.streamStatusLabel,
		a.streamBtn,
		a.audioStreamStatusLabel,
		a.audioStreamBtn,
		a.streamSettingsBtn,
	))

	// Карточка действий для выбранной комнаты/участника.
	a.joinBtn = widget.NewButton("Войти в комнату", func() { a.joinSelectedRoom() })
	a.joinBtn.Importance = widget.HighImportance
	a.leaveBtn = widget.NewButton("Выйти из комнаты", func() { a.leaveRoom() })
	a.leaveBtn.Importance = widget.MediumImportance
	a.roomDesc = mutedLabel("")
	a.roomDesc.Wrapping = fyne.TextWrapWord
	a.roomPanel = container.NewVBox(a.roomDesc, a.joinBtn, a.leaveBtn)

	a.selAvatar = newAvatarWidget("?", 44, false)
	a.selUserLabel = widget.NewLabelWithStyle("", fyne.TextAlignLeading, fyne.TextStyle{Bold: true})
	a.selUserLabel.Truncation = fyne.TextTruncateEllipsis
	a.muteBtn = widget.NewButton("Заглушить", func() { a.toggleMuteSelected() })
	a.muteBtn.Importance = widget.MediumImportance
	a.watchBtn = widget.NewButton("Смотреть видео", func() {
		if a.selectedUser != nil {
			a.toggleWatchStream(a.selectedUser.Name)
		}
	})
	a.watchBtn.Importance = widget.HighImportance
	a.watchBtn.Disable()
	a.listenBtn = widget.NewButton("Слушать аудиострим", func() {
		if a.selectedUser != nil {
			a.toggleListenAudio(a.selectedUser.Name)
		}
	})
	a.listenBtn.Importance = widget.HighImportance
	a.listenBtn.Disable()

	a.volLabel = widget.NewLabel("Громкость: 100%")
	a.volSlider = widget.NewSlider(0, 200)
	a.volSlider.Step = 1
	a.volSlider.OnChanged = a.onVolumeChanged
	a.volSlider.OnChangeEnded = a.onVolumeChangeEnded

	userHint := mutedLabel("Локальная громкость и мьют применяются сразу.")
	userHint.Truncation = fyne.TextTruncateEllipsis
	userHead := container.NewBorder(nil, nil, container.NewCenter(a.selAvatar), nil,
		container.NewVBox(a.selUserLabel, userHint))
	a.userPanel = container.NewVBox(
		userHead,
		a.volLabel,
		a.volSlider,
		a.muteBtn,
		a.watchBtn,
		a.listenBtn,
	)

	a.selHint = mutedLabel("")
	a.selHint.Wrapping = fyne.TextWrapWord
	selStack := container.NewVBox(a.selHint, a.roomPanel, a.userPanel)
	selectionCard := makeCard(container.NewVBox(cardTitle("Действия"), selStack))

	content := container.NewVBox(serverCard, streamCard, selectionCard)
	scroll := container.NewVScroll(container.NewPadded(content))

	// Нижняя строка статуса.
	a.statusLabel = widget.NewLabel("Не в сети")
	a.statusLabel.Truncation = fyne.TextTruncateEllipsis
	a.downloadsBtn = a.newDownloadsButton()
	a.downloadsBtnText = "Загрузки"
	statusBar := container.NewBorder(hLine(discordCardBorder), nil, nil, container.NewPadded(a.downloadsBtn),
		container.NewPadded(a.statusLabel))

	return coloredPanel(discordMainBg, container.NewBorder(header, statusBar, nil, nil, scroll))
}

// ---------- Обновление элементов интерфейса ----------

// updateServerUI обновляет заголовки, панель серверов и карточку сервера.
func (a *App) updateServerUI() {
	a.syncP2PConfig()
	srv := a.activeServer()
	name := srv.Name
	if name == "" {
		name = "Сервер"
	}
	if a.sidebarTitle != nil {
		a.sidebarTitle.SetText(name)
	}
	if a.serverNameLabel != nil {
		a.serverNameLabel.SetText(name)
	}
	if a.serverAddrLabel != nil {
		a.serverAddrLabel.SetText(fmt.Sprintf("Mumble: %s  ·  MediaMTX: %s", srv.MumbleAddr, srv.MediaMTXIP))
	}
	a.rebuildServerRail()
	a.updateConnectButton()
	a.updateStatus()
}

// updateConnectButton синхронизирует кнопку подключения с состоянием.
func (a *App) updateConnectButton() {
	if a.connectBtn == nil {
		return
	}
	switch {
	case a.disconnecting:
		a.connectBtn.SetText("Выход…")
		a.connectBtn.Importance = widget.MediumImportance
		a.connectBtn.Disable()
	case a.connecting:
		a.connectBtn.SetText("Подключение…")
		a.connectBtn.Importance = widget.MediumImportance
		a.connectBtn.Disable()
	case a.connected:
		a.connectBtn.SetText("Выйти из сети")
		a.connectBtn.Importance = widget.DangerImportance
		a.connectBtn.Enable()
	default:
		a.connectBtn.SetText("Войти в сеть")
		a.connectBtn.Importance = widget.HighImportance
		a.connectBtn.Enable()
	}
	a.connectBtn.Refresh()
}

// updateStatus обновляет нижнюю строку статуса.
func (a *App) updateStatus() {
	if a.statusLabel == nil {
		return
	}
	srv := a.activeServer()
	var base string
	switch {
	case a.disconnecting:
		base = "Отключение…"
	case a.connecting:
		base = "Подключение к " + srv.MumbleAddr + "…"
	case !a.connected:
		base = "Не в сети"
		if srv.Name != "" {
			base += "  ·  " + srv.Name
		}
	default:
		name := strings.TrimSpace(a.cfg.Nickname)
		room := "В сети (свободны)"
		if a.roster != nil {
			if u, ok := a.roster.Users[a.roster.SelfSession]; ok {
				name = u.Name
				if u.ChannelID != 0 {
					if ch, exists := a.findChannel(u.ChannelID); exists {
						room = ch.Name
					}
				}
			}
		}
		base = fmt.Sprintf("В сети: %s  ·  Комната: %s", name, room)
	}

	text := base
	importance := widget.MediumImportance
	if a.statusNote != "" {
		text = base + "  ·  " + a.statusNote
		if a.statusNoteErr {
			importance = widget.DangerImportance
		}
	}
	a.statusLabel.Importance = importance
	a.statusLabel.SetText(text)
	a.statusLabel.Refresh()
}

// updateStreamUI синхронизирует кнопки и подписи трансляции экрана и аудио.
func (a *App) updateStreamUI() {
	if a.streamBtn == nil {
		return
	}
	if a.streaming {
		a.streamBtn.SetText("Остановить стрим экрана")
		a.streamBtn.Importance = widget.DangerImportance
		txt := "● Стрим: " + a.streamURL
		if !a.connected {
			txt += "  (Mumble не подключён — друзья не видят статус)"
		}
		a.streamStatusLabel.SetText(txt)
	} else {
		a.streamBtn.SetText("Начать стрим экрана")
		a.streamBtn.Importance = widget.HighImportance
		a.streamStatusLabel.SetText("Стрим не запущен")
	}
	a.streamBtn.Refresh()

	if a.audioStreamBtn != nil {
		if a.streamingAudio {
			a.audioStreamBtn.SetText("Остановить аудиотрансляцию")
			a.audioStreamBtn.Importance = widget.DangerImportance
			txt := "● Аудио: " + a.audioStreamURL
			if !a.connected {
				txt += "  (Mumble не подключён — друзья не видят статус)"
			}
			a.audioStreamStatusLabel.SetText(txt)
		} else {
			a.audioStreamBtn.SetText("Начать аудиотрансляцию")
			a.audioStreamBtn.Importance = widget.HighImportance
			a.audioStreamStatusLabel.SetText("Аудиотрансляция не запущена")
		}
		a.audioStreamBtn.Refresh()
	}
	a.updateSelfPanel()
}

// updateUserControls обновляет карточку выбранного участника.
func (a *App) updateUserControls() {
	u := a.selectedUser
	if u == nil {
		return
	}
	if a.audio.IsUserMuted(u.Name) {
		a.muteBtn.SetText("Включить звук")
	} else {
		a.muteBtn.SetText("Заглушить")
	}
	vol := a.audio.UserVolume(u.Name)
	a.updatingUI = true
	a.volSlider.SetValue(float64(vol))
	a.updatingUI = false
	a.volLabel.SetText(fmt.Sprintf("Громкость: %d%%", vol))
	a.selUserLabel.SetText(a.userLabel(*u))
	a.selAvatar.SetInitials(initialsOf(u.Name))
	a.selAvatar.SetOnline(true)
	a.selAvatar.SetStatus(u.Status)
	watching := a.streamer != nil && a.streamer.IsWatching(u.Name)
	if watching {
		a.watchBtn.SetText("Закрыть видео")
	} else {
		a.watchBtn.SetText("Смотреть видео")
	}
	if u.StreamingVideo || watching {
		a.watchBtn.Enable()
	} else {
		a.watchBtn.Disable()
	}
	a.watchBtn.Refresh()

	listening := a.streamer != nil && a.streamer.IsListeningAudio(u.Name)
	if listening {
		a.listenBtn.SetText("Остановить прослушивание")
	} else {
		a.listenBtn.SetText("Слушать аудиострим")
	}
	if u.StreamingAudio || listening {
		a.listenBtn.Enable()
	} else {
		a.listenBtn.Disable()
	}
	a.listenBtn.Refresh()
	a.muteBtn.Refresh()
}

// updateRoomButtons включает/выключает кнопки комнат по состоянию подключения.
func (a *App) updateRoomButtons() {
	if a.createRoomBtn != nil {
		if a.connected {
			a.createRoomBtn.Enable()
		} else {
			a.createRoomBtn.Disable()
		}
	}
	if a.joinBtn == nil {
		return
	}
	if a.connected && a.selectedIsRoom && a.selectedRoom != "" {
		a.joinBtn.Enable()
	} else {
		a.joinBtn.Disable()
	}
	if a.connected && a.selfInChannel() {
		a.leaveBtn.Enable()
	} else {
		a.leaveBtn.Disable()
	}
}
