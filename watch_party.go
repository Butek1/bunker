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

// normalizeWatchPartySpeed приводит скорость просмотра к диапазону 0.25..4.0.
func normalizeWatchPartySpeed(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 1
	}
	if v < 0.25 {
		v = 0.25
	}
	if v > 4 {
		v = 4
	}
	return math.Round(v*100) / 100
}

// watchPartyState — состояние совместного просмотра конкретной карточки видео.
type watchPartyState struct {
	Active        bool
	ChannelID     uint32
	FileID        string
	FileName      string
	Host          string
	Joined        bool
	Playing       bool
	Position      float64
	Speed         float64
	Seq           int64
	UpdatedAt     time.Time
	LastReported  int
	Members       map[string]WatchPartyMember
	SelfNick      string
	NetErr        bool
	LocalActionID int64
	LocalPending  bool
	LocalActionAt time.Time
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
	speed         float64
	suppressUntil time.Time
	seekPendingAt time.Time
	localActionAt time.Time
	closed        bool
	streamRelease func()

	// OnLocalAction вызывается при действиях пользователя в окне mpv ("play", "pause", "seek").
	OnLocalAction func(fileID, action string, position float64)
	// OnExit вызывается при закрытии окна mpv.
	OnExit func(fileID string)
}

const (
	// mpvSeekPendingTTL: сколько ждём обновления time-pos после события seek.
	mpvSeekPendingTTL = 1500 * time.Millisecond
	// mpvSeekJumpThreshold: скачок time-pos без события seek, считающийся перемоткой.
	mpvSeekJumpThreshold = 1.0
	// watchPartyLocalActionGuard: сколько не откатываем mpv после локального действия,
	// пока действие не дойдёт до сервера и не вернётся в снимке.
	watchPartyLocalActionGuard = 1200 * time.Millisecond
)

// StartMPVParty запускает mpv.exe для файла localPath с открытым JSON IPC-пайпом.
// streamRelease, если задан, вызывается при закрытии плеера (остановка потока).
func StartMPVParty(fileID, localPath, geometry string, startPaused bool, startPos, startSpeed float64, streamRelease func(), onAction func(string, string, float64), onExit func(string), onGeometryChange func(string)) (*MPVController, error) {
	startSpeed = normalizeWatchPartySpeed(startSpeed)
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
	if math.Abs(startSpeed-1) > 0.001 {
		args = append(args, fmt.Sprintf("--speed=%.2f", startSpeed))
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
		speed:         startSpeed,
		suppressUntil: time.Now().Add(1500 * time.Millisecond),
		streamRelease: streamRelease,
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
	c.sendRaw(`{"command":["observe_property",3,"speed"]}`)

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
			c.handleSeekEvent()
			continue
		}

		if ev.Event == "property-change" {
			switch ev.Name {
			case "time-pos":
				var pos float64
				if json.Unmarshal(ev.Data, &pos) == nil {
					c.handleTimePosChange(pos)
				}
			case "pause":
				var paused bool
				if json.Unmarshal(ev.Data, &paused) == nil {
					c.handlePauseChange(paused)
				}
			case "speed":
				var speed float64
				if json.Unmarshal(ev.Data, &speed) == nil {
					c.handleSpeedChange(speed)
				}
			}
		}
	}
}

// handleSeekEvent запоминает, что mpv начал перемотку. Сам mpv сначала шлёт
// событие seek, и только затем обновляет time-pos на новую позицию. Раньше
// здесь отправлялась старая c.lastPos — из-за гонки двух POST перемотка могла
// откатываться назад.
func (c *MPVController) handleSeekEvent() {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if now.Before(c.suppressUntil) {
		// Это эхо удалённой перемотки.
		c.seekPendingAt = time.Time{}
		return
	}
	c.seekPendingAt = now
}

// handleTimePosChange обновляет позицию и сообщает о локальной перемотке.
// Источником новой позиции всегда служит time-pos, а не событие seek.
func (c *MPVController) handleTimePosChange(pos float64) {
	if math.IsNaN(pos) || math.IsInf(pos, 0) || pos < 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	diff := math.Abs(pos - c.lastPos)
	suppressed := now.Before(c.suppressUntil)
	pending := !c.seekPendingAt.IsZero() && now.Sub(c.seekPendingAt) <= mpvSeekPendingTTL
	c.seekPendingAt = time.Time{}
	c.lastPos = pos
	if !suppressed && !c.closed && (pending || diff > mpvSeekJumpThreshold) {
		c.localActionAt = now
	}
	closed := c.closed
	onLocalAction := c.OnLocalAction
	fileID := c.fileID
	c.mu.Unlock()

	if suppressed || closed || onLocalAction == nil {
		return
	}
	if pending || diff > mpvSeekJumpThreshold {
		onLocalAction(fileID, "seek", pos)
	}
}

func (c *MPVController) handlePauseChange(paused bool) {
	now := time.Now()
	c.mu.Lock()
	changed := c.paused != paused
	c.paused = paused
	pos := c.lastPos
	if changed && !c.closed {
		c.localActionAt = now
	}
	closed := c.closed
	onLocalAction := c.OnLocalAction
	fileID := c.fileID
	c.mu.Unlock()

	// Эхо собственной удалённой команды не проходит проверку changed
	// (c.paused уже обновлён оптимистично), поэтому локальный пользователь
	// может ставить паузу/плей сразу после синхронизации — событие не подавляем.
	if changed && !closed && onLocalAction != nil {
		act := "play"
		if paused {
			act = "pause"
		}
		onLocalAction(fileID, act, pos)
	}
}

// handleSpeedChange обновляет скорость и сообщает о локальном изменении.
// Эхо удалённой команды не рассылается обратно: ApplyRemoteSpeed заранее
// обновляет c.speed, поэтому changed=false.
func (c *MPVController) handleSpeedChange(speed float64) {
	if math.IsNaN(speed) || math.IsInf(speed, 0) || speed <= 0 {
		return
	}
	speed = normalizeWatchPartySpeed(speed)
	now := time.Now()
	c.mu.Lock()
	if c.speed <= 0 {
		c.speed = 1
	}
	changed := math.Abs(c.speed-speed) > 0.005
	c.speed = speed
	if changed && !c.closed {
		c.localActionAt = now
	}
	closed := c.closed
	onLocalAction := c.OnLocalAction
	fileID := c.fileID
	c.mu.Unlock()

	if changed && !closed && onLocalAction != nil {
		onLocalAction(fileID, "speed", speed)
	}
}

// ApplyRemoteSpeed применяет скорость от другого участника без обратной отправки.
func (c *MPVController) ApplyRemoteSpeed(speed float64) {
	speed = normalizeWatchPartySpeed(speed)
	c.mu.Lock()
	if c.pipe == nil || c.closed {
		c.mu.Unlock()
		return
	}
	c.suppressUntil = time.Now().Add(900 * time.Millisecond)
	if c.speed <= 0 {
		c.speed = 1
	}
	changed := math.Abs(c.speed-speed) > 0.005
	c.speed = speed
	c.mu.Unlock()
	if changed {
		c.sendRaw(fmt.Sprintf(`{"command":["set_property","speed",%.2f]}`, speed))
	}
}

// getSpeed возвращает последнюю известную скорость mpv.
func (c *MPVController) getSpeed() float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.speed <= 0 {
		return 1
	}
	return c.speed
}

// localActionRecent сообщает, что пользователь недавно сам управлял mpv.
func (c *MPVController) localActionRecent(maxAge time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.localActionAt.IsZero() && time.Since(c.localActionAt) < maxAge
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
	c.seekPendingAt = time.Time{}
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
	release := c.streamRelease
	c.streamRelease = nil
	c.mu.Unlock()

	if f != nil {
		_ = f.Close()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	if release != nil {
		release()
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
			Speed:        1,
			LastReported: -1,
			Members:      make(map[string]WatchPartyMember),
		}
		a.wpSessions[fileID] = st
	}
	if st.Speed <= 0 {
		st.Speed = 1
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

// isP2POnlyFile сообщает, что файл раздаётся напрямую без серверных байт:
// его можно смотреть в Watch Party из потока, не дожидаясь 100% загрузки.
func (a *App) isP2POnlyFile(fileID string) bool {
	if a == nil {
		return false
	}
	if a.p2p != nil && a.p2p.IsP2POnly(fileID) {
		return true
	}
	st := a.getFileCard(fileID)
	return st.Meta != nil && st.Meta.P2POnly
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
	st.Speed = 1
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
		pos += time.Since(st.UpdatedAt).Seconds() * normalizeWatchPartySpeed(st.Speed)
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
	if pct < 100 && !a.isP2POnlyFile(msg.FileID) {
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
	var localID int64
	if a.p2p != nil {
		st.LocalActionID++
		localID = st.LocalActionID
		st.LocalPending = true
		st.LocalActionAt = time.Now()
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

	if localID > 0 {
		a.postLocalWatchPartyPlayback(msg.FileID, selfNick, action, pos, 0, msg.ChannelID, localID)
	} else {
		a.postWatchPartyAction(msg.FileID, selfNick, action, 100, pos, false, msg.ChannelID, msg.FileName)
	}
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
		pos += time.Since(st.UpdatedAt).Seconds() * normalizeWatchPartySpeed(st.Speed)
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

const wpSendQueueLimit = 64

// wpSendJob — отложенное действие Watch Party, отправляемое строго по очереди,
// чтобы быстрые перемотки/паузы не обгоняли друг друга по сети.
type wpSendJob struct {
	fileID    string
	nick      string
	action    string
	progress  int
	position  float64
	speed     float64
	reconcile bool
	channelID uint32
	fileName  string
	localID   int64
}

// postWatchPartyAction ставит действие Watch Party в очередь отправки.
// Сетевые ошибки не закрывают mpv и не сбрасывают Joined — состояние
// восстановится автоматическим join при следующем успешном опросе.
func (a *App) postWatchPartyAction(fileID, nick, action string, progress int, position float64, reconcile bool, channelID uint32, fileName string, speed ...float64) {
	if a.p2p == nil || fileID == "" {
		return
	}
	if strings.TrimSpace(nick) == "" {
		nick = "Вы"
	}
	spd := 0.0
	if len(speed) > 0 {
		spd = speed[0]
	}
	a.enqueueWatchPartyAction(wpSendJob{
		fileID:    fileID,
		nick:      nick,
		action:    action,
		progress:  progress,
		position:  position,
		speed:     spd,
		reconcile: reconcile,
		channelID: channelID,
		fileName:  fileName,
	})
}

// postLocalWatchPartyPlayback ставит в очередь локальное действие mpv
// (play/pause/seek/speed) с идентификатором, по которому его ответ отличим от
// ответов на предыдущие действия.
func (a *App) postLocalWatchPartyPlayback(fileID, nick, action string, position, speed float64, channelID uint32, localID int64) {
	if a.p2p == nil || fileID == "" {
		return
	}
	if strings.TrimSpace(nick) == "" {
		nick = "Вы"
	}
	a.enqueueWatchPartyAction(wpSendJob{
		fileID:    fileID,
		nick:      nick,
		action:    action,
		progress:  100,
		position:  position,
		speed:     speed,
		channelID: channelID,
		localID:   localID,
	})
}

func (a *App) enqueueWatchPartyAction(job wpSendJob) {
	if a == nil || job.fileID == "" {
		return
	}
	a.wpSendMu.Lock()
	if len(a.wpSendQueue) >= wpSendQueueLimit {
		// Очередь переполнена (обычно при серии перемоток): выбрасываем самое
		// старое действие, чтобы последнее состояние точно дошло до сервера.
		a.wpSendQueue[0] = wpSendJob{}
		a.wpSendQueue = a.wpSendQueue[1:]
	}
	a.wpSendQueue = append(a.wpSendQueue, job)
	a.wpSendMu.Unlock()
	a.wakeWatchPartyPoll()
}

// drainWatchPartySendQueue выполняется в существующем цикле Watch Party,
// без создания отдельной горутины на каждое действие.
func (a *App) drainWatchPartySendQueue() {
	for {
		if a.closing.Load() {
			return
		}
		a.wpSendMu.Lock()
		if len(a.wpSendQueue) == 0 {
			if a.wpSendQueue != nil {
				a.wpSendQueue = nil
			}
			a.wpSendMu.Unlock()
			return
		}
		job := a.wpSendQueue[0]
		a.wpSendQueue[0] = wpSendJob{}
		a.wpSendQueue = a.wpSendQueue[1:]
		a.wpSendMu.Unlock()
		a.performWatchPartyAction(job)
	}
}

func (a *App) performWatchPartyAction(job wpSendJob) {
	if a.p2p == nil || job.fileID == "" {
		return
	}
	snap, err := a.p2p.PostWatchParty(job.fileID, WatchPartyRequest{
		Nick:     job.nick,
		Action:   job.action,
		Progress: job.progress,
		Position: job.position,
		Speed:    job.speed,
	})
	if err != nil {
		a.setWatchPartyNetErr(job.fileID, true)
		if job.localID > 0 {
			a.clearWatchPartyLocalPendingOnFail(job.fileID, job.localID)
		}
		return
	}
	a.setWatchPartyNetErr(job.fileID, false)
	if a.closing.Load() {
		return
	}
	fileID := job.fileID
	channelID := job.channelID
	fileName := job.fileName
	reconcile := job.reconcile
	localID := job.localID
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		a.applyWatchPartySnapshotWithLocal(fileID, channelID, fileName, snap, reconcile, localID)
	})
}

func (a *App) clearWatchPartyLocalPendingOnFail(fileID string, localID int64) {
	a.wpMu.Lock()
	if st := a.wpSessions[fileID]; st != nil && st.LocalActionID == localID {
		st.LocalPending = false
		st.LocalActionAt = time.Time{}
	}
	a.wpMu.Unlock()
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
	a.applyWatchPartySnapshotWithLocal(fileID, channelID, fileName, snap, reconcile, 0)
}

func (a *App) applyWatchPartySnapshotWithLocal(fileID string, channelID uint32, fileName string, snap WatchPartySnapshot, reconcile bool, localID int64) {
	if fileID == "" {
		return
	}
	a.wpMu.Lock()
	st := a.wpSessions[fileID]
	if !snap.Active {
		// Активную локальную сессию не гасим устаревшим/пустым снимком:
		// при реальном исчезновении комнаты pollWatchPartyTarget сначала
		// пересоздаст её через join и вернёт уже активный снимок.
		if st != nil && st.Active && st.Joined {
			st.NetErr = false
			a.wpMu.Unlock()
			return
		}
		changed := false
		if st != nil {
			changed = st.Active || st.Host != "" || st.Playing || st.Position != 0 ||
				normalizeWatchPartySpeed(st.Speed) != 1 ||
				len(st.Members) > 0 || st.Seq != snap.Seq
			st.NetErr = false
			st.Active = false
			st.Host = ""
			st.Playing = false
			st.Position = 0
			st.Speed = 1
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
	if st.Active && st.Seq > 0 && snap.Seq > 0 && snap.Seq < st.Seq {
		// Запоздавший ответ на более старый GET/POST.
		st.NetErr = false
		a.wpMu.Unlock()
		return
	}
	now := time.Now()
	if st.LocalPending && !st.LocalActionAt.IsZero() && now.Sub(st.LocalActionAt) > 3*time.Second {
		st.LocalPending = false
	}
	latestLocalAck := localID > 0 && st.LocalActionID == localID
	ignoreLocalPlayback := st.Joined && st.LocalPending && !latestLocalAck
	if latestLocalAck {
		st.LocalPending = false
	}

	oldActive := st.Active
	oldHost := st.Host
	oldPlaying := st.Playing
	oldSeq := st.Seq
	oldPosition := st.Position
	oldSpeed := normalizeWatchPartySpeed(st.Speed)
	oldMembers := st.Members

	if channelID != 0 {
		st.ChannelID = channelID
	}
	if fileName != "" && st.FileName == "" {
		st.FileName = fileName
	}
	st.Active = true
	st.Host = snap.Host
	st.Seq = snap.Seq
	st.NetErr = false
	if !ignoreLocalPlayback {
		st.Playing = snap.Playing
		st.Position = snap.Position
		st.Speed = normalizeWatchPartySpeed(snap.Speed)
		st.UpdatedAt = now
	}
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
	changed := !oldActive || oldHost != st.Host || oldPlaying != st.Playing ||
		oldSeq != st.Seq || oldPosition != st.Position || oldSpeed != st.Speed ||
		!watchPartyMembersEqual(oldMembers, st.Members)
	joined := st.Joined
	chID := st.ChannelID
	localRecent := joined && !st.LocalActionAt.IsZero() && now.Sub(st.LocalActionAt) < watchPartyLocalActionGuard
	a.wpMu.Unlock()

	if reconcile && joined && !ignoreLocalPlayback && !localRecent {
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
	if a.localFileProgressPct(fileID) < 100 && !a.isP2POnlyFile(fileID) {
		return
	}
	a.wpMu.Lock()
	player := a.wpPlayer
	a.wpMu.Unlock()

	if player != nil && player.fileID == fileID && !player.isClosed() {
		if player.localActionRecent(watchPartyLocalActionGuard) {
			return
		}
		localPos, paused := player.getState()
		localPlaying := !paused
		stateChanged := snap.Playing != localPlaying
		diff := math.Abs(snap.Position - localPos)
		speedDiff := math.Abs(normalizeWatchPartySpeed(snap.Speed) - normalizeWatchPartySpeed(player.getSpeed()))
		if stateChanged || diff > 0.75 {
			action := "pause"
			if snap.Playing {
				action = "play"
			}
			player.ApplyRemoteCommand(action, snap.Position)
		}
		if speedDiff > 0.01 {
			player.ApplyRemoteSpeed(snap.Speed)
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
		a.drainWatchPartySendQueue()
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
			// Сервер потерял комнату (например, после перезапуска) —
			// сбрасываем локальный Seq, иначе новый снимок с меньшим Seq
			// будет принят за устаревший.
			a.wpMu.Lock()
			if st := a.wpSessions[t.fileID]; st != nil {
				st.Seq = 0
			}
			a.wpMu.Unlock()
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
	speed := 1.0
	if st := a.wpSessions[msg.FileID]; st != nil {
		speed = normalizeWatchPartySpeed(st.Speed)
	}
	if a.wpPlayer != nil && a.wpPlayer.fileID == msg.FileID && !a.wpPlayer.isClosed() {
		p := a.wpPlayer
		a.wpMu.Unlock()
		act := "play"
		if startPaused {
			act = "pause"
		}
		p.ApplyRemoteCommand(act, startPos)
		p.ApplyRemoteSpeed(speed)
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
	var streamRelease func()
	if _, statErr := os.Stat(path); statErr != nil || !a.p2p.IsComplete(msg.FileID) {
		// P2POnly-файл может быть ещё не докачан: открываем потоковый URL,
		// который дожидается нужных чанков. Обычный файл без локальной копии
		// не запускаем, как и раньше.
		if !a.isP2POnlyFile(msg.FileID) {
			return
		}
		streamURL, release, streamErr := a.p2p.OpenStream(msg.FileID, name)
		if streamErr != nil {
			return
		}
		path = streamURL
		streamRelease = release
	}

	a.stopAllVideoPlayers(msg.FileID)
	ctrl, err := StartMPVParty(msg.FileID, path, a.cfg.StreamWindowGeometry, startPaused, startPos, speed, streamRelease,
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
		if streamRelease != nil {
			streamRelease()
		}
		dialog.ShowError(err, a.win)
		return
	}

	a.wpMu.Lock()
	a.wpPlayer = ctrl
	a.wpMu.Unlock()
}

// onLocalMPVAction рассылает другим участникам паузу/пуск/перемотку/скорость,
// сделанные в своём окне mpv. Для действия "speed" параметр pos содержит скорость.
func (a *App) onLocalMPVAction(fileID, action string, pos float64) {
	a.wpMu.Lock()
	st, ok := a.wpSessions[fileID]
	if !ok || st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return
	}
	now := time.Now()
	outPos := pos
	var outSpeed float64
	switch action {
	case "play":
		st.Playing = true
		st.Position = pos
		st.UpdatedAt = now
	case "pause":
		st.Playing = false
		st.Position = pos
		st.UpdatedAt = now
	case "seek":
		st.Position = pos
		st.UpdatedAt = now
	case "speed":
		val := normalizeWatchPartySpeed(pos)
		playerPos := st.Position
		if a.wpPlayer != nil && a.wpPlayer.fileID == fileID {
			p, _ := a.wpPlayer.getState()
			playerPos = p
		} else if st.Playing && !st.UpdatedAt.IsZero() {
			playerPos += time.Since(st.UpdatedAt).Seconds() * normalizeWatchPartySpeed(st.Speed)
		}
		st.Speed = val
		st.Position = playerPos
		st.UpdatedAt = now
		outPos = playerPos
		outSpeed = val
	}
	var localID int64
	if a.p2p != nil {
		st.LocalActionID++
		localID = st.LocalActionID
		st.LocalPending = true
		st.LocalActionAt = now
	}
	chID := st.ChannelID
	nick := st.SelfNick
	if strings.TrimSpace(nick) == "" {
		nick = a.chatSelfNick()
	}
	a.wpMu.Unlock()

	if localID > 0 {
		a.postLocalWatchPartyPlayback(fileID, nick, action, outPos, outSpeed, chID, localID)
	} else {
		a.postWatchPartyAction(fileID, nick, action, 100, outPos, false, chID, "", outSpeed)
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
	stopStream := a.soloStreamStop
	a.soloMPVCmd = nil
	a.soloStreamStop = nil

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
	if stopStream != nil {
		stopStream()
	}
	if oldParty != nil {
		oldParty.Close()
		if oldFileID != "" && oldFileID != keepWatchFileID {
			a.onWatchPartyLeave(ChatMessage{FileID: oldFileID})
		}
	}
}
