package main

import (
	"bufio"
	"encoding/json"
	"fmt"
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
	kernel32DLL      = syscall.NewLazyDLL("kernel32.dll")
	procWaitNamedPip = kernel32DLL.NewProc("WaitNamedPipeW")
)

// waitNamedPipe ожидает появления именованного канала Windows до timeoutMs миллисекунд.
func waitNamedPipe(pipePath string, timeoutMs uint32) bool {
	ptr, err := syscall.UTF16PtrFromString(pipePath)
	if err != nil {
		return false
	}
	r, _, _ := procWaitNamedPip.Call(uintptr(unsafe.Pointer(ptr)), uintptr(timeoutMs))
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
	UpdatedAt    time.Time
	LastReported int
	Members      map[string]WatchPartyMember
}

// mpvPartyPlayer оборачивает MPVController для активного сеанса Watch Party.
type mpvPartyPlayer = MPVController

// MPVController управляет одним локальным окном mpv.exe через Windows Named Pipe (JSON IPC).
type MPVController struct {
	mu            sync.Mutex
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
func StartMPVParty(fileID, localPath string, startPaused bool, startPos float64, onAction func(string, string, float64), onExit func(string)) (*MPVController, error) {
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
	pipePath := fmt.Sprintf(`\\.\pipe\minidiscord_mpv_%s_%d`, safeID, time.Now().UnixNano()%1000000)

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

	go ctrl.connectAndLoop()
	go func() {
		_ = cmd.Wait()
		ctrl.Close()
		if ctrl.OnExit != nil {
			ctrl.OnExit(fileID)
		}
	}()

	return ctrl, nil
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

	scanner := bufio.NewScanner(f)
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
					suppressed := time.Now().Before(c.suppressUntil)
					pos := c.lastPos
					c.mu.Unlock()

					if changed && !suppressed && c.OnLocalAction != nil {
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

func (c *MPVController) sendRaw(jsonLine string) {
	c.mu.Lock()
	f := c.pipe
	c.mu.Unlock()
	if f == nil {
		return
	}
	_, _ = f.Write([]byte(jsonLine + "\n"))
}

// ApplyRemoteCommand применяет команду от другого участника (play/pause/seek),
// временно подавляя обратную отправку (suppressUntil), чтобы избежать эха.
func (c *MPVController) ApplyRemoteCommand(action string, position float64) {
	c.mu.Lock()
	c.suppressUntil = time.Now().Add(900 * time.Millisecond)
	diff := position - c.lastPos
	if diff < 0 {
		diff = -diff
	}
	needSeek := position >= 0 && (action == "seek" || diff > 1.5)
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

	if needSeek {
		c.sendRaw(fmt.Sprintf(`{"command":["seek",%.3f,"absolute"]}`, position))
	}
	switch action {
	case "pause":
		c.sendRaw(`{"command":["set_property","pause",true]}`)
	case "play":
		c.sendRaw(`{"command":["set_property","pause",false]}`)
	}
}

func (c *MPVController) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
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

// onWatchPartyCreate — кнопка «🍿 Создать общий просмотр» на карточке видео.
func (a *App) onWatchPartyCreate(msg ChatMessage) {
	if !a.connected || msg.FileID == "" {
		return
	}
	selfNick := a.chatSelfNick()
	pct := a.localFileProgressPct(msg.FileID)

	a.wpMu.Lock()
	st := a.ensureWatchPartyLocked(msg.FileID, msg.ChannelID)
	st.Active = true
	st.Host = selfNick
	st.Joined = true
	st.Playing = false
	st.Position = 0
	st.FileName = msg.FileName
	st.LastReported = pct
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    pct >= 100,
	}
	a.wpMu.Unlock()

	go func() {
		_ = a.mumble.SendWatchPartyEvent(msg.ChannelID, msg.FileID, "create", pct, 0)
	}()

	if pct < 100 {
		a.startFileDownload(msg, false)
	}
	a.refreshChatList(false)
}

// onWatchPartyJoin — кнопка «➕ Присоединиться» на карточке видео.
func (a *App) onWatchPartyJoin(msg ChatMessage) {
	if !a.connected || msg.FileID == "" {
		return
	}
	selfNick := a.chatSelfNick()
	pct := a.localFileProgressPct(msg.FileID)

	a.wpMu.Lock()
	st := a.ensureWatchPartyLocked(msg.FileID, msg.ChannelID)
	st.Active = true
	st.Joined = true
	st.FileName = msg.FileName
	st.LastReported = pct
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

	go func() {
		_ = a.mumble.SendWatchPartyEvent(msg.ChannelID, msg.FileID, "join", pct, 0)
	}()

	if pct < 100 {
		a.startFileDownload(msg, false)
	} else if playing || othersCount > 1 {
		a.ensureWatchPartyMPV(msg, !playing, pos)
	}
	a.refreshChatList(false)
}

// onWatchPartyTogglePlay — кнопка «▶ Старт для всех» / «⏸ Пауза для всех».
func (a *App) onWatchPartyTogglePlay(msg ChatMessage) {
	if !a.connected || msg.FileID == "" {
		return
	}
	pct := a.localFileProgressPct(msg.FileID)
	if pct < 100 {
		dialog.ShowInformation("Совместный просмотр", "Сначала дождитесь загрузки видео до 100%.", a.win)
		return
	}

	a.wpMu.Lock()
	st := a.ensureWatchPartyLocked(msg.FileID, msg.ChannelID)
	st.Active = true
	st.Joined = true
	newPlaying := !st.Playing
	st.Playing = newPlaying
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

	go func() {
		_ = a.mumble.SendWatchPartyEvent(msg.ChannelID, msg.FileID, action, 100, pos)
	}()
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
	othersCount := len(st.Members)
	playing := st.Playing
	pos := st.Position
	if playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds()
	}
	st.UpdatedAt = time.Now()
	a.wpMu.Unlock()

	if shouldSend && a.connected {
		go func() {
			_ = a.mumble.SendWatchPartyEvent(chID, fileID, "progress", pct, 0)
		}()
	}

	// Если просмотр уже запущен, а мы только что докачали 100% — сразу открываем mpv.
	if pct == 100 && playing {
		if msg, found := a.findChatFileMessage(fileID); found {
			a.ensureWatchPartyMPV(msg, false, pos)
		}
	}
}

// handleWatchPartyEvent обрабатывает входящие команды синхронизации [WP:...] в UI-потоке.
func (a *App) handleWatchPartyEvent(ev WatchPartyEvent) {
	if ev.FileID == "" || ev.IsSelf {
		return
	}

	a.wpMu.Lock()
	if ev.Action == "leave" {
		if st, exists := a.wpSessions[ev.FileID]; exists && st != nil {
			if st.Members != nil {
				delete(st.Members, ev.Sender)
			}
			if len(st.Members) == 0 {
				delete(a.wpSessions, ev.FileID)
			} else if st.Host == ev.Sender {
				for k := range st.Members {
					st.Host = k
					break
				}
			}
		}
		a.wpMu.Unlock()
		a.refreshChatList(false)
		return
	}
	st := a.ensureWatchPartyLocked(ev.FileID, ev.ChannelID)
	st.Active = true
	st.UpdatedAt = time.Now()

	switch ev.Action {
	case "create":
		st.Host = ev.Sender
		st.Playing = false
		st.Position = 0
		st.Members[ev.Sender] = WatchPartyMember{
			Nick:     ev.Sender,
			Progress: ev.Progress,
			Ready:    ev.Progress >= 100,
		}
	case "join", "progress":
		st.Members[ev.Sender] = WatchPartyMember{
			Nick:     ev.Sender,
			Progress: ev.Progress,
			Ready:    ev.Progress >= 100,
		}
	case "play", "sync_play":
		st.Playing = true
		st.Position = ev.Position
		st.UpdatedAt = time.Now()
	case "pause", "sync_pause":
		st.Playing = false
		st.Position = ev.Position
		st.UpdatedAt = time.Now()
	case "seek":
		st.Position = ev.Position
		st.UpdatedAt = time.Now()
	}

	joined := st.Joined
	othersCount := len(st.Members)
	playing := st.Playing
	pos := st.Position
	updatedAt := st.UpdatedAt
	chID := st.ChannelID
	player := a.wpPlayer
	a.wpMu.Unlock()

	// Если к просмотру присоединился (или вернулся) участник, а у нас уже открыт mpv —
	// отправляем ему точную текущую позицию и состояние (play/pause).
	if ev.Action == "join" && joined && player != nil && player.fileID == ev.FileID {
		curPos := pos
		syncAction := "sync_pause"
		if playing {
			syncAction = "sync_play"
			if !updatedAt.IsZero() {
				curPos += time.Since(updatedAt).Seconds()
			}
		}
		go func() {
			_ = a.mumble.SendWatchPartyEvent(chID, ev.FileID, syncAction, 100, curPos)
		}()
	}

	if joined && a.localFileProgressPct(ev.FileID) >= 100 {
		switch ev.Action {
		case "play", "sync_play":
			if msg, found := a.findChatFileMessage(ev.FileID); found {
				a.ensureWatchPartyMPV(msg, false, pos)
			}
		case "pause":
			if player != nil && player.fileID == ev.FileID {
				player.ApplyRemoteCommand("pause", pos)
			}
		case "sync_pause":
			if player != nil && player.fileID == ev.FileID {
				player.ApplyRemoteCommand("pause", pos)
			} else if msg, found := a.findChatFileMessage(ev.FileID); found {
				a.ensureWatchPartyMPV(msg, true, pos)
			}
		case "seek":
			if player != nil && player.fileID == ev.FileID {
				player.ApplyRemoteCommand("seek", pos)
			} else if playing {
				if msg, found := a.findChatFileMessage(ev.FileID); found {
					a.ensureWatchPartyMPV(msg, false, pos)
				}
			}
		}
	}

	a.refreshChatList(false)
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
	ctrl, err := StartMPVParty(msg.FileID, path, startPaused, startPos,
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

			if wasActive && !a.closing.Load() {
				fyne.Do(func() {
					if a.closing.Load() {
						return
					}
					a.onWatchPartyLeave(ChatMessage{FileID: fileID, ChannelID: chID})
				})
			}
		},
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
	a.wpMu.Unlock()

	if a.connected {
		go func() {
			_ = a.mumble.SendWatchPartyEvent(chID, fileID, action, 100, pos)
		}()
	}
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
	a.wpMu.Lock()
	if a.wpSessions != nil {
		if st := a.wpSessions[msg.FileID]; st != nil {
			if st.Members != nil {
				delete(st.Members, nick)
			}
			if len(st.Members) == 0 {
				delete(a.wpSessions, msg.FileID)
			} else {
				st.Joined = false
				st.Active = true
				if st.Host == nick {
					for k := range st.Members {
						st.Host = k
						break
					}
				}
			}
		}
	}
	a.wpMu.Unlock()

	if a.wpPlayer != nil && a.wpPlayer.fileID == msg.FileID {
		a.stopWatchPartyPlayer()
	}
	go func() { _ = a.mumble.SendWatchPartyEvent(msg.ChannelID, msg.FileID, "leave", 0, 0) }()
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
