package main

import (
	"errors"
	"fmt"
	"image/color"
	"net"
	"strconv"
	"strings"
	"time"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/layout"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
)

// ---------- Серверы (зона A) ----------

func (a *App) serverIndexByID(id string) int {
	for i := range a.cfg.Servers {
		if a.cfg.Servers[i].ID == id {
			return i
		}
	}
	return -1
}

func (a *App) activeServerIndex() int {
	if len(a.cfg.Servers) == 0 {
		return -1
	}
	if idx := a.serverIndexByID(a.cfg.ActiveServerID); idx >= 0 {
		return idx
	}
	return 0
}

// activeServer возвращает копию активного сервера.
func (a *App) activeServer() ServerEntry {
	idx := a.activeServerIndex()
	if idx < 0 {
		return ServerEntry{
			Name:           "Сервер",
			MumbleAddr:     a.cfg.MumbleAddr,
			MediaMTXIP:     a.cfg.MediaMTXIP,
			FileServerPort: 8443,
		}
	}
	return a.cfg.Servers[idx]
}

func (a *App) newServerID() string {
	base := "srv-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	id := base
	for n := 2; a.serverIndexByID(id) >= 0; n++ {
		id = base + "-" + strconv.Itoa(n)
	}
	return id
}

// buildServerRail строит зону A: панель серверов (#1E1F22), кнопки «+» и «✎».
func (a *App) buildServerRail() fyne.CanvasObject {
	a.railList = container.NewVBox()

	a.addServerBtn = newRailButton("+", discordGreen, func() { a.showServerDialog(nil) }, nil)
	a.editServerBtn = newRailButton("✎", discordIconBg, func() {
		srv := a.activeServer()
		a.showServerDialog(&srv)
	}, nil)

	bottom := container.NewPadded(container.NewVBox(
		hLine(discordChannelsBg),
		container.NewCenter(a.addServerBtn),
		container.NewCenter(a.editServerBtn),
	))
	listScroll := container.NewVScroll(container.NewPadded(a.railList))
	return coloredPanel(discordServersBg, container.NewBorder(nil, bottom, nil, nil, listScroll))
}

// rebuildServerRail пересоздаёт кнопки серверов (инициалы, активный акцент).
func (a *App) rebuildServerRail() {
	if a.railList == nil {
		return
	}
	items := make([]fyne.CanvasObject, 0, len(a.cfg.Servers))
	for _, srv := range a.cfg.Servers {
		s := srv
		active := s.ID == a.cfg.ActiveServerID
		bg := color.Color(discordIconBg)
		if active {
			bg = discordBlurple
		}
		btn := newRailButton(initialsOf(s.Name), bg,
			func() { a.selectServer(s.ID) },
			func(e *fyne.PointEvent) { a.showServerContextMenu(s.ID, e.AbsolutePosition) },
		)

		// Белый индикатор слева у активного сервера.
		ind := canvas.NewRectangle(color.Transparent)
		ind.CornerRadius = 2
		ind.SetMinSize(fyne.NewSize(4, 28))
		if active {
			ind.FillColor = color.White
		}
		indArea := container.NewGridWrap(fyne.NewSize(10, 44), container.NewCenter(ind))
		row := container.NewBorder(nil, nil, indArea, nil, container.NewCenter(btn))
		items = append(items, row)
	}
	a.railList.Objects = items
	a.railList.Refresh()
}

// selectServer переключает активный сервер и подключается к нему.
func (a *App) selectServer(id string) {
	idx := a.serverIndexByID(id)
	if idx < 0 {
		return
	}
	if id == a.cfg.ActiveServerID {
		if !a.connected && !a.connecting && !a.disconnecting {
			a.cancelAutoReconnect()
			a.connectBackground = false
			a.startConnect()
		}
		return
	}
	if a.connecting || a.disconnecting {
		a.setStatusNote("Дождитесь завершения подключения", true)
		return
	}

	a.cancelAutoReconnect()
	s := &a.cfg.Servers[idx]
	a.cfg.ActiveServerID = s.ID
	a.cfg.MumbleAddr = s.MumbleAddr
	a.cfg.MediaMTXIP = s.MediaMTXIP
	a.saveConfig()

	a.statusNote = ""
	a.statusNoteErr = false
	a.pendingJoinNote = ""
	a.updateServerUI()
	a.dropSelection()
	a.updateRoomButtons()

	if a.connected {
		// Сначала корректно отключаемся от старого сервера,
		// затем handleConnectionChange запустит подключение к новому.
		a.pendingConnectAfterDisconnect = true
		a.disconnecting = true
		a.updateConnectButton()
		a.updateStatus()
		if !a.mumble.Disconnect() {
			a.handleConnectionChange(false, "")
		}
		return
	}
	a.connectBackground = false
	a.startConnect()
}

// showServerDialog открывает широкое окно добавления (existing == nil)
// или изменения сервера. В отличие от модального диалога Fyne, это отдельное
// окно ОС, которое пользователь может свободно растягивать по ширине и высоте.
func (a *App) showServerDialog(existing *ServerEntry) {
	if a.closing.Load() {
		return
	}
	isEdit := existing != nil

	title := "Добавить сервер — Bunker"
	if isEdit {
		title = "Изменить сервер — Bunker"
	}

	// Закрываем предыдущее окно сервера, если оно уже открыто.
	if a.serverWin != nil {
		old := a.serverWin
		a.serverWin = nil
		old.Close()
	}

	winW := a.cfg.ServerWinW
	winH := a.cfg.ServerWinH
	if winW < 480 {
		winW = 680
	}
	if winH < 320 {
		winH = 600
	}
	w := a.fyneApp.NewWindow(title)
	a.serverWin = w
	w.SetFixedSize(false)
	w.Resize(fyne.NewSize(float32(winW), float32(winH)))
	w.SetOnClosed(func() {
		if sz := w.Canvas().Size(); sz.Width >= 480 && sz.Height >= 320 {
			nw, nh := int(sz.Width), int(sz.Height)
			if a.cfg.ServerWinW != nw || a.cfg.ServerWinH != nh {
				a.cfg.ServerWinW = nw
				a.cfg.ServerWinH = nh
				a.saveConfig()
			}
		}
		if a.serverWin == w {
			a.serverWin = nil
		}
	})

	inviteEntry := widget.NewEntry()
	inviteEntry.SetPlaceHolder("md://IP:64738:8554:8443/INV-XXXX")
	inviteCodeEntry := widget.NewEntry()
	inviteCodeEntry.SetPlaceHolder("INV-XXXX")
	nickEntry := widget.NewEntry()
	nickEntry.SetPlaceHolder("Например: user1")
	nickEntry.SetText(a.cfg.Nickname)
	nameEntry := widget.NewEntry()
	nameEntry.SetPlaceHolder("Например: Домашний")
	addrEntry := widget.NewEntry()
	addrEntry.SetPlaceHolder("127.0.0.1:64738")
	mediaEntry := widget.NewEntry()
	mediaEntry.SetPlaceHolder("127.0.0.1:8554")
	authEntry := widget.NewEntry()
	authEntry.SetPlaceHolder("user:pass (необязательно)")
	mumblePassEntry := widget.NewEntry()
	mumblePassEntry.SetPlaceHolder("Пароль Mumble (необязательно)")
	filePortEntry := widget.NewEntry()
	filePortEntry.SetPlaceHolder("8443")
	fileTokenEntry := widget.NewEntry()
	fileTokenEntry.SetPlaceHolder("X-Auth-Token")

	if isEdit {
		nameEntry.SetText(existing.Name)
		addrEntry.SetText(existing.MumbleAddr)
		mediaEntry.SetText(existing.MediaMTXIP)
		authEntry.SetText(existing.MediaMTXAuth)
		mumblePassEntry.SetText(existing.MumblePass)
		port := existing.FileServerPort
		if port <= 0 {
			port = 8443
		}
		filePortEntry.SetText(strconv.Itoa(port))
		fileTokenEntry.SetText(existing.FileServerToken)
		inviteCodeEntry.SetText(existing.InviteCode)
	} else {
		nameEntry.SetText(fmt.Sprintf("Сервер %d", len(a.cfg.Servers)+1))
		addrEntry.SetText("127.0.0.1:64738")
		mediaEntry.SetText("127.0.0.1:8554")
		filePortEntry.SetText("8443")
	}

	applyInvite := func() bool {
		link, err := parseInviteLink(inviteEntry.Text)
		if err != nil {
			return false
		}
		addrEntry.SetText(net.JoinHostPort(link.IP, strconv.Itoa(link.MumblePort)))
		mediaEntry.SetText(net.JoinHostPort(link.IP, strconv.Itoa(link.MTXPort)))
		filePortEntry.SetText(strconv.Itoa(link.FilePort))
		inviteCodeEntry.SetText(link.Code)
		// Новый инвайт должен регистрировать пользователя заново: старые ключи
		// от предыдущего сервера/ника не должны блокировать регистрацию.
		fileTokenEntry.SetText("")
		authEntry.SetText("")
		mumblePassEntry.SetText("")
		return true
	}
	inviteEntry.OnChanged = func(text string) {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), "md://") {
			applyInvite()
		}
	}
	fillInviteBtn := widget.NewButton("Заполнить из инвайта", func() {
		if !applyInvite() {
			dialog.ShowError(fmt.Errorf("некорректная инвайт-ссылка md://..."), w)
		}
	})
	inviteRow := container.NewBorder(nil, nil, nil, fillInviteBtn, inviteEntry)

	form := container.New(layout.NewFormLayout(),
		widget.NewLabel("Инвайт-ссылка (md://...):"),
		inviteRow,
		widget.NewLabel("Код приглашения (InviteCode):"),
		inviteCodeEntry,
		widget.NewLabel("Ваш ник (имя пользователя):"),
		nickEntry,
		widget.NewLabel("Название сервера:"),
		nameEntry,
		widget.NewLabel("Mumble (IP:Port):"),
		addrEntry,
		widget.NewLabel("Пароль Mumble:"),
		mumblePassEntry,
		widget.NewLabel("MediaMTX IP:"),
		mediaEntry,
		widget.NewLabel("MediaMTX (user:pass):"),
		authEntry,
		widget.NewLabel("Порт файлов (8443):"),
		filePortEntry,
		widget.NewLabel("Токен файлов (X-Auth-Token):"),
		fileTokenEntry,
	)

	submit := func() {
		nick := strings.TrimSpace(nickEntry.Text)
		if nick == "" {
			dialog.ShowError(errors.New("Укажите ник (имя пользователя)"), w)
			return
		}
		if a.cfg.Nickname != nick {
			a.cfg.Nickname = nick
			a.saveConfig()
		}
		a.updateSelfPanel()

		name := strings.TrimSpace(nameEntry.Text)
		addr := strings.TrimSpace(addrEntry.Text)
		media := strings.TrimSpace(mediaEntry.Text)
		auth := strings.TrimSpace(authEntry.Text)
		mumblePass := strings.TrimSpace(mumblePassEntry.Text)
		filePort, portErr := strconv.Atoi(strings.TrimSpace(filePortEntry.Text))
		if portErr != nil || filePort < 1 || filePort > 65535 {
			filePort = 8443
		}
		fileToken := strings.TrimSpace(fileTokenEntry.Text)
		inviteCode := strings.TrimSpace(inviteCodeEntry.Text)
		if inviteCode == "" {
			if link, err := parseInviteLink(inviteEntry.Text); err == nil {
				inviteCode = link.Code
			}
		}
		if addr == "" {
			addr = "127.0.0.1:64738"
		}
		if media == "" {
			media = "127.0.0.1"
		}
		var registerSrv *ServerEntry
		if isEdit {
			idx := a.serverIndexByID(existing.ID)
			if idx >= 0 {
				if name == "" {
					name = a.cfg.Servers[idx].Name
				}
				a.cfg.Servers[idx].Name = name
				a.cfg.Servers[idx].MumbleAddr = addr
				a.cfg.Servers[idx].MediaMTXIP = media
				a.cfg.Servers[idx].MediaMTXAuth = auth
				a.cfg.Servers[idx].FileServerPort = filePort
				a.cfg.Servers[idx].FileServerToken = fileToken
				a.cfg.Servers[idx].InviteCode = inviteCode
				a.cfg.Servers[idx].MumblePass = mumblePass
				if a.cfg.ActiveServerID == existing.ID {
					a.cfg.MumbleAddr = addr
					a.cfg.MediaMTXIP = media
				}
				a.saveConfig()
				a.updateServerUI()
				if a.selectedID == "" {
					a.showEmptySelection()
				}
				a.setStatusNote(fmt.Sprintf("Сервер «%s» сохранён", name), false)
				if inviteCode != "" && fileToken == "" {
					cp := a.cfg.Servers[idx]
					registerSrv = &cp
				}
			}
			w.Close()
			if registerSrv != nil {
				a.registerServerInviteInBackground(*registerSrv, nick)
			}
			return
		}

		if name == "" {
			name = fmt.Sprintf("Сервер %d", len(a.cfg.Servers)+1)
		}
		a.cfg.Servers = append(a.cfg.Servers, ServerEntry{
			ID:              a.newServerID(),
			Name:            name,
			MumbleAddr:      addr,
			MediaMTXIP:      media,
			MediaMTXAuth:    auth,
			FileServerPort:  filePort,
			FileServerToken: fileToken,
			InviteCode:      inviteCode,
			MumblePass:      mumblePass,
		})
		a.saveConfig()
		a.updateServerUI()
		a.setStatusNote(fmt.Sprintf("Сервер «%s» добавлен — нажмите на него, чтобы подключиться", name), false)
		if inviteCode != "" && fileToken == "" {
			cp := a.cfg.Servers[len(a.cfg.Servers)-1]
			registerSrv = &cp
		}
		w.Close()
		if registerSrv != nil {
			a.registerServerInviteInBackground(*registerSrv, nick)
		}
	}

	onSubmitted := func(string) { submit() }
	mediaEntry.OnSubmitted = onSubmitted
	authEntry.OnSubmitted = onSubmitted
	mumblePassEntry.OnSubmitted = onSubmitted
	filePortEntry.OnSubmitted = onSubmitted
	fileTokenEntry.OnSubmitted = onSubmitted
	nickEntry.OnSubmitted = onSubmitted
	nameEntry.OnSubmitted = onSubmitted
	addrEntry.OnSubmitted = onSubmitted
	inviteEntry.OnSubmitted = onSubmitted
	inviteCodeEntry.OnSubmitted = onSubmitted

	cancelBtn := widget.NewButtonWithIcon("Отмена", theme.CancelIcon(), func() { w.Close() })
	saveBtn := widget.NewButtonWithIcon("Сохранить", theme.ConfirmIcon(), submit)
	saveBtn.Importance = widget.HighImportance

	bottomObjs := make([]fyne.CanvasObject, 0, 4)
	if isEdit && len(a.cfg.Servers) > 1 {
		delID := existing.ID
		delBtn := widget.NewButtonWithIcon("Удалить сервер", theme.DeleteIcon(), func() {
			w.Close()
			a.confirmDeleteServer(delID)
		})
		delBtn.Importance = widget.DangerImportance
		bottomObjs = append(bottomObjs, delBtn)
	}
	bottomObjs = append(bottomObjs, layout.NewSpacer(), cancelBtn, saveBtn)
	bottom := container.NewBorder(hLine(discordCardBorder), nil, nil, nil,
		container.NewPadded(container.NewHBox(bottomObjs...)))

	scroll := container.NewVScroll(container.NewPadded(form))
	w.SetContent(container.NewBorder(nil, bottom, nil, nil, scroll))
	w.CenterOnScreen()
	w.Show()
	w.RequestFocus()
	w.Canvas().Focus(nameEntry)
}

// confirmDeleteServer запрашивает подтверждение удаления сервера.
func (a *App) confirmDeleteServer(id string) {
	idx := a.serverIndexByID(id)
	if idx < 0 {
		return
	}
	if len(a.cfg.Servers) <= 1 {
		dialog.ShowInformation("Удалить сервер", "Нельзя удалить единственный сервер.", a.win)
		return
	}
	name := a.cfg.Servers[idx].Name
	dialog.ShowConfirm("Удалить сервер", fmt.Sprintf("Удалить сервер «%s»?", name), func(ok bool) {
		if ok {
			a.deleteServer(id)
		}
	}, a.win)
}

// deleteServer удаляет сервер; если он был активным — переключается на первый оставшийся.
func (a *App) deleteServer(id string) {
	idx := a.serverIndexByID(id)
	if idx < 0 || len(a.cfg.Servers) <= 1 {
		return
	}
	wasActive := a.cfg.ActiveServerID == id
	a.cfg.Servers = append(a.cfg.Servers[:idx], a.cfg.Servers[idx+1:]...)
	if wasActive {
		a.cfg.ActiveServerID = a.cfg.Servers[0].ID
		a.cfg.MumbleAddr = a.cfg.Servers[0].MumbleAddr
		a.cfg.MediaMTXIP = a.cfg.Servers[0].MediaMTXIP
	}
	a.saveConfig()
	a.updateServerUI()

	if wasActive {
		a.cancelAutoReconnect()
		a.dropSelection()
		if a.connected && !a.connecting && !a.disconnecting {
			a.pendingConnectAfterDisconnect = true
			a.disconnecting = true
			a.updateConnectButton()
			a.updateStatus()
			if !a.mumble.Disconnect() {
				a.handleConnectionChange(false, "")
			}
		}
	}
	a.setStatusNote("Сервер удалён", false)
}

// showServerContextMenu открывает контекстное меню по правому клику на сервере.
func (a *App) showServerContextMenu(id string, pos fyne.Position) {
	idx := a.serverIndexByID(id)
	if idx < 0 {
		return
	}
	active := a.cfg.ActiveServerID == id
	var items []*fyne.MenuItem

	if active {
		if a.connected {
			items = append(items, fyne.NewMenuItem("Выйти из сети", func() { a.onConnectClick() }))
		} else {
			conn := fyne.NewMenuItem("Подключиться", func() { a.selectServer(id) })
			conn.Disabled = a.connecting || a.disconnecting
			items = append(items, conn)
		}
	} else {
		sw := fyne.NewMenuItem("Переключиться и подключиться", func() { a.selectServer(id) })
		sw.Disabled = a.connecting || a.disconnecting
		items = append(items, sw)
	}

	items = append(items,
		fyne.NewMenuItemSeparator(),
		fyne.NewMenuItem("Изменить сервер…", func() {
			if i := a.serverIndexByID(id); i >= 0 {
				srv := a.cfg.Servers[i]
				a.showServerDialog(&srv)
			}
		}),
	)
	if len(a.cfg.Servers) > 1 {
		items = append(items, fyne.NewMenuItem("Удалить сервер…", func() { a.confirmDeleteServer(id) }))
	}

	widget.ShowPopUpMenuAtPosition(fyne.NewMenu("", items...), a.win.Canvas(), pos)
}
