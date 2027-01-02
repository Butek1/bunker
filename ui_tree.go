package main

import (
	"fmt"
	"image/color"
	"math"
	"strconv"
	"strings"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/canvas"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

// ---------- Строка дерева ----------

// nodeRow — строка дерева комнат и участников: цветной кружок статуса
// (canvas.Circle, только у участников) и подпись. Реализует Tappable и
// SecondaryTappable: левый клик выбирает узел, правый открывает контекстное меню.
type nodeRow struct {
	widget.BaseWidget

	tree  *widget.Tree
	app   *App
	uid   string
	dot   *canvas.Circle
	label *widget.Label
	box   *fyne.Container
}

func newNodeRow() *nodeRow {
	r := &nodeRow{
		dot:   canvas.NewCircle(color.Transparent),
		label: widget.NewLabel(""),
	}
	r.label.Truncation = fyne.TextTruncateEllipsis
	r.dot.Hide()
	r.box = container.New(nodeRowLayout{}, r.dot, r.label)
	r.ExtendBaseWidget(r)
	return r
}

func (r *nodeRow) Tapped(*fyne.PointEvent) {
	if r.tree == nil || r.uid == "" {
		return
	}
	r.tree.Select(r.uid)
	if r.app != nil {
		r.app.applySelection(r.uid)
		r.app.openNodeChat(r.uid)
	}
}

// DoubleTapped выполняет реальный голосовой переход в выбранный канал
// (аналог кнопки «Войти в комнату»). Чат переключится в applyRoster при смене
// голосового канала.
func (r *nodeRow) DoubleTapped(*fyne.PointEvent) {
	if r.app == nil || r.uid == "" {
		return
	}
	if r.tree != nil {
		r.tree.Select(r.uid)
	}
	r.app.applySelection(r.uid)
	r.app.joinSelectedRoom()
}

func (r *nodeRow) TappedSecondary(e *fyne.PointEvent) {
	if r.app != nil && r.uid != "" {
		r.app.showContextMenu(r.uid, e.AbsolutePosition)
	}
}

// openNodeChat открывает текстовый чат канала (или корня) по клику в дереве,
// не изменяя голосовое подключение.
func (a *App) openNodeChat(uid string) {
	if a == nil {
		return
	}
	switch {
	case uid == freeNodeID:
		a.setChatChannel(0)
	case strings.HasPrefix(uid, chanNodePref):
		if chID, ok := parseNodeID(uid, chanNodePref); ok {
			a.setChatChannel(chID)
		}
	}
}

// SetRow обновляет подпись и индикатор статуса строки. При активной речи
// ник подсвечивается ярким цветом, кружок статуса становится ярко-зелёным.
func (r *nodeRow) SetRow(text string, dotColor color.Color, showDot, speaking bool) {
	if r.label.Text != text {
		r.label.SetText(text)
	}
	importance := widget.MediumImportance
	if speaking {
		importance = widget.SuccessImportance
	}
	if r.label.Importance != importance {
		r.label.Importance = importance
		r.label.Refresh()
	}
	if showDot {
		r.dot.FillColor = dotColor
		r.dot.Show()
	} else {
		r.dot.Hide()
	}
	r.dot.Refresh()
	// Показ/скрытие кружка меняет раскладку строки — пересчитываем её сразу.
	if sz := r.Size(); sz.Width > 0 {
		nodeRowLayout{}.Layout(r.box.Objects, sz)
	}
	r.Refresh()
}

func (r *nodeRow) CreateRenderer() fyne.WidgetRenderer {
	return widget.NewSimpleRenderer(r.box)
}

// nodeRowLayout раскладывает строку дерева: кружок статуса слева по центру,
// подпись занимает оставшуюся ширину. Скрытый кружок (ветки комнат) место не занимает.
type nodeRowLayout struct{}

const (
	nodeDotSize float32 = 10
	nodeDotGap  float32 = 7
)

func (nodeRowLayout) Layout(objs []fyne.CanvasObject, size fyne.Size) {
	x := float32(0)
	for _, o := range objs {
		if o == nil {
			continue
		}
		if _, ok := o.(*canvas.Circle); ok {
			if !o.Visible() {
				continue
			}
			o.Resize(fyne.NewSize(nodeDotSize, nodeDotSize))
			o.Move(fyne.NewPos(x, (size.Height-nodeDotSize)/2))
			x += nodeDotSize + nodeDotGap
			continue
		}
		w := size.Width - x
		if w < 0 {
			w = 0
		}
		o.Resize(fyne.NewSize(w, size.Height))
		y := (size.Height - o.MinSize().Height) / 2
		if y < 0 {
			y = 0
		}
		o.Move(fyne.NewPos(x, y))
	}
}

func (nodeRowLayout) MinSize(objs []fyne.CanvasObject) fyne.Size {
	w := float32(0)
	h := float32(0)
	for _, o := range objs {
		if o == nil || !o.Visible() {
			continue
		}
		if _, ok := o.(*canvas.Circle); ok {
			w += nodeDotSize + nodeDotGap
			if nodeDotSize > h {
				h = nodeDotSize
			}
			continue
		}
		ms := o.MinSize()
		w += ms.Width
		if ms.Height > h {
			h = ms.Height
		}
	}
	return fyne.NewSize(w, h)
}

// ---------- Дерево ----------

func userNodeID(session uint32) string {
	return userNodePref + strconv.FormatUint(uint64(session), 10)
}

func channelNodeID(id uint32) string {
	return chanNodePref + strconv.FormatUint(uint64(id), 10)
}

func parseNodeID(uid, prefix string) (uint32, bool) {
	if !strings.HasPrefix(uid, prefix) {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimPrefix(uid, prefix), 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(v), true
}

func rosterUserNodeIDs(users []RosterUser) []string {
	ids := make([]string, 0, len(users))
	for _, u := range users {
		ids = append(ids, userNodeID(u.Session))
	}
	return ids
}

func (a *App) treeChildren(uid string) []string {
	r := a.roster
	if r == nil {
		return nil
	}
	switch {
	case uid == "":
		ids := make([]string, 0, 1+len(r.Channels))
		ids = append(ids, freeNodeID)
		for _, ch := range r.Channels {
			ids = append(ids, channelNodeID(ch.ID))
		}
		return ids
	case uid == freeNodeID:
		return rosterUserNodeIDs(r.RootUsers)
	case strings.HasPrefix(uid, chanNodePref):
		id, ok := parseNodeID(uid, chanNodePref)
		if !ok {
			return nil
		}
		for _, ch := range r.Channels {
			if ch.ID == id {
				return rosterUserNodeIDs(ch.Users)
			}
		}
		return nil
	default:
		return nil
	}
}

func (a *App) treeIsBranch(uid string) bool {
	if uid == "" {
		return true
	}
	return len(a.treeChildren(uid)) > 0
}

func (a *App) nodeText(uid string) string {
	r := a.roster
	if r == nil {
		return ""
	}
	switch {
	case uid == freeNodeID:
		if len(r.RootUsers) > 0 {
			return fmt.Sprintf("В сети (свободны) (%d)", len(r.RootUsers))
		}
		return "В сети (свободны)"
	case strings.HasPrefix(uid, chanNodePref):
		id, ok := parseNodeID(uid, chanNodePref)
		if !ok {
			return ""
		}
		for _, ch := range r.Channels {
			if ch.ID == id {
				if len(ch.Users) > 0 {
					return fmt.Sprintf("%s (%d)", ch.Name, len(ch.Users))
				}
				return ch.Name
			}
		}
		return ""
	case strings.HasPrefix(uid, userNodePref):
		sess, ok := parseNodeID(uid, userNodePref)
		if !ok {
			return ""
		}
		if u, ok := r.Users[sess]; ok {
			return a.userLabel(u)
		}
		return ""
	default:
		return ""
	}
}

// nodeRowData возвращает подпись, цвет кружка, его видимость и признак речи
// для узла дерева. Кружок статуса показывается только у участников; у веток
// комнат он скрыт. Говорящий участник получает ярко-зелёный кружок и ник.
func (a *App) nodeRowData(uid string) (string, color.Color, bool, bool) {
	text := a.nodeText(uid)
	if strings.HasPrefix(uid, userNodePref) && a.roster != nil {
		if sess, ok := parseNodeID(uid, userNodePref); ok {
			if u, exists := a.roster.Users[sess]; exists {
				if a.mumble != nil && a.mumble.IsSpeaking(sess) {
					return text, discordSpeaking, true, true
				}
				return text, userStatusColor(u.Status), true, false
			}
		}
	}
	return text, color.Transparent, false, false
}

// userLabel формирует подпись пользователя: ник (Вы) [Мут] [150%] 🖥 🎧.
// Значки трансляций показываются независимо: 🖥 — видео, 🎧 — аудио.
// Статус отображается цветным кружком в строке дерева (nodeRow).
func (a *App) userLabel(u RosterUser) string {
	parts := []string{u.Name}
	if u.IsSelf {
		parts = append(parts, "(Вы)")
	}
	if !u.IsSelf {
		if a.audio.IsUserMuted(u.Name) {
			parts = append(parts, "[Мут]")
		}
		if v := a.audio.UserVolume(u.Name); v != 100 {
			parts = append(parts, fmt.Sprintf("[%d%%]", v))
		}
	}
	if u.StreamingVideo {
		parts = append(parts, "🖥")
	}
	if u.StreamingAudio {
		parts = append(parts, "🎧")
	}
	if !u.IsSelf && a.streamer != nil && a.streamer.IsListeningAudio(u.Name) {
		parts = append(parts, "(Слушаю)")
	}
	return strings.Join(parts, " ")
}

func (a *App) findChannel(id uint32) (RosterChannel, bool) {
	if a.roster == nil {
		return RosterChannel{}, false
	}
	for _, ch := range a.roster.Channels {
		if ch.ID == id {
			return ch, true
		}
	}
	return RosterChannel{}, false
}

func (a *App) selfInChannel() bool {
	if a.roster == nil {
		return false
	}
	u, ok := a.roster.Users[a.roster.SelfSession]
	return ok && u.ChannelID != 0
}

// applyRoster применяет новый снимок дерева (вызывается в UI-потоке).
func (a *App) applyRoster(r *Roster) {
	if r == nil {
		r = emptyRoster()
	}
	// Отслеживаем исчезновение каналов из дерева Mumble: их локальная история
	// больше не нужна, открытый чат переключается на корень, а сервер получает
	// актуальный список каналов для отложенной очистки. P2P-загрузки не трогаем.
	connectedNow := a.mumble != nil && a.mumble.IsConnected()
	if connectedNow {
		current := make(map[uint32]bool, len(r.Channels))
		ids := make([]uint32, 0, len(r.Channels))
		for _, ch := range r.Channels {
			if ch.ID > 0 {
				current[ch.ID] = true
				ids = append(ids, ch.ID)
			}
		}
		if a.knownChannelIDs != nil {
			for id := range a.knownChannelIDs {
				if !current[id] {
					delete(a.chatHistory, id)
					delete(a.channelLocked, id)
					if a.viewedChannelID == id {
						a.setChatChannel(0)
					}
				}
			}
		}
		a.knownChannelIDs = current
		if a.viewedChannelID != 0 && !current[a.viewedChannelID] {
			delete(a.chatHistory, a.viewedChannelID)
			a.setChatChannel(0)
		}
		if a.p2p != nil {
			a.p2p.SetActiveChannels(ids)
		}
	} else if a.p2p != nil {
		a.p2p.ClearActiveChannels()
	}
	a.roster = r

	// Закрываем окна/фоновые плееры чужих стримов, которые уже завершились.
	if a.streamer != nil {
		streamingVideoNicks := make(map[string]bool)
		streamingAudioNicks := make(map[string]bool)
		for _, u := range r.Users {
			if u.StreamingVideo {
				streamingVideoNicks[u.Name] = true
			}
			if u.StreamingAudio {
				streamingAudioNicks[u.Name] = true
			}
		}
		a.streamer.SyncActiveStreams(streamingVideoNicks)
		a.streamer.SyncActiveAudioStreams(streamingAudioNicks)
	}

	// Голосовой канал отличается от просматриваемого чата: чат переключается
	// автоматически только при смене голосового канала, а ручной просмотр
	// другого канала через контекстное меню не сбрасывается.
	selfCh := uint32(0)
	if u, ok := r.Users[r.SelfSession]; ok {
		selfCh = u.ChannelID
	}
	if a.p2p != nil {
		a.p2p.SetVoiceChannel(selfCh)
	}
	voiceChanged := !a.voiceChannelKnown || selfCh != a.voiceChannelID
	channelActuallyChanged := connectedNow && a.voiceChannelKnown && selfCh != a.voiceChannelID
	a.voiceChannelKnown = true
	a.voiceChannelID = selfCh
	if voiceChanged {
		// Вход в голосовой канал подтверждает присутствие — снимаем блокировку чата.
		if selfCh != 0 {
			delete(a.channelLocked, selfCh)
		}
		a.setChatChannel(selfCh)
	}
	if channelActuallyChanged {
		// При смене комнаты/выходе из неё активные трансляции владельца
		// завершаются, чтобы не оставались ffmpeg-процессы и чужие плееры.
		if a.streaming {
			a.stopScreenStream()
		}
		if a.streamingAudio {
			a.stopAudioStream()
		}
	}

	a.tree.Refresh()

	// Новые ветки раскрываем по умолчанию; закрытые пользователем ветки не трогаем.
	for _, ch := range r.Channels {
		id := channelNodeID(ch.ID)
		if !a.closedBranches[id] && !a.tree.IsBranchOpen(id) {
			a.tree.OpenBranch(id)
		}
	}
	if !a.closedBranches[freeNodeID] && !a.tree.IsBranchOpen(freeNodeID) {
		a.tree.OpenBranch(freeNodeID)
	}

	a.refreshSelection()
	a.resolvePendingJoinNote()
	a.updateStatus()
	a.updateRoomButtons()
	a.updateSelfPanel()
}

// resolvePendingJoinNote заменяет сообщение «Переход в комнату …» на итоговое,
// когда сервер действительно перевёл нас в комнату.
func (a *App) resolvePendingJoinNote() {
	if a.pendingJoinNote == "" {
		return
	}
	if a.statusNote != a.pendingJoinNote {
		// Сообщение уже заменено другим (например, «Комната … создана»).
		a.pendingJoinNote = ""
		return
	}
	if a.roster == nil {
		return
	}
	u, ok := a.roster.Users[a.roster.SelfSession]
	if !ok || u.ChannelID == 0 {
		return
	}
	room := ""
	if ch, exists := a.findChannel(u.ChannelID); exists {
		room = ch.Name
	}
	a.pendingJoinNote = ""
	if room != "" {
		a.statusNote = fmt.Sprintf("Вы в комнате «%s»", room)
	} else {
		a.statusNote = ""
	}
	a.statusNoteErr = false
}

// ---------- Выбор узла и панель действий ----------

func (a *App) refreshSelection() {
	if a.selectedID != "" {
		a.applySelection(a.selectedID)
	} else {
		a.showEmptySelection()
	}
	a.updateRoomButtons()
}

// dropSelection снимает выделение с дерева и очищает панель действий.
func (a *App) dropSelection() {
	a.selectedID = ""
	a.tree.UnselectAll() // OnUnselected не сработает: selectedID уже пуст
	a.showEmptySelection()
}

func (a *App) showEmptySelection() {
	a.selectedUser = nil
	a.selectedIsRoom = false
	a.selectedRoom = ""
	if a.selTitle != nil {
		name := a.activeServer().Name
		if name == "" {
			name = "Bunker"
		}
		a.selTitle.SetText(name)
		a.selSubtitle.SetText("Выберите комнату или участника в списке слева (правый клик — меню)")
	}
	if a.selHint != nil {
		a.selHint.SetText("Выберите комнату или участника в дереве слева, чтобы увидеть действия.")
		a.selHint.Show()
		a.roomPanel.Hide()
		a.userPanel.Hide()
	}
}

// applySelection обновляет панель действий для выбранного узла дерева.
func (a *App) applySelection(uid string) {
	a.selectedID = uid
	a.selectedUser = nil
	a.selectedIsRoom = false
	a.selectedRoom = ""

	switch {
	case strings.HasPrefix(uid, userNodePref):
		sess, ok := parseNodeID(uid, userNodePref)
		if !ok || a.roster == nil {
			a.dropSelection()
			return
		}
		u, exists := a.roster.Users[sess]
		if !exists {
			a.dropSelection()
			return
		}
		if u.IsSelf {
			a.selTitle.SetText("Вы: " + u.Name)
			a.selSubtitle.SetText("Управление микрофоном и наушниками — в панели профиля внизу слева")
			a.selHint.SetText("Это вы. Кнопки 🎤, 🎧 и ⚙ находятся в панели профиля внизу слева.")
			a.selHint.Show()
			a.userPanel.Hide()
			a.roomPanel.Hide()
			a.updateRoomButtons()
			return
		}
		uc := u
		a.selectedUser = &uc
		a.selTitle.SetText("Участник: " + uc.Name)
		a.selSubtitle.SetText("Персональная громкость, мьют и просмотр трансляции")
		a.selHint.Hide()
		a.roomPanel.Hide()
		a.userPanel.Show()
		a.updateUserControls()
		a.updateRoomButtons()

	case uid == freeNodeID:
		a.selectedIsRoom = true
		a.selectedRoom = ""
		a.selTitle.SetText("В сети (свободны)")
		a.selSubtitle.SetText("Корневой канал — здесь находятся участники вне комнат")
		a.selHint.Hide()
		a.userPanel.Hide()
		a.roomPanel.Show()
		a.roomDesc.SetText("Войти в корневой канал нельзя — выберите комнату или создайте новую кнопкой «+».")
		a.updateRoomButtons()

	case strings.HasPrefix(uid, chanNodePref):
		id, ok := parseNodeID(uid, chanNodePref)
		if !ok {
			a.dropSelection()
			return
		}
		ch, exists := a.findChannel(id)
		if !exists {
			a.dropSelection()
			return
		}
		a.selectedIsRoom = true
		a.selectedRoom = ch.Name
		a.selTitle.SetText("Комната: " + ch.Name)
		a.selSubtitle.SetText(fmt.Sprintf("Участников в комнате: %d", len(ch.Users)))
		a.selHint.Hide()
		a.userPanel.Hide()
		a.roomPanel.Show()
		a.roomDesc.SetText(fmt.Sprintf("Комната «%s» — %d чел.", ch.Name, len(ch.Users)))
		a.updateRoomButtons()

	default:
		a.showEmptySelection()
	}
}

// ---------- Действия с пользователями ----------

func (a *App) onVolumeChanged(v float64) {
	if a.updatingUI {
		return
	}
	u := a.selectedUser
	if u == nil {
		return
	}
	vol := clampInt(int(math.Round(v)), 0, 200)
	a.audio.SetUserVolume(u.Name, vol)
	a.volLabel.SetText(fmt.Sprintf("Громкость: %d%%", vol))
	a.storeUserVolume(u.Name, vol)
	// Подпись в дереве меняется в реальном времени ([150%]).
	a.tree.RefreshItem(userNodeID(u.Session))
}

func (a *App) onVolumeChangeEnded(v float64) {
	if a.updatingUI {
		return
	}
	a.saveConfig()
}

func (a *App) storeUserVolume(nick string, vol int) {
	if a.cfg.UserVolumes == nil {
		a.cfg.UserVolumes = map[string]int{}
	}
	vol = clampInt(vol, 0, 200)
	if vol == 100 {
		delete(a.cfg.UserVolumes, nick)
	} else {
		a.cfg.UserVolumes[nick] = vol
	}
}

func (a *App) setUserVolume(nick string, session uint32, vol int) {
	vol = clampInt(vol, 0, 200)
	a.audio.SetUserVolume(nick, vol)
	a.storeUserVolume(nick, vol)
	a.saveConfig()
	a.tree.RefreshItem(userNodeID(session))
	if u := a.selectedUser; u != nil && u.Session == session {
		a.updateUserControls()
	}
}

func (a *App) toggleMuteSelected() {
	u := a.selectedUser
	if u == nil {
		return
	}
	a.setUserMuted(u.Name, u.Session, !a.audio.IsUserMuted(u.Name))
}

func (a *App) setUserMuted(nick string, session uint32, muted bool) {
	a.audio.SetUserMuted(nick, muted)
	if a.cfg.UserMuted == nil {
		a.cfg.UserMuted = map[string]bool{}
	}
	if muted {
		a.cfg.UserMuted[nick] = true
	} else {
		delete(a.cfg.UserMuted, nick)
	}
	a.saveConfig()
	a.tree.RefreshItem(userNodeID(session))
	if u := a.selectedUser; u != nil && u.Session == session {
		a.updateUserControls()
	}
}

func (a *App) watchStream(nick string) {
	player := normalizeStreamPlayer(a.cfg.StreamPlayer)
	needFFmpeg := player == StreamPlayerFFplay
	needMPV := player == StreamPlayerMPV
	if !a.ensureDependencies(needFFmpeg, needMPV, "Просмотр стрима", func() { a.watchStream(nick) }) {
		return
	}
	ip := a.currentMediaIP()
	if err := a.streamer.WatchStreamWithBuffer(nick, ip, a.currentMediaAuth(), player, a.cfg.StreamWindowGeometry, a.cfg.StreamBufferSec); err != nil {
		dialog.ShowError(err, a.win)
	}
}

// toggleWatchStream открывает или закрывает окно просмотра видеострима.
func (a *App) toggleWatchStream(nick string) {
	if a.streamer == nil {
		return
	}
	if a.streamer.IsWatching(nick) {
		a.streamer.StopViewer(nick)
		a.refreshUserNodeByNick(nick)
		return
	}
	a.watchStream(nick)
	a.refreshUserNodeByNick(nick)
}

// toggleListenAudio запускает или останавливает фоновое прослушивание
// аудиотрансляции пользователя через mpv без окна.
func (a *App) toggleListenAudio(nick string) {
	if a.streamer == nil {
		return
	}
	if a.streamer.IsListeningAudio(nick) {
		a.streamer.StopAudioViewer(nick)
		a.refreshUserNodeByNick(nick)
		return
	}
	if !a.ensureDependencies(false, true, "Прослушивание аудиострима", func() { a.toggleListenAudio(nick) }) {
		return
	}
	if err := a.streamer.WatchAudioStreamWithBuffer(nick, a.currentMediaIP(), a.currentMediaAuth(), a.cfg.StreamBufferSec); err != nil {
		dialog.ShowError(err, a.win)
		return
	}
	a.refreshUserNodeByNick(nick)
}

// refreshSpeakingRow обновляет только строку участника, у которого
// изменилось состояние речи (вызывается в UI-потоке через fyne.Do).
func (a *App) refreshSpeakingRow(session uint32) {
	if a.roster == nil || a.tree == nil {
		return
	}
	if _, ok := a.roster.Users[session]; !ok {
		return
	}
	a.tree.RefreshItem(userNodeID(session))
}

// refreshUserNodeByNick обновляет строку пользователя в дереве и панель
// выбранного участника после изменения состояния плеера.
func (a *App) refreshUserNodeByNick(nick string) {
	if a.roster == nil {
		return
	}
	for sess, u := range a.roster.Users {
		if u.Name != nick {
			continue
		}
		if a.tree != nil {
			a.tree.RefreshItem(userNodeID(sess))
		}
		if a.selectedUser != nil && a.selectedUser.Session == sess {
			a.updateUserControls()
		}
		return
	}
}

// showContextMenu открывает контекстное меню по правому клику на узле дерева.
func (a *App) showContextMenu(uid string, pos fyne.Position) {
	// Правый клик также выбирает узел, чтобы панель показывала его действия.
	a.tree.Select(uid)
	a.applySelection(uid)

	var items []*fyne.MenuItem

	switch {
	case strings.HasPrefix(uid, userNodePref):
		u := a.selectedUser
		if u == nil {
			// Это либо сам пользователь, либо узел уже исчез.
			if sess, ok := parseNodeID(uid, userNodePref); ok && a.roster != nil {
				if ru, exists := a.roster.Users[sess]; exists && ru.IsSelf {
					items = append(items, &fyne.MenuItem{Label: "Это вы", Disabled: true})
				}
			}
			if len(items) == 0 {
				return
			}
			break
		}
		nick, sess := u.Name, u.Session
		muted := a.audio.IsUserMuted(nick)
		muteLabel := "Заглушить"
		if muted {
			muteLabel = "Включить звук"
		}
		items = append(items, fyne.NewMenuItem(muteLabel, func() {
			a.setUserMuted(nick, sess, !muted)
		}))
		watching := a.streamer != nil && a.streamer.IsWatching(nick)
		watchLabel := "Смотреть видеострим"
		if watching {
			watchLabel = "Закрыть видеострим"
		}
		watchItem := fyne.NewMenuItem(watchLabel, func() {
			a.toggleWatchStream(nick)
		})
		watchItem.Disabled = !u.StreamingVideo && !watching
		items = append(items, watchItem)

		listening := a.streamer != nil && a.streamer.IsListeningAudio(nick)
		listenLabel := "Слушать аудиострим"
		if listening {
			listenLabel = "Остановить прослушивание"
		}
		listenItem := fyne.NewMenuItem(listenLabel, func() {
			a.toggleListenAudio(nick)
		})
		listenItem.Disabled = !u.StreamingAudio && !listening
		items = append(items, listenItem)

		copyAudio := fyne.NewMenuItem("Скопировать ссылку на аудиопоток", func() {
			a.copyStreamLink(audioStreamURL(a.currentMediaIP(), nick, a.currentMediaAuth()))
		})
		copyAudio.Disabled = !u.StreamingAudio
		items = append(items, copyAudio)

		copyVideo := fyne.NewMenuItem("Скопировать ссылку на видеопоток", func() {
			a.copyStreamLink(screenStreamURL(a.currentMediaIP(), nick, a.currentMediaAuth()))
		})
		copyVideo.Disabled = !u.StreamingVideo
		items = append(items, copyVideo)
		if vol := a.audio.UserVolume(nick); vol != 100 {
			items = append(items, fyne.NewMenuItem("Сбросить громкость (100%)", func() {
				a.setUserVolume(nick, sess, 100)
			}))
		}

	case uid == freeNodeID || strings.HasPrefix(uid, chanNodePref):
		roomName := a.selectedRoom
		if uid == freeNodeID {
			items = append(items, fyne.NewMenuItem("Открыть чат канала", func() {
				a.setChatChannel(0)
			}))
		} else if chID, ok := parseNodeID(uid, chanNodePref); ok {
			items = append(items, fyne.NewMenuItem("Открыть чат канала", func() {
				a.setChatChannel(chID)
			}))
		}
		joinItem := fyne.NewMenuItem("Войти в комнату", func() {
			if roomName != "" {
				a.joinRoom(roomName)
			}
		})
		if uid == freeNodeID || !a.connected {
			joinItem.Disabled = true
		}
		leaveItem := fyne.NewMenuItem("Выйти из комнаты", func() {
			a.leaveRoom()
		})
		if !a.connected || !a.selfInChannel() {
			leaveItem.Disabled = true
		}
		items = append(items,
			joinItem,
			leaveItem,
			fyne.NewMenuItemSeparator(),
			fyne.NewMenuItem("Создать комнату…", func() { a.showCreateRoomDialog() }),
		)

	default:
		return
	}

	widget.ShowPopUpMenuAtPosition(fyne.NewMenu("", items...), a.win.Canvas(), pos)
}

// ---------- Комнаты ----------

func (a *App) showCreateRoomDialog() {
	if !a.connected {
		a.setStatusNote("Ошибка: сначала войдите в сеть", true)
		return
	}
	entry := widget.NewEntry()
	entry.SetPlaceHolder("Например: Игровая")
	passwordEntry := widget.NewPasswordEntry()
	passwordEntry.SetPlaceHolder("Необязательно: защитит канал паролем")
	permanentCheck := widget.NewCheck("Постоянный канал", nil)
	content := container.NewVBox(
		widget.NewLabel("Название комнаты:"),
		entry,
		widget.NewLabel("Пароль канала:"),
		passwordEntry,
		permanentCheck,
	)

	var dlg *dialog.ConfirmDialog
	entry.OnSubmitted = func(string) {
		if dlg != nil {
			dlg.Confirm()
		}
	}
	dlg = dialog.NewCustomConfirm("Создать комнату", "Создать и войти", "Отмена", content, func(ok bool) {
		if !ok {
			return
		}
		name := strings.TrimSpace(entry.Text)
		if name == "" {
			a.setStatusNote("Ошибка: название комнаты не может быть пустым", true)
			return
		}
		// По умолчанию комната временная; отмеченный чекбокс делает её постоянной.
		a.joinRoomWithMode(name, !permanentCheck.Checked, strings.TrimSpace(passwordEntry.Text))
	}, a.win)
	dlg.Show()
	a.win.Canvas().Focus(entry)
}

func (a *App) joinRoom(name string) {
	a.joinRoomWithMode(name, true)
}

// joinRoomWithMode переходит в комнату или создаёт её; temporary определяет
// значение Temporary в protobuf ChannelState при создании. Необязательный
// password включает защиту канала (Access Token + ACL).
func (a *App) joinRoomWithMode(name string, temporary bool, password ...string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	if !a.connected {
		a.setStatusNote("Ошибка: сначала войдите в сеть", true)
		return
	}
	pass := ""
	if len(password) > 0 {
		pass = strings.TrimSpace(password[0])
	}
	// Для уже существующего защищённого канала используем сохранённый пароль.
	if pass == "" && a.p2p != nil {
		for _, ch := range a.roster.Channels {
			if ch.Name == name && ch.ID != 0 {
				pass = a.p2p.ChannelPassword(ch.ID)
				break
			}
		}
	}
	note := fmt.Sprintf("Переход в комнату «%s»…", name)
	a.statusNote = note
	a.statusNoteErr = false
	a.pendingJoinNote = note
	a.updateStatus()

	if err := a.mumble.JoinOrCreateChannel(name, temporary, pass); err != nil {
		a.setStatusNote("Ошибка: "+err.Error(), true)
	}
}

func (a *App) joinSelectedRoom() {
	if a.selectedRoom == "" {
		return
	}
	a.joinRoom(a.selectedRoom)
}

func (a *App) leaveRoom() {
	if !a.connected {
		return
	}
	if err := a.mumble.LeaveChannel(); err != nil {
		a.setStatusNote("Ошибка: "+err.Error(), true)
		return
	}
	a.setStatusNote("", false)
}
