package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/dialog"
)

var (
	kernel32DLL       = syscall.NewLazyDLL("kernel32.dll")
	procWaitNamedPipe = kernel32DLL.NewProc("WaitNamedPipeW")
	procPeekNamedPipe = kernel32DLL.NewProc("PeekNamedPipe")
)

// waitNamedPipe ожидает появления именованного канала Windows до timeoutMs миллисекунд.
func waitNamedPipe(pipePath string, timeoutMs uint32) bool {
	ptr, err := syscall.UTF16PtrFromString(pipePath)
	if err != nil {
		return false
	}
	r, _, _ := procWaitNamedPipe.Call(uintptr(unsafe.Pointer(ptr)), uintptr(timeoutMs))
	return r != 0
}

// WatchPartyMember — состояние одного участника совместного просмотра.
type WatchPartyMember struct {
	Nick     string
	Progress int  // 0..100
	Ready    bool // Progress >= 100
}

// watchPartyState — состояние совместного просмотра конкретной карточки видео.
type watchPartyState struct {
	Active       bool
	ChannelID    uint32
	FileID       string
	FileName     string
	Host         string
	Joined       bool
	Playing      bool
	Position     float64
	Seq          int64
	UpdatedAt    time.Time
	LastReported int
	Members      map[string]WatchPartyMember
	SelfNick     string
	NetErr       bool
}

// mpvPartyPlayer оборачивает MPVController для активного сеанса Watch Party.
type mpvPartyPlayer = MPVController

// MPVController управляет одним локальным окном mpv.exe через Windows Named Pipe (JSON IPC).
type MPVController struct {
	mu            sync.Mutex
	sendMu        sync.Mutex
	fileID        string
	pipePath      string
	cmd           *exec.Cmd
	pipe          *os.File
	lastPos       float64
	paused        bool
	suppressUntil time.Time
	closed        bool

	// OnLocalAction вызывается при действиях пользователя в окне mpv ("play", "pause", "seek").
	OnLocalAction func(fileID, action string, position float64)
	// OnExit вызывается при закрытии окна mpv.
	OnExit func(fileID string)
}

// StartMPVParty запускает mpv.exe для файла localPath с открытым JSON IPC-пайпом.
func StartMPVParty(fileID, localPath, geometry string, startPaused bool, startPos float64, onAction func(string, string, float64), onExit func(string), onGeometryChange func(string)) (*MPVController, error) {
	mpvPath, err := getBinaryPath("mpv.exe")
	if err != nil {
		return nil, err
	}
	safeID := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			return r
		}
		return '_'
	}, fileID)
	if safeID == "" {
		safeID = "default"
	}
	pipePath := fmt.Sprintf(`\\.\pipe\bunker_mpv_%s_%d`, safeID, time.Now().UnixNano()%1000000)

	args := []string{
		"--force-window=yes",
		"--keep-open=yes",
		"--osc=yes",
		"--title=Совместный просмотр: " + filepath.Base(localPath),
		"--input-ipc-server=" + pipePath,
	}
	if startPaused {
		args = append(args, "--pause=yes")
	}
	if startPos > 0.5 {
		args = append(args, fmt.Sprintf("--start=%.2f", startPos))
	}
	if geometry = strings.TrimSpace(geometry); isValidStreamGeometry(geometry) {
		args = append(args, "--geometry="+geometry)
	}
	args = append(args, localPath)

	cmd := exec.Command(mpvPath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("не удалось запустить mpv.exe: %w", err)
	}

	ctrl := &MPVController{
		fileID:        fileID,
		pipePath:      pipePath,
		cmd:           cmd,
		lastPos:       startPos,
		paused:        startPaused,
		suppressUntil: time.Now().Add(1500 * time.Millisecond),
		OnLocalAction: onAction,
		OnExit:        onExit,
	}

	geomDone := make(chan struct{})
	go ctrl.connectAndLoop()
	go watchMPVWindowGeometry(cmd.Process.Pid, geomDone, onGeometryChange)
	go func() {
		_ = cmd.Wait()
		close(geomDone)
		ctrl.Close()
		if ctrl.OnExit != nil {
			ctrl.OnExit(fileID)
		}
	}()

	return ctrl, nil
}

// pipePollReader читает named pipe mpv, не оставляя в ядре Windows
// блокирующийся ReadFile. На синхронном дескрипторе named pipe одновременные
// ReadFile и WriteFile сериализуются: если висит ReadFile, а mpv на паузе
// ничего не пишет, команда play/pause/seek зависает навсегда. Поэтому сначала
// проверяем доступные байты через PeekNamedPipe и читаем только когда они есть.
type pipePollReader struct {
	f *os.File
	c *MPVController
}

func (r *pipePollReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if r.c.isClosed() {
			return 0, io.EOF
		}
		var avail uint32
		ok, _, callErr := procPeekNamedPipe.Call(
			r.f.Fd(), 0, 0, 0, uintptr(unsafe.Pointer(&avail)), 0,
		)
		if ok == 0 {
			if r.c.isClosed() {
				return 0, io.EOF
			}
			if callErr != nil {
				return 0, callErr
			}
			return 0, io.EOF
		}
		if avail > 0 {
			n := len(p)
			if uint64(avail) < uint64(n) {
				n = int(avail)
			}
			return r.f.Read(p[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *MPVController) connectAndLoop() {
	var f *os.File
	for i := 0; i < 40; i++ {
		if c.isClosed() {
			return
		}
		if waitNamedPipe(c.pipePath, 150) {
			var err error
			f, err = os.OpenFile(c.pipePath, os.O_RDWR, 0)
			if err == nil {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if f == nil {
		return
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = f.Close()
		return
	}
	c.pipe = f
	c.mu.Unlock()

	c.sendRaw(`{"command":["observe_property",1,"pause"]}`)
	c.sendRaw(`{"command":["observe_property",2,"time-pos"]}`)

	scanner := bufio.NewScanner(&pipePollReader{f: f, c: c})
	scanner.Buffer(make([]byte, 64*1024), 256*1024)
	for scanner.Scan() {
		if c.isClosed() {
			return
		}
		line := scanner.Bytes()
		var ev struct {
			Event string          `json:"event"`
			Name  string          `json:"name"`
			Data  json.RawMessage `json:"data"`
		}
		if json.Unmarshal(line, &ev) != nil {
			continue
		}

		if ev.Event == "seek" {
			c.mu.Lock()
			suppressed := time.Now().Before(c.suppressUntil)
			pos := c.lastPos
			c.mu.Unlock()
			if !suppressed && c.OnLocalAction != nil {
				c.OnLocalAction(c.fileID, "seek", pos)
			}
			continue
		}

		if ev.Event == "property-change" {
			switch ev.Name {
			case "time-pos":
				var pos float64
				if json.Unmarshal(ev.Data, &pos) == nil && pos >= 0 {
					c.mu.Lock()
					diff := pos - c.lastPos
					if diff < 0 {
						diff = -diff
					}
					suppressed := time.Now().Before(c.suppressUntil)
					c.lastPos = pos
					c.mu.Unlock()

					if !suppressed && diff > 2.2 && c.OnLocalAction != nil {
						c.OnLocalAction(c.fileID, "seek", pos)
					}
				}
			case "pause":
				var paused bool
				if json.Unmarshal(ev.Data, &paused) == nil {
					c.mu.Lock()
					changed := c.paused != paused
					c.paused = paused
					pos := c.lastPos
					c.mu.Unlock()

					// Эхо собственной удалённой команды не проходит проверку
					// changed (c.paused уже обновлён оптимистично), поэтому
					// локальный пользователь может ставить паузу/плей сразу
					// после синхронизации — событие не подавляем.
					if changed && c.OnLocalAction != nil {
						act := "play"
						if paused {
							act = "pause"
						}
						c.OnLocalAction(c.fileID, act, pos)
					}
				}
			}
		}
	}
}

func (c *MPVController) sendRaw(jsonLine string) bool {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.Lock()
	f := c.pipe
	closed := c.closed
	c.mu.Unlock()
	if f == nil || closed {
		return false
	}
	_, err := f.Write([]byte(jsonLine + "\n"))
	return err == nil
}

// ApplyRemoteCommand применяет команду от другого участника (play/pause/seek),
// временно подавляя обратную отправку (suppressUntil), чтобы избежать эха.
func (c *MPVController) ApplyRemoteCommand(action string, position float64) {
	c.mu.Lock()
	// Канал ещё не готов (mpv только запускается) — не меняем оптимистично
	// состояние, чтобы следующий опрос повторил команду после подключения.
	if c.pipe == nil || c.closed {
		c.mu.Unlock()
		return
	}
	c.suppressUntil = time.Now().Add(900 * time.Millisecond)
	diff := position - c.lastPos
	if diff < 0 {
		diff = -diff
	}
	needSeek := false
	if position >= 0 {
		switch action {
		case "seek":
			needSeek = true
		case "play", "pause":
			// Синхронизируем точку старта/паузы, чтобы у всех была одна
			// позиция, а не расхождение до 1.5 с.
			needSeek = diff > 0.25
		default:
			needSeek = diff > 1.5
		}
	}
	if needSeek {
		c.lastPos = position
	}
	switch action {
	case "pause":
		c.paused = true
	case "play":
		c.paused = false
	}
	c.mu.Unlock()

	if action == "pause" {
		c.sendRaw(`{"command":["set_property","pause",true]}`)
		if needSeek {
			c.sendRaw(fmt.Sprintf(`{"command":["seek",%.3f,"absolute"]}`, position))
		}
		return
	}
	if needSeek {
		c.sendRaw(fmt.Sprintf(`{"command":["seek",%.3f,"absolute"]}`, position))
	}
	if action == "play" {
		c.sendRaw(`{"command":["set_property","pause",false]}`)
	}
}

func (c *MPVController) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// getState возвращает последнюю известную позицию и состояние паузы mpv.
func (c *MPVController) getState() (pos float64, paused bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastPos, c.paused
}

// Close закрывает IPC-канал и завершает процесс mpv.exe.
func (c *MPVController) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	f := c.pipe
	c.pipe = nil
	cmd := c.cmd
	c.mu.Unlock()

	if f != nil {
		_ = f.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// ---------- Логика совместного просмотра (Watch Party) в App ----------

func (a *App) getWatchPartySnapshot(fileID string) (watchPartyState, bool) {
	a.wpMu.Lock()
	defer a.wpMu.Unlock()
	st, ok := a.wpSessions[fileID]
	if !ok || st == nil || !st.Active {
		return watchPartyState{}, false
	}
	cp := *st
	cp.Members = make(map[string]WatchPartyMember, len(st.Members))
	for k, v := range st.Members {
		cp.Members[k] = v
	}
	return cp, true
}

func (a *App) ensureWatchPartyLocked(fileID string, channelID uint32) *watchPartyState {
	if a.wpSessions == nil {
		a.wpSessions = make(map[string]*watchPartyState)
	}
	st := a.wpSessions[fileID]
	if st == nil {
		st = &watchPartyState{
			FileID:       fileID,
			ChannelID:    channelID,
			LastReported: -1,
			Members:      make(map[string]WatchPartyMember),
		}
		a.wpSessions[fileID] = st
	}
	if channelID != 0 {
		st.ChannelID = channelID
	}
	return st
}

func (a *App) localFileProgressPct(fileID string) int {
	if a.p2p != nil && a.p2p.IsComplete(fileID) {
		return 100
	}
	st := a.getFileCard(fileID)
	if st.Done {
		return 100
	}
	pct := int(st.Progress * 100)
	if pct < 0 {
		pct = 0
	}
	if pct > 99 {
		pct = 99
	}
	return pct
}

// findChatFileMessage находит карточку файла по ID среди всех каналов.
func (a *App) findChatFileMessage(fileID string) (ChatMessage, bool) {
	for _, list := range a.chatHistory {
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Kind == "file" && list[i].FileID == fileID {
				return list[i], true
			}
		}
	}
	return ChatMessage{}, false
}

// primaryWatchPartyFileID возвращает файл текущего активного Watch Party,
// который нужно оставить при очистке остальных сеансов после переподключения.
func (a *App) primaryWatchPartyFileID() string {
	a.wpMu.Lock()
	defer a.wpMu.Unlock()
	if a.wpPlayer != nil && a.wpPlayer.fileID != "" {
		return a.wpPlayer.fileID
	}
	bestID := ""
	var bestTime time.Time
	for id, st := range a.wpSessions {
		if id == "" || st == nil || !st.Active || !st.Joined {
			continue
		}
		if bestID == "" || st.UpdatedAt.After(bestTime) {
			bestID = id
			bestTime = st.UpdatedAt
		}
	}
	return bestID
}

// leaveOtherWatchParties автоматически завершает участие пользователя во всех
// остальных сеансах Watch Party (кроме exceptFileID) и закрывает старый mpv,
// чтобы одновременно активным был только один совместный просмотр.
func (a *App) leaveOtherWatchParties(exceptFileID string) {
	if a == nil {
		return
	}
	selfNick := a.chatSelfNick()
	var toLeave []string

	a.wpMu.Lock()
	for id, st := range a.wpSessions {
		if id == "" || id == exceptFileID || st == nil {
			continue
		}
		_, inMembers := st.Members[selfNick]
		if st.SelfNick != "" && st.SelfNick != selfNick {
			if _, ok := st.Members[st.SelfNick]; ok {
				inMembers = true
			}
		}
		if st.Joined || inMembers {
			toLeave = append(toLeave, id)
		}
	}
	a.wpMu.Unlock()

	for _, id := range toLeave {
		a.onWatchPartyLeave(ChatMessage{FileID: id})
	}

	// Если старый mpv был открыт для другого ролика без локального сеанса,
	// закрываем его отдельно.
	a.wpMu.Lock()
	var oldPlayer *mpvPartyPlayer
	if a.wpPlayer != nil && a.wpPlayer.fileID != "" && a.wpPlayer.fileID != exceptFileID {
		oldPlayer = a.wpPlayer
		a.wpPlayer = nil
	}
	a.wpMu.Unlock()
	if oldPlayer != nil {
		oldPlayer.Close()
	}
}

// onWatchPartyCreate — кнопка «🍿 Создать общий просмотр» на карточке видео.
func (a *App) onWatchPartyCreate(msg ChatMessage) {
	if msg.FileID == "" || a.p2p == nil {
		return
	}
	if !a.ensureDependencies(false, true, "Просмотр видео", func() { a.onWatchPartyCreate(msg) }) {
		return
	}
	a.leaveOtherWatchParties(msg.FileID)
	selfNick := a.chatSelfNick()
	pct := a.localFileProgressPct(msg.FileID)

	a.wpMu.Lock()
	st := a.ensureWatchPartyLocked(msg.FileID, msg.ChannelID)
	st.Active = true
	st.Host = selfNick
	st.Joined = true
	st.Playing = false
	st.Position = 0
	st.UpdatedAt = time.Now()
	st.FileName = msg.FileName
	st.LastReported = pct
	st.SelfNick = selfNick
	st.NetErr = false
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    pct >= 100,
	}
	a.wpMu.Unlock()

	a.postWatchPartyAction(msg.FileID, selfNick, "create", pct, 0, false, msg.ChannelID, msg.FileName)
	a.wakeWatchPartyPoll()

	if pct < 100 {
		a.startFileDownload(msg, false)
	}
	a.refreshChatList(false)
}

// onWatchPartyJoin — кнопка «➕ Присоединиться» на карточке видео.
func (a *App) onWatchPartyJoin(msg ChatMessage) {
	if msg.FileID == "" || a.p2p == nil {
		return
	}
	if !a.ensureDependencies(false, true, "Просмотр видео", func() { a.onWatchPartyJoin(msg) }) {
		return
	}
	a.leaveOtherWatchParties(msg.FileID)
	selfNick := a.chatSelfNick()
	pct := a.localFileProgressPct(msg.FileID)

	a.wpMu.Lock()
	st := a.ensureWatchPartyLocked(msg.FileID, msg.ChannelID)
	st.Active = true
	st.Joined = true
	st.FileName = msg.FileName
	st.LastReported = pct
	st.SelfNick = selfNick
	st.NetErr = false
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    pct >= 100,
	}
	othersCount := len(st.Members)
	playing := st.Playing
	pos := st.Position
	if playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds()
	}
	st.UpdatedAt = time.Now()
	a.wpMu.Unlock()

	a.postWatchPartyAction(msg.FileID, selfNick, "join", pct, 0, true, msg.ChannelID, msg.FileName)
	a.wakeWatchPartyPoll()

	if pct < 100 {
		a.startFileDownload(msg, false)
	} else if playing || othersCount > 1 {
		a.ensureWatchPartyMPV(msg, !playing, pos)
	}
	a.refreshChatList(false)
}

// onWatchPartyTogglePlay — кнопка «▶ Старт для всех» / «⏸ Пауза для всех».
func (a *App) onWatchPartyTogglePlay(msg ChatMessage) {
	if msg.FileID == "" || a.p2p == nil {
		return
	}
	if !a.ensureDependencies(false, true, "Просмотр видео", func() { a.onWatchPartyTogglePlay(msg) }) {
		return
	}
	pct := a.localFileProgressPct(msg.FileID)
	if pct < 100 {
		dialog.ShowInformation("Совместный просмотр", "Сначала дождитесь загрузки видео до 100%.", a.win)
		return
	}
	selfNick := a.chatSelfNick()

	a.wpMu.Lock()
	st := a.ensureWatchPartyLocked(msg.FileID, msg.ChannelID)
	st.Active = true
	st.Joined = true
	st.SelfNick = selfNick
	newPlaying := !st.Playing
	st.Playing = newPlaying
	st.UpdatedAt = time.Now()
	pos := st.Position
	player := a.wpPlayer
	if player != nil && player.fileID == msg.FileID {
		player.mu.Lock()
		pos = player.lastPos
		player.mu.Unlock()
		st.Position = pos
	}
	a.wpMu.Unlock()

	action := "play"
	if !newPlaying {
		action = "pause"
	}

	if newPlaying {
		a.ensureWatchPartyMPV(msg, false, pos)
	} else if player != nil && player.fileID == msg.FileID {
		player.ApplyRemoteCommand("pause", pos)
	}

	a.postWatchPartyAction(msg.FileID, selfNick, action, 100, pos, false, msg.ChannelID, msg.FileName)
	a.wakeWatchPartyPoll()
	a.refreshChatList(false)
}

// reportWatchPartyProgress уведомляет участников об изменении процента загрузки файла.
func (a *App) reportWatchPartyProgress(fileID string, pct int) {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	selfNick := a.chatSelfNick()

	a.wpMu.Lock()
	st, ok := a.wpSessions[fileID]
	if !ok || st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return
	}
	if st.SelfNick == "" {
		st.SelfNick = selfNick
	}
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    pct >= 100,
	}
	// Отправляем по сети каждые 10% или при достижении 100%.
	shouldSend := pct == 100 || st.LastReported < 0 || pct-st.LastReported >= 10
	if shouldSend {
		st.LastReported = pct
	}
	chID := st.ChannelID
	nick := st.SelfNick
	playing := st.Playing
	pos := st.Position
	if playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds()
	}
	a.wpMu.Unlock()

	if shouldSend && a.p2p != nil {
		a.postWatchPartyAction(fileID, nick, "progress", pct, 0, false, chID, "")
	}

	// Если просмотр уже запущен, а мы только что докачали 100% — сразу открываем mpv.
	if pct == 100 && playing {
		if msg, found := a.findChatFileMessage(fileID); found {
			a.ensureWatchPartyMPV(msg, false, pos)
		}
	}
}

// postWatchPartyAction отправляет действие Watch Party на FileServer.
// Сетевые ошибки не закрывают mpv и не сбрасывают Joined — состояние
// восстановится автоматическим join при следующем успешном опросе.
func (a *App) postWatchPartyAction(fileID, nick, action string, progress int, position float64, reconcile bool, channelID uint32, fileName string) {
	if a.p2p == nil || fileID == "" {
		return
	}
	if strings.TrimSpace(nick) == "" {
		nick = "Вы"
	}
	go func() {
		snap, err := a.p2p.PostWatchParty(fileID, WatchPartyRequest{
			Nick:     nick,
			Action:   action,
			Progress: progress,
			Position: position,
		})
		if err != nil {
			a.setWatchPartyNetErr(fileID, true)
			return
		}
		a.setWatchPartyNetErr(fileID, false)
		if a.closing.Load() {
			return
		}
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.applyWatchPartySnapshot(fileID, channelID, fileName, snap, reconcile)
		})
	}()
}

func (a *App) setWatchPartyNetErr(fileID string, netErr bool) {
	a.wpMu.Lock()
	if st := a.wpSessions[fileID]; st != nil {
		st.NetErr = netErr
	}
	a.wpMu.Unlock()
}

func watchPartyMembersEqual(a, b map[string]WatchPartyMember) bool {
	if len(a) != len(b) {
		return false
	}
	for nick, ma := range a {
		mb, ok := b[nick]
		if !ok || ma.Nick != mb.Nick || ma.Progress != mb.Progress || ma.Ready != mb.Ready {
			return false
		}
	}
	return true
}

// applyWatchPartySnapshot применяет снимок сервера к локальному состоянию
// (вызывается в UI-потоке) и при необходимости синхронизирует mpv.
func (a *App) applyWatchPartySnapshot(fileID string, channelID uint32, fileName string, snap WatchPartySnapshot, reconcile bool) {
	if fileID == "" {
		return
	}
	a.wpMu.Lock()
	st := a.wpSessions[fileID]
	if !snap.Active {
		changed := false
		if st != nil {
			changed = st.Active || st.Host != "" || st.Playing || st.Position != 0 ||
				len(st.Members) > 0 || st.Seq != snap.Seq
			st.NetErr = false
			st.Active = false
			st.Host = ""
			st.Playing = false
			st.Position = 0
			st.Seq = snap.Seq
			st.Members = make(map[string]WatchPartyMember)
			if !st.Joined && (a.wpPlayer == nil || a.wpPlayer.fileID != fileID) {
				delete(a.wpSessions, fileID)
			}
		}
		a.wpMu.Unlock()
		if changed {
			a.refreshChatList(false)
		}
		return
	}

	if st == nil {
		if channelID == 0 || fileName == "" {
			if msg, found := a.findChatFileMessage(fileID); found {
				if channelID == 0 {
					channelID = msg.ChannelID
				}
				if fileName == "" {
					fileName = msg.FileName
				}
			}
		}
		st = a.ensureWatchPartyLocked(fileID, channelID)
	}
	oldActive := st.Active
	oldHost := st.Host
	oldPlaying := st.Playing
	oldSeq := st.Seq
	oldMembers := st.Members

	if channelID != 0 {
		st.ChannelID = channelID
	}
	if fileName != "" && st.FileName == "" {
		st.FileName = fileName
	}
	st.Active = true
	st.Host = snap.Host
	st.Playing = snap.Playing
	st.Position = snap.Position
	st.Seq = snap.Seq
	st.UpdatedAt = time.Now()
	st.NetErr = false
	st.Members = make(map[string]WatchPartyMember, len(snap.Members))
	for key, m := range snap.Members {
		nick := m.Nick
		if nick == "" {
			nick = key
		}
		st.Members[nick] = WatchPartyMember{
			Nick:     nick,
			Progress: m.Progress,
			Ready:    m.Ready || m.Progress >= 100,
		}
	}
	changed := !oldActive || oldHost != snap.Host || oldPlaying != snap.Playing ||
		oldSeq != snap.Seq || !watchPartyMembersEqual(oldMembers, st.Members)
	joined := st.Joined
	chID := st.ChannelID
	a.wpMu.Unlock()

	if reconcile && joined {
		a.reconcileWatchPartyWithSnapshot(fileID, chID, snap)
	}
	if changed {
		a.refreshChatList(false)
	}
}

// reconcileWatchPartyWithSnapshot сверяет серверное состояние с локальным mpv.
// Если состояние воспроизведения совпадает и позиции отличаются не более чем
// на 1.5 секунды, плеер не трогается.
func (a *App) reconcileWatchPartyWithSnapshot(fileID string, channelID uint32, snap WatchPartySnapshot) {
	if a.localFileProgressPct(fileID) < 100 {
		return
	}
	a.wpMu.Lock()
	player := a.wpPlayer
	a.wpMu.Unlock()

	if player != nil && player.fileID == fileID && !player.isClosed() {
		localPos, paused := player.getState()
		localPlaying := !paused
		stateChanged := snap.Playing != localPlaying
		diff := math.Abs(snap.Position - localPos)
		if stateChanged || diff > 0.75 {
			action := "pause"
			if snap.Playing {
				action = "play"
			}
			player.ApplyRemoteCommand(action, snap.Position)
		}
		return
	}

	if snap.Active && (snap.Playing || len(snap.Members) > 1) {
		msg, found := a.findChatFileMessage(fileID)
		if !found && channelID != 0 {
			msg = ChatMessage{FileID: fileID, ChannelID: channelID}
			found = true
		}
		if found {
			a.ensureWatchPartyMPV(msg, !snap.Playing, snap.Position)
		}
	}
}

type wpPollTarget struct {
	fileID    string
	channelID uint32
	fileName  string
	joined    bool
	nick      string
	pct       int
}

// watchPartyPollActive сообщает, есть ли активный локальный сеанс Watch Party,
// и есть ли видеокарточки открытой комнаты для редкого фонового опроса.
func (a *App) watchPartyPollActive() (active, room bool) {
	if a == nil || a.p2p == nil {
		return false, false
	}
	a.wpMu.Lock()
	for id, st := range a.wpSessions {
		if st == nil {
			continue
		}
		if st.Joined || (a.wpPlayer != nil && a.wpPlayer.fileID == id) {
			active = true
			break
		}
	}
	a.wpMu.Unlock()
	if active {
		return true, true
	}
	a.wpRoomMu.Lock()
	room = len(a.wpRoomVideos) > 0
	a.wpRoomMu.Unlock()
	return false, room
}

// watchPartyPollLoop опрашивает FileServer: активный просмотр каждые 250 мс,
// видеокарточки открытой комнаты — раз в ~1.75 с. В простое (нет активных
// сеансов и видеокарточек) тикер остановлен, цикл ждёт пробуждения.
func (a *App) watchPartyPollLoop() {
	const (
		fastInterval = 250 * time.Millisecond
		slowInterval = 1750 * time.Millisecond
	)
	var ticker *time.Ticker
	var tick <-chan time.Time
	fastMode := false
	tickCount := 0
	stopTicker := func() {
		if ticker != nil {
			ticker.Stop()
			ticker = nil
			tick = nil
		}
	}
	defer stopTicker()

	for {
		if a.closing.Load() {
			return
		}
		active, room := a.watchPartyPollActive()
		if !active && !room {
			fastMode = false
			stopTicker()
			select {
			case <-a.done:
				return
			case <-a.wpPollWake:
			}
			continue
		}
		wantFast := active
		if ticker == nil || fastMode != wantFast {
			stopTicker()
			interval := slowInterval
			if wantFast {
				interval = fastInterval
			}
			ticker = time.NewTicker(interval)
			tick = ticker.C
			fastMode = wantFast
			tickCount = 0
		}
		select {
		case <-a.done:
			return
		case <-a.wpPollWake:
		case <-tick:
			if a.closing.Load() {
				return
			}
			if fastMode {
				tickCount++
				a.pollWatchPartiesOnce(tickCount%7 == 1)
			} else {
				a.pollWatchPartiesOnce(true)
			}
		}
	}
}

func (a *App) pollWatchPartiesOnce(scanRoom bool) {
	if a.p2p == nil {
		return
	}
	var targets []wpPollTarget
	seen := make(map[string]bool)

	a.wpMu.Lock()
	for id, st := range a.wpSessions {
		if st == nil {
			continue
		}
		activeViewing := st.Joined || (a.wpPlayer != nil && a.wpPlayer.fileID == id)
		if !activeViewing {
			continue
		}
		targets = append(targets, wpPollTarget{
			fileID:    id,
			channelID: st.ChannelID,
			fileName:  st.FileName,
			joined:    st.Joined,
			nick:      st.SelfNick,
		})
		seen[id] = true
	}
	a.wpMu.Unlock()

	if scanRoom {
		a.wpRoomMu.Lock()
		room := append([]ChatMessage(nil), a.wpRoomVideos...)
		a.wpRoomMu.Unlock()
		for _, msg := range room {
			if msg.FileID == "" || seen[msg.FileID] {
				continue
			}
			seen[msg.FileID] = true
			targets = append(targets, wpPollTarget{
				fileID:    msg.FileID,
				channelID: msg.ChannelID,
				fileName:  msg.FileName,
			})
		}
	}

	for _, t := range targets {
		if a.closing.Load() {
			return
		}
		if t.joined {
			t.pct = a.localFileProgressPct(t.fileID)
		}
		snap, err := a.pollWatchPartyTarget(t)
		if err != nil || a.closing.Load() {
			continue
		}
		target := t
		snapshot := snap
		fyne.Do(func() {
			if a.closing.Load() {
				return
			}
			a.applyWatchPartySnapshot(target.fileID, target.channelID, target.fileName, snapshot, true)
		})
	}
}

func (a *App) pollWatchPartyTarget(t wpPollTarget) (WatchPartySnapshot, error) {
	var zero WatchPartySnapshot
	if t.joined {
		a.wpMu.Lock()
		st := a.wpSessions[t.fileID]
		joined := st != nil && st.Joined
		netErr := st != nil && st.NetErr
		nick := t.nick
		if st != nil && st.SelfNick != "" {
			nick = st.SelfNick
		}
		a.wpMu.Unlock()
		if strings.TrimSpace(nick) == "" {
			nick = "Вы"
		}
		if joined && netErr {
			// Связь с FileServer восстановилась — заново вступаем в просмотр.
			snap, err := a.p2p.PostWatchParty(t.fileID, WatchPartyRequest{
				Nick:     nick,
				Action:   "join",
				Progress: t.pct,
			})
			if err != nil {
				a.setWatchPartyNetErr(t.fileID, true)
				return zero, err
			}
			a.setWatchPartyNetErr(t.fileID, false)
			// После авто-переподключения оставляем только этот Watch Party.
			recoveredFileID := t.fileID
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				a.leaveOtherWatchParties(recoveredFileID)
			})
			return snap, nil
		}
		snap, err := a.p2p.FetchWatchParty(t.fileID)
		if err != nil {
			a.setWatchPartyNetErr(t.fileID, true)
			return zero, err
		}
		a.setWatchPartyNetErr(t.fileID, false)
		if joined && !snap.Active {
			snap, err = a.p2p.PostWatchParty(t.fileID, WatchPartyRequest{
				Nick:     nick,
				Action:   "join",
				Progress: t.pct,
			})
			if err != nil {
				a.setWatchPartyNetErr(t.fileID, true)
				return zero, err
			}
			a.setWatchPartyNetErr(t.fileID, false)
		}
		return snap, nil
	}
	return a.p2p.FetchWatchParty(t.fileID)
}

// ensureWatchPartyMPV открывает или синхронизирует локальный mpv.exe для активного просмотра.
func (a *App) ensureWatchPartyMPV(msg ChatMessage, startPaused bool, startPos float64) {
	a.wpMu.Lock()
	if a.wpPlayer != nil && a.wpPlayer.fileID == msg.FileID && !a.wpPlayer.isClosed() {
		p := a.wpPlayer
		a.wpMu.Unlock()
		act := "play"
		if startPaused {
			act = "pause"
		}
		p.ApplyRemoteCommand(act, startPos)
		return
	}
	if a.wpPlayer != nil {
		old := a.wpPlayer
		a.wpPlayer = nil
		old.Close()
	}
	a.wpMu.Unlock()

	if a.p2p == nil {
		return
	}
	stCard := a.getFileCard(msg.FileID)
	name := msg.FileName
	if name == "" && stCard.Meta != nil {
		name = stCard.Meta.Name
	}
	path := a.p2p.LocalPathByIDName(msg.FileID, name)
	if _, err := os.Stat(path); err != nil && stCard.Meta != nil {
		path = a.p2p.LocalPath(*stCard.Meta)
	}
	if _, err := os.Stat(path); err != nil {
		return
	}

	a.stopAllVideoPlayers(msg.FileID)
	ctrl, err := StartMPVParty(msg.FileID, path, a.cfg.StreamWindowGeometry, startPaused, startPos,
		func(fileID, action string, pos float64) {
			if a.closing.Load() {
				return
			}
			fyne.Do(func() {
				a.onLocalMPVAction(fileID, action, pos)
			})
		},
		func(fileID string) {
			a.wpMu.Lock()
			wasActive := a.wpPlayer != nil && a.wpPlayer.fileID == fileID
			if wasActive {
				a.wpPlayer = nil
			}
			chID := msg.ChannelID
			if st := a.wpSessions[fileID]; st != nil && st.ChannelID != 0 {
				chID = st.ChannelID
			}
			a.wpMu.Unlock()

			if wasActive {
				a.flushStreamWindowGeometry()
			}
			if wasActive && !a.closing.Load() {
				fyne.Do(func() {
					if a.closing.Load() {
						return
					}
					a.onWatchPartyLeave(ChatMessage{FileID: fileID, ChannelID: chID})
				})
			}
		},
		a.queueStreamWindowGeometry,
	)
	if err != nil {
		dialog.ShowError(err, a.win)
		return
	}

	a.wpMu.Lock()
	a.wpPlayer = ctrl
	a.wpMu.Unlock()
}

// onLocalMPVAction рассылает другим участникам паузу/пуск/перемотку, сделанную в своём окне mpv.
func (a *App) onLocalMPVAction(fileID, action string, pos float64) {
	a.wpMu.Lock()
	st, ok := a.wpSessions[fileID]
	if !ok || st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return
	}
	switch action {
	case "play":
		st.Playing = true
		st.Position = pos
		st.UpdatedAt = time.Now()
	case "pause":
		st.Playing = false
		st.Position = pos
		st.UpdatedAt = time.Now()
	case "seek":
		st.Position = pos
		st.UpdatedAt = time.Now()
	}
	chID := st.ChannelID
	nick := st.SelfNick
	if strings.TrimSpace(nick) == "" {
		nick = a.chatSelfNick()
	}
	a.wpMu.Unlock()

	a.postWatchPartyAction(fileID, nick, action, 100, pos, false, chID, "")
	a.refreshChatList(false)
}

// stopWatchPartyPlayer закрывает окно mpv при завершении программы.
func (a *App) stopWatchPartyPlayer() {
	a.wpMu.Lock()
	p := a.wpPlayer
	a.wpPlayer = nil
	a.wpMu.Unlock()
	if p != nil {
		p.Close()
	}
}

// formatWatchPartyMembers форматирует строку готовности участников для карточки видео.
func formatWatchPartyMembers(members map[string]WatchPartyMember) string {
	if len(members) == 0 {
		return "участников пока нет"
	}
	keys := make([]string, 0, len(members))
	for k := range members {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		m := members[k]
		if m.Ready || m.Progress >= 100 {
			parts = append(parts, fmt.Sprintf("%s [100%%]", m.Nick))
		} else {
			parts = append(parts, fmt.Sprintf("%s [%d%%]", m.Nick, m.Progress))
		}
	}
	return strings.Join(parts, "\n")
}

// onWatchPartyLeave выходит из текущего совместного просмотра (или закрывает его).
func (a *App) onWatchPartyLeave(msg ChatMessage) {
	if msg.FileID == "" {
		return
	}
	nick := a.chatSelfNick()
	sendNick := nick
	var playerToClose *mpvPartyPlayer
	a.wpMu.Lock()
	if a.wpSessions != nil {
		if st := a.wpSessions[msg.FileID]; st != nil {
			leaveNick := nick
			if strings.TrimSpace(st.SelfNick) != "" {
				leaveNick = st.SelfNick
				sendNick = leaveNick
			}
			if st.Members != nil {
				delete(st.Members, leaveNick)
				delete(st.Members, nick)
			}
			if len(st.Members) == 0 {
				delete(a.wpSessions, msg.FileID)
				st.Joined = false
			} else {
				st.Joined = false
				st.Active = true
				if st.Host == leaveNick || st.Host == nick {
					for k := range st.Members {
						st.Host = k
						break
					}
				}
			}
		}
	}
	if a.wpPlayer != nil && a.wpPlayer.fileID == msg.FileID {
		playerToClose = a.wpPlayer
		a.wpPlayer = nil
	}
	a.wpMu.Unlock()

	if playerToClose != nil {
		playerToClose.Close()
	}
	a.wakeWatchPartyPoll()
	if a.p2p != nil {
		p2p := a.p2p
		go func() {
			_, _ = p2p.PostWatchParty(msg.FileID, WatchPartyRequest{Nick: sendNick, Action: "leave"})
		}()
	}
	a.refreshChatList(false)
}

// stopAllVideoPlayers закрывает любое ранее открытое окно mpv (одиночное или другой Watch Party).
func (a *App) stopAllVideoPlayers(keepWatchFileID string) {
	a.wpMu.Lock()
	solo := a.soloMPVCmd
	a.soloMPVCmd = nil

	var oldParty *mpvPartyPlayer
	var oldFileID string
	if a.wpPlayer != nil && a.wpPlayer.fileID != keepWatchFileID {
		oldParty = a.wpPlayer
		oldFileID = a.wpPlayer.fileID
		a.wpPlayer = nil
	}
	a.wpMu.Unlock()

	if solo != nil && solo.Process != nil {
		_ = solo.Process.Kill()
	}
	if oldParty != nil {
		oldParty.Close()
		if oldFileID != "" && oldFileID != keepWatchFileID {
			a.onWatchPartyLeave(ChatMessage{FileID: oldFileID})
		}
	}
}
