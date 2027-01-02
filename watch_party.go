package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/theme"
	"fyne.io/fyne/v2/widget"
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
	Progress int    // 0..100
	Ready    bool   // Progress >= 100
	Source   string // ID общего источника или "local"
	State    string // idle, loading, buffering, ready, playing, error
	Buffer   int    // 0..100
}

func watchPartyMemberReady(progress int, state string) bool {
	if progress >= 100 {
		return true
	}
	switch state {
	case "ready", "playing", "buffering", "local":
		return true
	}
	return false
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

	// Общие источники комнаты (синхронизируются через FileServer).
	Sources     []WatchPartySourceInfo
	FreeControl bool

	// Локальный файл участника: путь хранится только на этом устройстве
	// и никогда не отправляется на сервер.
	LocalPath string
	LocalName string
	LocalSize int64

	// Выбранный источник и текущая воспроизводимая цель.
	SelectedSource     string // ID источника, "local" или пусто
	PlaybackKey        string // ключ уже подготовленного локального/потокового источника
	PlaybackURL        string
	PlaybackName       string
	PlaybackSize       int64
	PlaybackErr        string
	TorrentErr         string
	TorrentPreparedKey string
	TorrentGen         uint64
	TorrentSession     *torrentSession
	TorrentPollAt      time.Time
	SourcePct          int
	SourceBuffer       int
	SourceState        string

	// Троттлинг отправки прогресса/буфера торрент-источника на сервер.
	SourceReportAt      time.Time
	SourceReportedPct   int
	SourceReportedBuf   int
	SourceReportedState string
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
	suppressExit  bool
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
		ctrl.closeInternal(false)
		if ctrl.shouldNotifyExit() && ctrl.OnExit != nil {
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
// Close закрывает окно плеера намеренно: событие OnExit после этого не
// вызывается, чтобы замена/остановка плеера не завершала Watch Party.
func (c *MPVController) Close() {
	c.closeInternal(true)
}

func (c *MPVController) closeInternal(suppressExit bool) {
	c.mu.Lock()
	if suppressExit {
		c.suppressExit = true
	}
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

func (c *MPVController) shouldNotifyExit() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.suppressExit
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
	if len(st.Sources) > 0 {
		cp.Sources = append([]WatchPartySourceInfo(nil), st.Sources...)
	} else {
		cp.Sources = nil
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
		a.wpPlayerKey = ""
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
	st.Sources = nil
	st.FreeControl = false
	st.SelectedSource = ""
	a.watchPartyResetPlaybackLocked(st)
	st.SourceState = "idle"
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    pct >= 100,
	}
	a.wpMu.Unlock()

	a.releaseWatchPartyTorrent(msg.FileID)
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
	if pct < 100 && !a.isP2POnlyFile(msg.FileID) && !a.watchPartyHasLocalOrSource(msg.FileID) {
		dialog.ShowInformation("Совместный просмотр", "Сначала дождитесь загрузки видео до 100% или выберите локальный файл/общий источник.", a.win)
		return
	}
	a.wpMu.Lock()
	existing := a.wpSessions[msg.FileID]
	selfNick := a.chatSelfNick()
	if strings.TrimSpace(selfNick) == "" && existing != nil {
		selfNick = strings.TrimSpace(existing.SelfNick)
	}
	canControl := existing == nil || strings.TrimSpace(existing.Host) == "" ||
		existing.Host == selfNick || existing.FreeControl
	a.wpMu.Unlock()
	if !canControl {
		dialog.ShowInformation("Совместный просмотр", "Управление просмотром сейчас только у ведущего.", a.win)
		return
	}

	a.wpMu.Lock()
	st := a.ensureWatchPartyLocked(msg.FileID, msg.ChannelID)
	selfNick = a.watchPartySelfNickLocked(st)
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
	source := strings.TrimSpace(st.SelectedSource)
	progress := 100
	if source != "" {
		progress = st.SourcePct
		state := "playing"
		if !newPlaying {
			state = "paused"
		}
		if m, ok := st.Members[selfNick]; ok {
			m.State = state
			m.Ready = watchPartyMemberReady(m.Progress, state)
			st.Members[selfNick] = m
		}
		st.SourceState = state
	}
	if a.p2p != nil {
		st.LocalActionID++
		localID = st.LocalActionID
		st.LocalPending = true
		st.LocalActionAt = time.Now()
	}
	a.wpMu.Unlock()

	action := "play"
	state := "playing"
	if !newPlaying {
		action = "pause"
		state = "paused"
	}

	if newPlaying {
		a.ensureWatchPartyMPV(msg, false, pos)
	} else if player != nil && player.fileID == msg.FileID {
		player.ApplyRemoteCommand("pause", pos)
	}

	if localID > 0 {
		a.postLocalWatchPartyPlayback(msg.FileID, selfNick, action, progress, pos, 0, msg.ChannelID, localID, source, state)
	} else {
		a.postWatchPartyAction(msg.FileID, selfNick, action, progress, pos, false, msg.ChannelID, msg.FileName)
	}
	a.wakeWatchPartyPoll()
	a.refreshChatList(false)
}

func detectWatchPartySourceKind(raw string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if strings.HasPrefix(lower, "magnet:?") {
		return "magnet", true
	}
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		noQuery := strings.SplitN(lower, "?", 2)[0]
		if strings.HasSuffix(noQuery, ".torrent") {
			return "torrent", true
		}
		return "direct", true
	}
	return "", false
}

func (a *App) watchPartyChooseLocalFile(msg ChatMessage) {
	if msg.FileID == "" || a.p2p == nil {
		return
	}
	a.showFileOpenDialog(func(rc fyne.URIReadCloser, err error) {
		if err != nil {
			dialog.ShowError(err, a.win)
			return
		}
		if rc == nil {
			return
		}
		localPath := localPathFromURI(rc.URI())
		_ = rc.Close()
		if localPath == "" {
			return
		}
		a.watchPartySetLocalFile(msg, localPath)
	})
}

func (a *App) watchPartyResetPlaybackLocked(st *watchPartyState) {
	if st == nil {
		return
	}
	st.PlaybackKey = ""
	st.PlaybackURL = ""
	st.PlaybackName = ""
	st.PlaybackSize = 0
	st.PlaybackErr = ""
	st.TorrentPreparedKey = ""
	st.TorrentErr = ""
	st.TorrentGen++
	st.TorrentSession = nil
	st.TorrentPollAt = time.Time{}
	st.SourcePct = 0
	st.SourceBuffer = 0
	st.SourceState = "loading"
	st.SourceReportAt = time.Time{}
	st.SourceReportedPct = 0
	st.SourceReportedBuf = 0
	st.SourceReportedState = ""
}

// watchPartySetLocalFile задаёт локальный файл участника. Путь остаётся
// только на этом устройстве и никогда не отправляется на FileServer.
func (a *App) watchPartySetLocalFile(msg ChatMessage, localPath string) {
	localPath = strings.TrimSpace(localPath)
	if msg.FileID == "" || localPath == "" || a.p2p == nil {
		return
	}
	info, err := os.Stat(localPath)
	if err != nil {
		dialog.ShowError(fmt.Errorf("локальный файл недоступен: %w", err), a.win)
		return
	}
	if info.IsDir() {
		dialog.ShowInformation("Совместный просмотр", "Выберите видеофайл, а не папку.", a.win)
		return
	}
	name := filepath.Base(localPath)

	a.wpMu.Lock()
	st := a.wpSessions[msg.FileID]
	if st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		dialog.ShowInformation("Совместный просмотр", "Сначала создайте общий просмотр или присоединитесь к нему.", a.win)
		return
	}
	selfNick := a.watchPartySelfNickLocked(st)
	chID := st.ChannelID
	st.LocalPath = localPath
	st.LocalName = name
	st.LocalSize = info.Size()
	st.SelectedSource = "local"
	a.watchPartyResetPlaybackLocked(st)
	if !isWatchPartyTorrentPath(localPath) {
		st.SourcePct = 100
		st.SourceBuffer = 100
		st.SourceState = "ready"
	}
	pct := st.SourcePct
	buf := st.SourceBuffer
	state := st.SourceState
	st.SourceReportAt = time.Now()
	st.SourceReportedPct = pct
	st.SourceReportedBuf = buf
	st.SourceReportedState = state
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    watchPartyMemberReady(pct, state),
		Source:   "local",
		State:    state,
		Buffer:   buf,
	}
	playing := st.Playing
	pos := st.Position
	if playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds() * normalizeWatchPartySpeed(st.Speed)
	}
	a.wpMu.Unlock()

	a.releaseWatchPartyTorrent(msg.FileID)
	a.postWatchPartySourceState(msg.FileID, selfNick, "local", state, pct, buf, chID)
	a.wakeWatchPartyPoll()
	a.ensureWatchPartyMPV(msg, !playing, pos)
	a.refreshChatList(false)
}

// watchPartySelectSource выбирает локальный файл, общий источник или пустую
// строку (обычная карточка P2P/файла).
func (a *App) watchPartySelectSource(msg ChatMessage, sourceID string) {
	if msg.FileID == "" || a.p2p == nil {
		return
	}
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "local" {
		a.wpMu.Lock()
		st := a.wpSessions[msg.FileID]
		hasLocal := st != nil && strings.TrimSpace(st.LocalPath) != ""
		a.wpMu.Unlock()
		if !hasLocal {
			a.watchPartyChooseLocalFile(msg)
			return
		}
	}
	a.wpMu.Lock()
	st := a.wpSessions[msg.FileID]
	if st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return
	}
	if sourceID != "" && sourceID != "local" {
		if _, ok := findWatchPartySource(st.Sources, sourceID); !ok {
			a.wpMu.Unlock()
			return
		}
	}
	selfNick := a.watchPartySelfNickLocked(st)
	chID := st.ChannelID
	st.SelectedSource = sourceID
	a.watchPartyResetPlaybackLocked(st)
	state := st.SourceState
	pct := st.SourcePct
	buf := st.SourceBuffer
	if sourceID == "local" && !isWatchPartyTorrentPath(st.LocalPath) {
		pct, buf, state = 100, 100, "ready"
		st.SourcePct, st.SourceBuffer, st.SourceState = pct, buf, state
	} else if sourceID == "" {
		state = "idle"
		pct = a.localFileProgressPct(msg.FileID)
		buf = 0
		st.SourceState = state
		st.SourcePct = pct
		st.SourceBuffer = buf
	}
	st.SourceReportAt = time.Now()
	st.SourceReportedPct = pct
	st.SourceReportedBuf = buf
	st.SourceReportedState = state
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    watchPartyMemberReady(pct, state),
		Source:   sourceID,
		State:    state,
		Buffer:   buf,
	}
	playing := st.Playing
	pos := st.Position
	if playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds() * normalizeWatchPartySpeed(st.Speed)
	}
	a.wpMu.Unlock()

	a.releaseWatchPartyTorrent(msg.FileID)
	a.postWatchPartySourceState(msg.FileID, selfNick, sourceID, state, pct, buf, chID)
	a.wakeWatchPartyPoll()
	if sourceID != "" || a.localFileProgressPct(msg.FileID) >= 100 {
		a.ensureWatchPartyMPV(msg, !playing, pos)
	} else {
		a.stopWatchPartyPlayerForFile(msg.FileID)
	}
	a.refreshChatList(false)
}

// watchPartyAddSource добавляет общую ссылку (direct/torrent/magnet) в комнату.
func (a *App) watchPartyAddSource(msg ChatMessage, rawURL string) error {
	rawURL = strings.TrimSpace(rawURL)
	if msg.FileID == "" || a.p2p == nil {
		return fmt.Errorf("нет активного совместного просмотра")
	}
	if rawURL == "" {
		return fmt.Errorf("укажите ссылку или magnet")
	}
	if len(rawURL) > 4096 {
		return fmt.Errorf("слишком длинная ссылка")
	}
	kind, ok := detectWatchPartySourceKind(rawURL)
	if !ok {
		return fmt.Errorf("поддерживаются http(s)-ссылки и magnet-ссылки")
	}
	a.wpMu.Lock()
	st := a.wpSessions[msg.FileID]
	if st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return fmt.Errorf("сначала создайте общий просмотр или присоединитесь")
	}
	nick := a.watchPartySelfNickLocked(st)
	chID := st.ChannelID
	a.wpMu.Unlock()

	src := WatchPartySourceInfo{
		Kind: kind,
		URL:  rawURL,
		Name: watchPartySourceTitle(WatchPartySourceInfo{Kind: kind, URL: rawURL}),
	}
	a.postWatchPartySourceAdd(msg.FileID, nick, chID, src)
	return nil
}

func (a *App) watchPartyRemoveSource(msg ChatMessage, sourceID string) {
	if msg.FileID == "" || a.p2p == nil || strings.TrimSpace(sourceID) == "" {
		return
	}
	a.wpMu.Lock()
	st := a.wpSessions[msg.FileID]
	if st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return
	}
	nick := a.watchPartySelfNickLocked(st)
	chID := st.ChannelID
	selectedRemoved := st.SelectedSource == sourceID
	if selectedRemoved {
		// Сервер пришлёт снимок без источника; локально сразу останавливаем
		// подготовку, чтобы не держать торрент-сессию лишнее время.
		st.SelectedSource = ""
		a.watchPartyResetPlaybackLocked(st)
		st.SourceState = "idle"
		st.LocalPending = false
		st.LocalActionAt = time.Time{}
		st.Members[nick] = WatchPartyMember{Nick: nick, Progress: 0, Ready: false, State: "idle"}
	}
	a.wpMu.Unlock()
	a.postWatchPartySourceRemove(msg.FileID, nick, sourceID, chID)
	if selectedRemoved {
		a.stopWatchPartyPlayerForFile(msg.FileID)
		a.postWatchPartySourceState(msg.FileID, nick, "", "idle", 0, 0, chID)
		a.releaseWatchPartyTorrent(msg.FileID)
	}
	a.refreshChatList(false)
}

func (a *App) watchPartyToggleFreeControl(msg ChatMessage) {
	if msg.FileID == "" || a.p2p == nil {
		return
	}
	a.wpMu.Lock()
	st := a.wpSessions[msg.FileID]
	if st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return
	}
	nick := a.watchPartySelfNickLocked(st)
	chID := st.ChannelID
	free := !st.FreeControl
	a.wpMu.Unlock()
	a.postWatchPartyControl(msg.FileID, nick, chID, free)
}

// reportWatchPartySourcePlayback сообщает серверу состояние выбранного
// источника после открытия окна mpv.
func (a *App) reportWatchPartySourcePlayback(fileID, selected, state string) {
	if selected == "" || fileID == "" {
		return
	}
	a.wpMu.Lock()
	st := a.wpSessions[fileID]
	if st == nil || !st.Joined || st.SelectedSource != selected {
		a.wpMu.Unlock()
		return
	}
	selfNick := a.watchPartySelfNickLocked(st)
	chID := st.ChannelID
	pct := st.SourcePct
	buf := st.SourceBuffer
	isTorrent := selected != "local" || isWatchPartyTorrentPath(st.LocalPath)
	if !isTorrent {
		pct, buf = 100, 100
		st.SourcePct = pct
		st.SourceBuffer = buf
	}
	if selected != "local" {
		if src, ok := findWatchPartySource(st.Sources, selected); ok && src.Kind == "direct" {
			pct, buf = 100, 100
			st.SourcePct = pct
			st.SourceBuffer = buf
		}
	}
	st.SourceState = state
	st.SourceReportAt = time.Now()
	st.SourceReportedPct = pct
	st.SourceReportedBuf = buf
	st.SourceReportedState = state
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    watchPartyMemberReady(pct, state),
		Source:   selected,
		State:    state,
		Buffer:   buf,
	}
	a.wpMu.Unlock()
	a.postWatchPartySourceState(fileID, selfNick, selected, state, pct, buf, chID)
	a.wakeWatchPartyPoll()
}

// pollWatchPartyTorrentStatuses опрашивает активные торрент-сессии и
// отправляет на сервер прогресс/буфер с ограничением частоты.
func (a *App) pollWatchPartyTorrentStatuses() {
	type statusItem struct {
		fileID   string
		selected string
		wantKey  string
		gen      uint64
		sess     *torrentSession
	}
	var items []statusItem
	now := time.Now()
	a.wpMu.Lock()
	for id, st := range a.wpSessions {
		if st == nil || !st.Joined || st.TorrentSession == nil || st.SelectedSource == "" {
			continue
		}
		// Опрос кусков/буфера не чаще двух раз в секунду: этого достаточно
		// для UI и не создаёт лишних аллокаций на больших торрентах.
		if !st.TorrentPollAt.IsZero() && now.Sub(st.TorrentPollAt) < 500*time.Millisecond {
			continue
		}
		st.TorrentPollAt = now
		items = append(items, statusItem{
			fileID:   id,
			selected: st.SelectedSource,
			wantKey:  st.TorrentPreparedKey,
			gen:      st.TorrentGen,
			sess:     st.TorrentSession,
		})
	}
	a.wpMu.Unlock()
	for _, it := range items {
		if err := it.sess.Err(); err != nil {
			a.failWatchPartyTorrent(it.fileID, it.selected, it.wantKey, it.gen, err)
			continue
		}
		pct, buf, state, _, _ := it.sess.Status()
		now := time.Now()
		var send bool
		var postNick, postState string
		var postCh uint32
		var postPct, postBuf int
		a.wpMu.Lock()
		st := a.wpSessions[it.fileID]
		if st == nil || !st.Joined || st.TorrentSession != it.sess || st.SelectedSource != it.selected ||
			st.TorrentPreparedKey != it.wantKey || st.TorrentGen != it.gen {
			a.wpMu.Unlock()
			continue
		}
		effState := state
		if player := a.wpPlayer; player != nil && player.fileID == it.fileID && !player.isClosed() {
			_, paused := player.getState()
			if paused {
				effState = "paused"
			} else {
				effState = "playing"
			}
		} else if st.PlaybackKey != "" && state != "loading" && state != "error" {
			// Поток подготовлен, но окно mpv ещё не открыто — оставляем ready.
			effState = "ready"
		}
		if pct != st.SourcePct || buf != st.SourceBuffer || effState != st.SourceState {
			st.SourcePct = pct
			st.SourceBuffer = buf
			st.SourceState = effState
			selfNick := a.watchPartySelfNickLocked(st)
			st.Members[selfNick] = WatchPartyMember{
				Nick:     selfNick,
				Progress: pct,
				Ready:    watchPartyMemberReady(pct, effState),
				Source:   it.selected,
				State:    effState,
				Buffer:   buf,
			}
		}
		stateChanged := effState != st.SourceReportedState
		if stateChanged || pct != st.SourceReportedPct || buf != st.SourceReportedBuf {
			if stateChanged || now.Sub(st.SourceReportAt) >= 800*time.Millisecond || pct == 100 {
				st.SourceReportAt = now
				st.SourceReportedPct = pct
				st.SourceReportedBuf = buf
				st.SourceReportedState = effState
				send = true
				postNick = a.watchPartySelfNickLocked(st)
				postCh = st.ChannelID
				postState = effState
				postPct = pct
				postBuf = buf
			}
		}
		a.wpMu.Unlock()
		if send {
			a.postWatchPartySourceState(it.fileID, postNick, it.selected, postState, postPct, postBuf, postCh)
		}
	}
}

// reportWatchPartyProgress уведомляет участников об изменении процента загрузки файла.
func (a *App) reportWatchPartyProgress(fileID string, pct int) {
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	a.wpMu.Lock()
	st, ok := a.wpSessions[fileID]
	if !ok || st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return
	}
	selfNick := a.watchPartySelfNickLocked(st)
	if st.SelfNick == "" {
		st.SelfNick = selfNick
	}
	if strings.TrimSpace(st.SelectedSource) != "" {
		// При выбранном локальном/общем источнике прогресс и состояние
		// участника относятся к источнику, а не к загрузке карточки.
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
	fileID      string
	nick        string
	action      string
	progress    int
	position    float64
	speed       float64
	reconcile   bool
	channelID   uint32
	fileName    string
	localID     int64
	source      string
	state       string
	buffer      int
	sourceInfo  *WatchPartySourceInfo
	sourceID    string
	freeControl *bool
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
func (a *App) postLocalWatchPartyPlayback(fileID, nick, action string, progress int, position, speed float64, channelID uint32, localID int64, source, state string) {
	if a.p2p == nil || fileID == "" {
		return
	}
	if strings.TrimSpace(nick) == "" {
		nick = "Вы"
	}
	if progress < 0 {
		progress = 0
	}
	if progress > 100 {
		progress = 100
	}
	a.enqueueWatchPartyAction(wpSendJob{
		fileID:    fileID,
		nick:      nick,
		action:    action,
		progress:  progress,
		position:  position,
		speed:     speed,
		channelID: channelID,
		localID:   localID,
		source:    source,
		state:     state,
	})
}

// postWatchPartySourceState отправляет состояние источника/буфера участника.
func (a *App) postWatchPartySourceState(fileID, nick, source, state string, progress, buffer int, channelID uint32) {
	if a.p2p == nil || fileID == "" {
		return
	}
	if strings.TrimSpace(nick) == "" {
		nick = "Вы"
	}
	a.enqueueWatchPartyAction(wpSendJob{
		fileID:    fileID,
		nick:      nick,
		action:    "state",
		progress:  progress,
		channelID: channelID,
		source:    source,
		state:     state,
		buffer:    buffer,
	})
}

func (a *App) postWatchPartySourceAdd(fileID, nick string, channelID uint32, src WatchPartySourceInfo) {
	if a.p2p == nil || fileID == "" {
		return
	}
	if strings.TrimSpace(nick) == "" {
		nick = "Вы"
	}
	cp := src
	a.enqueueWatchPartyAction(wpSendJob{
		fileID:     fileID,
		nick:       nick,
		action:     "source_add",
		channelID:  channelID,
		sourceInfo: &cp,
	})
}

func (a *App) postWatchPartySourceRemove(fileID, nick, sourceID string, channelID uint32) {
	if a.p2p == nil || fileID == "" {
		return
	}
	if strings.TrimSpace(nick) == "" {
		nick = "Вы"
	}
	a.enqueueWatchPartyAction(wpSendJob{
		fileID:    fileID,
		nick:      nick,
		action:    "source_remove",
		channelID: channelID,
		sourceID:  sourceID,
	})
}

func (a *App) postWatchPartyControl(fileID, nick string, channelID uint32, free bool) {
	if a.p2p == nil || fileID == "" {
		return
	}
	if strings.TrimSpace(nick) == "" {
		nick = "Вы"
	}
	v := free
	a.enqueueWatchPartyAction(wpSendJob{
		fileID:      fileID,
		nick:        nick,
		action:      "control",
		channelID:   channelID,
		freeControl: &v,
	})
}

func (a *App) enqueueWatchPartyAction(job wpSendJob) {
	if a == nil || job.fileID == "" {
		return
	}
	a.wpSendMu.Lock()
	if job.action == "state" && job.fileID != "" {
		// Периодические отчёты о состоянии/буфере заменяем последним, чтобы
		// медленная сеть не копила десятки устаревших state-запросов.
		for i := len(a.wpSendQueue) - 1; i >= 0; i-- {
			if a.wpSendQueue[i].action == "state" && a.wpSendQueue[i].fileID == job.fileID {
				a.wpSendQueue[i] = job
				a.wpSendMu.Unlock()
				a.wakeWatchPartyPoll()
				return
			}
		}
	}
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
		Nick:        job.nick,
		Action:      job.action,
		Progress:    job.progress,
		Position:    job.position,
		Speed:       job.speed,
		Source:      job.source,
		State:       job.state,
		Buffer:      job.buffer,
		SourceInfo:  job.sourceInfo,
		SourceID:    job.sourceID,
		FreeControl: job.freeControl,
	})
	if err != nil {
		var httpErr *WatchPartyHTTPError
		if errors.As(err, &httpErr) && httpErr.StatusCode >= 400 && httpErr.StatusCode < 500 && httpErr.StatusCode != http.StatusUnauthorized {
			// Отказ по правам/лимитам комнаты — не сетевая авария: просто
			// снимаем локальный optimistic-pending и дожидаемся снимка.
			if job.localID > 0 {
				a.clearWatchPartyLocalPendingOnFail(job.fileID, job.localID)
			}
			a.wakeWatchPartyPoll()
			return
		}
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
		if !ok || ma.Nick != mb.Nick || ma.Progress != mb.Progress || ma.Ready != mb.Ready ||
			ma.Source != mb.Source || ma.State != mb.State || ma.Buffer != mb.Buffer {
			return false
		}
	}
	return true
}

func watchPartySourcesEqual(a, b []WatchPartySourceInfo) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func findWatchPartySource(sources []WatchPartySourceInfo, id string) (WatchPartySourceInfo, bool) {
	for _, s := range sources {
		if s.ID == id {
			return s, true
		}
	}
	return WatchPartySourceInfo{}, false
}

// watchPartyHasLocalOrSource сообщает, что у сеанса выбран доступный
// локальный файл или общий источник, поэтому воспроизведение не обязано ждать
// 100% загрузки карточки.
func (a *App) watchPartyHasLocalOrSource(fileID string) bool {
	a.wpMu.Lock()
	defer a.wpMu.Unlock()
	st := a.wpSessions[fileID]
	if st == nil {
		return false
	}
	sel := strings.TrimSpace(st.SelectedSource)
	if sel == "local" {
		return strings.TrimSpace(st.LocalPath) != ""
	}
	if sel != "" {
		_, ok := findWatchPartySource(st.Sources, sel)
		return ok
	}
	return false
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
				len(st.Members) > 0 || st.Seq != snap.Seq ||
				len(st.Sources) > 0 || st.FreeControl
			st.NetErr = false
			st.Active = false
			st.Host = ""
			st.Playing = false
			st.Position = 0
			st.Speed = 1
			st.Seq = snap.Seq
			st.Sources = nil
			st.FreeControl = false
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
	oldSources := append([]WatchPartySourceInfo(nil), st.Sources...)
	oldFreeControl := st.FreeControl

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
	st.FreeControl = snap.FreeControl
	if len(snap.Sources) > 0 {
		st.Sources = append([]WatchPartySourceInfo(nil), snap.Sources...)
	} else {
		st.Sources = nil
	}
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
		ready := m.Ready || m.Progress >= 100 || m.State == "ready" || m.State == "playing" || m.State == "buffering" || m.State == "local"
		st.Members[nick] = WatchPartyMember{
			Nick:     nick,
			Progress: m.Progress,
			Ready:    ready,
			Source:   m.Source,
			State:    m.State,
			Buffer:   m.Buffer,
		}
	}
	selectionCleared := false
	var clearedNick string
	var clearedCh uint32
	var clearedPlayer *mpvPartyPlayer
	if st.SelectedSource != "" && st.SelectedSource != "local" {
		if _, ok := findWatchPartySource(st.Sources, st.SelectedSource); !ok {
			// Выбранный источник удалён из комнаты — сбрасываем локальную
			// подготовку и освобождаем торрент-сессию.
			st.SelectedSource = ""
			a.watchPartyResetPlaybackLocked(st)
			st.SourceState = "idle"
			st.LocalPending = false
			st.LocalActionAt = time.Time{}
			selfNick := a.watchPartySelfNickLocked(st)
			st.Members[selfNick] = WatchPartyMember{
				Nick:     selfNick,
				Progress: 0,
				Ready:    false,
				State:    "idle",
			}
			clearedNick = selfNick
			clearedCh = st.ChannelID
			if a.wpPlayer != nil && a.wpPlayer.fileID == fileID {
				clearedPlayer = a.wpPlayer
				a.wpPlayer = nil
				a.wpPlayerKey = ""
			}
			selectionCleared = true
		}
	}
	changed := !oldActive || oldHost != st.Host || oldPlaying != st.Playing ||
		oldSeq != st.Seq || oldPosition != st.Position || oldSpeed != st.Speed ||
		oldFreeControl != st.FreeControl || selectionCleared ||
		!watchPartySourcesEqual(oldSources, st.Sources) ||
		!watchPartyMembersEqual(oldMembers, st.Members)
	joined := st.Joined
	chID := st.ChannelID
	localRecent := joined && !st.LocalActionAt.IsZero() && now.Sub(st.LocalActionAt) < watchPartyLocalActionGuard
	a.wpMu.Unlock()

	if selectionCleared {
		if clearedPlayer != nil {
			clearedPlayer.Close()
		}
		a.releaseWatchPartyTorrent(fileID)
		if clearedNick != "" {
			a.postWatchPartySourceState(fileID, clearedNick, "", "idle", 0, 0, clearedCh)
		}
	}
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
	if a.localFileProgressPct(fileID) < 100 && !a.isP2POnlyFile(fileID) && !a.watchPartyHasLocalOrSource(fileID) {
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
		if a.watchPartyPlaybackFailed(fileID) {
			return
		}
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
	// Сначала обновляем локальные торрент-сессии; сетевые запросы идут ниже
	// в том же цикле, без создания отдельных горутин.
	a.pollWatchPartyTorrentStatuses()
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

func isWatchPartyTorrentPath(p string) bool {
	return strings.EqualFold(filepath.Ext(strings.TrimSpace(p)), ".torrent")
}

func watchPartySourceTitle(src WatchPartySourceInfo) string {
	if name := strings.TrimSpace(src.Name); name != "" {
		return name
	}
	if src.Kind == "magnet" {
		if u, err := url.Parse(strings.TrimSpace(src.URL)); err == nil {
			if dn := strings.TrimSpace(u.Query().Get("dn")); dn != "" {
				return dn
			}
		}
		return "magnet"
	}
	if u, err := url.Parse(strings.TrimSpace(src.URL)); err == nil {
		if base := path.Base(strings.TrimSuffix(u.Path, "/")); base != "" && base != "." && base != "/" {
			return base
		}
	}
	return src.Kind
}

func (a *App) watchPartySelfNickLocked(st *watchPartyState) string {
	nick := ""
	if st != nil {
		nick = strings.TrimSpace(st.SelfNick)
	}
	if nick == "" {
		nick = a.chatSelfNick()
	}
	if nick == "" {
		nick = "Вы"
	}
	return nick
}

// watchPartyDesiredPlayback возвращает актуальное серверное состояние
// воспроизведения с учётом прошедшего времени.
func (a *App) watchPartyDesiredPlayback(fileID string) (playing bool, paused bool, pos float64) {
	a.wpMu.Lock()
	defer a.wpMu.Unlock()
	st := a.wpSessions[fileID]
	if st == nil {
		return false, true, 0
	}
	playing = st.Playing
	pos = st.Position
	if playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds() * normalizeWatchPartySpeed(st.Speed)
	}
	if pos < 0 {
		pos = 0
	}
	return playing, !playing, pos
}

// ensureWatchPartyMPV открывает или синхронизирует локальный mpv.exe для активного просмотра.
// Источник выбирается локально: файл участника, общий direct/torrent/magnet или
// поток карточки P2P.
func (a *App) ensureWatchPartyMPV(msg ChatMessage, startPaused bool, startPos float64) {
	if a.p2p == nil || msg.FileID == "" {
		return
	}
	fileID := msg.FileID
	a.wpMu.Lock()
	st := a.wpSessions[fileID]
	speed := 1.0
	selected := ""
	localPath := ""
	localName := ""
	localSize := int64(0)
	playbackKey := ""
	playbackURL := ""
	playbackName := ""
	playbackSize := int64(0)
	torrentPreparedKey := ""
	torrentErr := ""
	var src WatchPartySourceInfo
	hasSrc := false
	if st != nil {
		speed = normalizeWatchPartySpeed(st.Speed)
		selected = strings.TrimSpace(st.SelectedSource)
		localPath = strings.TrimSpace(st.LocalPath)
		localName = st.LocalName
		localSize = st.LocalSize
		playbackKey = st.PlaybackKey
		playbackURL = st.PlaybackURL
		playbackName = st.PlaybackName
		playbackSize = st.PlaybackSize
		torrentPreparedKey = st.TorrentPreparedKey
		torrentErr = st.TorrentErr
		if selected != "" && selected != "local" {
			src, hasSrc = findWatchPartySource(st.Sources, selected)
		}
	}

	wantKey := ""
	target := ""
	name := ""
	size := int64(0)
	useTorrent := false

	switch {
	case selected == "local":
		if localPath == "" {
			a.wpMu.Unlock()
			return
		}
		if isWatchPartyTorrentPath(localPath) {
			wantKey = "localtorrent:" + localPath
			if playbackKey == wantKey && playbackURL != "" {
				target = playbackURL
				name = playbackName
				size = playbackSize
				useTorrent = true
			} else {
				if torrentPreparedKey == wantKey {
					// Сессия уже готовится к запуску.
					a.wpMu.Unlock()
					return
				}
				st.TorrentPreparedKey = wantKey
				st.TorrentGen++
				gen := st.TorrentGen
				st.TorrentErr = ""
				st.PlaybackErr = ""
				st.PlaybackKey = ""
				st.PlaybackURL = ""
				st.PlaybackName = ""
				st.PlaybackSize = 0
				st.SourceState = "loading"
				st.SourcePct = 0
				st.SourceBuffer = 0
				st.TorrentPollAt = time.Time{}
				var stale *mpvPartyPlayer
				if a.wpPlayer != nil {
					stale = a.wpPlayer
					a.wpPlayer = nil
					a.wpPlayerKey = ""
				}
				a.wpMu.Unlock()
				if stale != nil {
					stale.Close()
				}
				go a.prepareWatchPartyTorrent(fileID, msg, "local", wantKey, gen, WatchPartySourceInfo{
					ID: "local", Kind: "torrent", Name: localName,
				}, localPath, nil)
				return
			}
		} else {
			wantKey = "local:" + localPath
			target = localPath
			name = localName
			if name == "" {
				name = filepath.Base(localPath)
			}
			size = localSize
		}
	case selected != "":
		if !hasSrc {
			a.wpMu.Unlock()
			return
		}
		switch src.Kind {
		case "direct":
			wantKey = "direct:" + src.ID
			target = src.URL
			name = watchPartySourceTitle(src)
			size = src.Size
		case "torrent", "magnet":
			wantKey = "torrent:" + src.ID
			if playbackKey == wantKey && playbackURL != "" {
				target = playbackURL
				name = playbackName
				size = playbackSize
				useTorrent = true
			} else {
				if torrentPreparedKey == wantKey {
					a.wpMu.Unlock()
					return
				}
				st.TorrentPreparedKey = wantKey
				st.TorrentGen++
				gen := st.TorrentGen
				st.TorrentErr = ""
				st.PlaybackErr = ""
				st.PlaybackKey = ""
				st.PlaybackURL = ""
				st.PlaybackName = ""
				st.PlaybackSize = 0
				st.SourceState = "loading"
				st.SourcePct = 0
				st.SourceBuffer = 0
				st.TorrentPollAt = time.Time{}
				var stale *mpvPartyPlayer
				if a.wpPlayer != nil {
					stale = a.wpPlayer
					a.wpPlayer = nil
					a.wpPlayerKey = ""
				}
				a.wpMu.Unlock()
				if stale != nil {
					stale.Close()
				}
				go a.prepareWatchPartyTorrent(fileID, msg, src.ID, wantKey, gen, src, "", nil)
				return
			}
		default:
			a.wpMu.Unlock()
			return
		}
	default:
		wantKey = "card:" + fileID
	}
	_ = torrentErr

	// Уже открытый плеер для этого же источника просто синхронизируем.
	if a.wpPlayer != nil && a.wpPlayer.fileID == fileID && !a.wpPlayer.isClosed() && a.wpPlayerKey == wantKey {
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
	var old *mpvPartyPlayer
	if a.wpPlayer != nil {
		old = a.wpPlayer
		a.wpPlayer = nil
		a.wpPlayerKey = ""
	}
	a.wpMu.Unlock()
	if old != nil {
		old.Close()
	}

	var streamRelease func()
	if selected == "" {
		stCard := a.getFileCard(fileID)
		name = msg.FileName
		if name == "" && stCard.Meta != nil {
			name = stCard.Meta.Name
		}
		target = a.p2p.LocalPathByIDName(fileID, name)
		if _, err := os.Stat(target); err != nil && stCard.Meta != nil {
			target = a.p2p.LocalPath(*stCard.Meta)
		}
		if _, statErr := os.Stat(target); statErr != nil || !a.p2p.IsComplete(fileID) {
			// P2POnly-файл может быть ещё не докачан: открываем потоковый URL,
			// который дожидается нужных чанков. Обычный файл без локальной копии
			// не запускаем, как и раньше.
			if !a.isP2POnlyFile(fileID) {
				return
			}
			streamURL, release, streamErr := a.p2p.OpenStream(fileID, name)
			if streamErr != nil {
				return
			}
			target = streamURL
			streamRelease = release
		}
	} else if selected == "local" && !useTorrent {
		if _, err := os.Stat(target); err != nil {
			a.markWatchPartyPlaybackError(fileID, selected, fmt.Errorf("локальный файл недоступен: %w", err))
			return
		}
	} else if selected != "" && selected != "local" && target == "" {
		return
	}

	a.stopAllVideoPlayers(fileID)
	ctrl, err := StartMPVParty(fileID, target, a.cfg.StreamWindowGeometry, startPaused, startPos, speed, streamRelease,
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
				a.wpPlayerKey = ""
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
		a.markWatchPartyPlaybackError(fileID, selected, err)
		dialog.ShowError(err, a.win)
		return
	}

	a.wpMu.Lock()
	a.wpPlayer = ctrl
	a.wpPlayerKey = wantKey
	if cur := a.wpSessions[fileID]; cur != nil {
		cur.PlaybackKey = wantKey
		cur.PlaybackErr = ""
		if selected != "" {
			cur.PlaybackName = name
			cur.PlaybackSize = size
			if selected != "local" && !useTorrent {
				cur.PlaybackURL = target
			}
		}
	}
	a.wpMu.Unlock()
	if selected != "" {
		state := "playing"
		if startPaused {
			state = "paused"
		}
		a.reportWatchPartySourcePlayback(fileID, selected, state)
	}
}

// prepareWatchPartyTorrent лениво открывает торрент-сессию и после получения
// метаданных запускает локальный HTTP-поток для mpv.
func (a *App) prepareWatchPartyTorrent(fileID string, msg ChatMessage, selected, wantKey string, gen uint64, src WatchPartySourceInfo, localTorrentPath string, metainfoBytes []byte) {
	tm := a.torrentManager()
	if tm == nil {
		a.failWatchPartyTorrent(fileID, selected, wantKey, gen, fmt.Errorf("торрент-движок недоступен"))
		return
	}
	if localTorrentPath != "" && len(metainfoBytes) == 0 {
		info, err := os.Stat(localTorrentPath)
		if err != nil {
			a.failWatchPartyTorrent(fileID, selected, wantKey, gen, err)
			return
		}
		if info.Size() <= 0 || info.Size() > 16<<20 {
			a.failWatchPartyTorrent(fileID, selected, wantKey, gen, fmt.Errorf("некорректный размер .torrent-файла"))
			return
		}
		data, err := os.ReadFile(localTorrentPath)
		if err != nil {
			a.failWatchPartyTorrent(fileID, selected, wantKey, gen, err)
			return
		}
		metainfoBytes = data
	}
	streamKey := watchPartyTorrentKey(fileID, wantKey, gen)
	sess, err := tm.Open(context.Background(), streamKey, src, metainfoBytes)
	if err != nil {
		a.failWatchPartyTorrent(fileID, selected, wantKey, gen, err)
		return
	}
	matches := func(st *watchPartyState) bool {
		return st != nil && st.SelectedSource == selected &&
			st.TorrentPreparedKey == wantKey && st.TorrentGen == gen
	}
	a.wpMu.Lock()
	st := a.wpSessions[fileID]
	if a.closing.Load() || !matches(st) {
		a.wpMu.Unlock()
		tm.ReleaseSession(sess)
		return
	}
	st.TorrentSession = sess
	st.TorrentPollAt = time.Time{}
	a.wpMu.Unlock()

	if err := sess.WaitReady(context.Background()); err != nil {
		a.failWatchPartyTorrent(fileID, selected, wantKey, gen, err)
		return
	}
	streamURL, err := sess.StreamURL()
	if err != nil {
		a.failWatchPartyTorrent(fileID, selected, wantKey, gen, err)
		return
	}
	pct, buf, _, name, size := sess.Status()
	title := name
	if strings.TrimSpace(title) == "" {
		title = watchPartySourceTitle(src)
	}

	a.wpMu.Lock()
	st = a.wpSessions[fileID]
	if a.closing.Load() || st == nil || st.SelectedSource != selected || st.TorrentPreparedKey != wantKey || st.TorrentGen != gen || st.TorrentSession != sess {
		a.wpMu.Unlock()
		tm.ReleaseSession(sess)
		return
	}
	st.PlaybackKey = wantKey
	st.PlaybackURL = streamURL
	st.PlaybackName = title
	st.PlaybackSize = size
	st.PlaybackErr = ""
	st.TorrentErr = ""
	st.TorrentPollAt = time.Time{}
	if pct < 0 {
		pct = 0
	}
	if buf < 0 {
		buf = 0
	}
	st.SourcePct = pct
	st.SourceBuffer = buf
	st.SourceState = "ready"
	st.SourceReportAt = time.Now()
	st.SourceReportedPct = pct
	st.SourceReportedBuf = buf
	st.SourceReportedState = "ready"
	selfNick := a.watchPartySelfNickLocked(st)
	st.Members[selfNick] = WatchPartyMember{
		Nick:     selfNick,
		Progress: pct,
		Ready:    watchPartyMemberReady(pct, "ready"),
		Source:   selected,
		State:    "ready",
		Buffer:   buf,
	}
	chID := st.ChannelID
	nick := selfNick
	playing := st.Playing
	pos := st.Position
	if playing && !st.UpdatedAt.IsZero() {
		pos += time.Since(st.UpdatedAt).Seconds() * normalizeWatchPartySpeed(st.Speed)
	}
	a.wpMu.Unlock()

	a.postWatchPartySourceState(fileID, nick, selected, "ready", pct, buf, chID)
	a.wakeWatchPartyPoll()
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		a.refreshChatList(false)
		if a.wpSessions[fileID] != nil {
			a.ensureWatchPartyMPV(msg, !playing, pos)
		}
	})
}

func (a *App) failWatchPartyTorrent(fileID, selected, wantKey string, gen uint64, err error) {
	if a == nil || a.closing.Load() {
		return
	}
	if err == nil {
		err = fmt.Errorf("не удалось открыть торрент-источник")
	}
	active := false
	var chID uint32
	var pct, buf int
	nick := a.chatSelfNick()
	if nick == "" {
		nick = "Вы"
	}
	a.wpMu.Lock()
	if st := a.wpSessions[fileID]; st != nil && st.SelectedSource == selected &&
		st.TorrentPreparedKey == wantKey && st.TorrentGen == gen {
		active = true
		st.TorrentSession = nil
		st.TorrentPreparedKey = ""
		st.TorrentGen++
		st.TorrentErr = err.Error()
		st.PlaybackErr = err.Error()
		st.SourceState = "error"
		st.PlaybackKey = ""
		st.PlaybackURL = ""
		st.PlaybackName = ""
		st.PlaybackSize = 0
		st.TorrentPollAt = time.Time{}
		chID = st.ChannelID
		selfNick := a.watchPartySelfNickLocked(st)
		nick = selfNick
		pct = st.SourcePct
		buf = st.SourceBuffer
		st.Members[selfNick] = WatchPartyMember{
			Nick:     selfNick,
			Progress: pct,
			Ready:    false,
			Source:   selected,
			State:    "error",
			Buffer:   buf,
		}
	}
	a.wpMu.Unlock()
	if !active {
		return
	}
	a.releaseWatchPartyTorrent(fileID)
	a.postWatchPartySourceState(fileID, nick, selected, "error", pct, buf, chID)
	fyne.Do(func() {
		if a.closing.Load() {
			return
		}
		a.refreshChatList(false)
	})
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
	if action == "play" || action == "pause" || action == "speed" {
		self := a.watchPartySelfNickLocked(st)
		canControl := strings.TrimSpace(st.Host) == "" || st.Host == self || st.FreeControl
		if !canControl {
			// Локальное управление запрещено настройками комнаты — не меняем
			// серверное состояние; следующий снимок вернёт плеер к общему.
			a.wpMu.Unlock()
			return
		}
	}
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
	source := strings.TrimSpace(st.SelectedSource)
	state := ""
	if action == "play" {
		state = "playing"
	} else if action == "pause" {
		state = "paused"
	}
	progress := 100
	if source != "" {
		progress = st.SourcePct
		if state != "" {
			selfNick := a.watchPartySelfNickLocked(st)
			if m, ok := st.Members[selfNick]; ok {
				m.State = state
				m.Ready = watchPartyMemberReady(m.Progress, state)
				st.Members[selfNick] = m
			}
			st.SourceState = state
		}
	}
	if a.p2p != nil {
		st.LocalActionID++
		localID = st.LocalActionID
		st.LocalPending = true
		st.LocalActionAt = now
	}
	chID := st.ChannelID
	nick := a.watchPartySelfNickLocked(st)
	a.wpMu.Unlock()

	if localID > 0 {
		a.postLocalWatchPartyPlayback(fileID, nick, action, progress, outPos, outSpeed, chID, localID, source, state)
	} else {
		a.postWatchPartyAction(fileID, nick, action, progress, outPos, false, chID, "", outSpeed)
	}
	a.refreshChatList(false)
}

// stopWatchPartyPlayer закрывает окно mpv при завершении программы.
func (a *App) stopWatchPartyPlayer() {
	a.wpMu.Lock()
	p := a.wpPlayer
	a.wpPlayer = nil
	a.wpPlayerKey = ""
	a.wpMu.Unlock()
	if p != nil {
		p.Close()
	}
}

func watchPartyTorrentKey(fileID, wantKey string, gen uint64) string {
	return fmt.Sprintf("wp:%s:%s:%d", fileID, wantKey, gen)
}

func watchPartyTorrentKeyPrefix(fileID string) string {
	return "wp:" + fileID + ":"
}

func (a *App) torrentManagerIfStarted() *TorrentManager {
	if a == nil {
		return nil
	}
	a.torrentMu.Lock()
	m := a.torrents
	a.torrentMu.Unlock()
	return m
}

func (a *App) releaseWatchPartyTorrent(fileID string) {
	if a == nil || fileID == "" {
		return
	}
	if m := a.torrentManagerIfStarted(); m != nil {
		m.ReleasePrefix(watchPartyTorrentKeyPrefix(fileID))
	}
}

// stopWatchPartyPlayerForFile останавливает mpv только если он относится к
// указанной карточке (не затрагивая плеер другого файла).
func (a *App) stopWatchPartyPlayerForFile(fileID string) {
	if a == nil || fileID == "" {
		return
	}
	a.wpMu.Lock()
	var p *mpvPartyPlayer
	if a.wpPlayer != nil && a.wpPlayer.fileID == fileID {
		p = a.wpPlayer
		a.wpPlayer = nil
		a.wpPlayerKey = ""
	}
	a.wpMu.Unlock()
	if p != nil {
		p.Close()
	}
}

// markWatchPartyPlaybackError фиксирует ошибку запуска/подготовки выбранного
// источника и сообщает её комнате, не закрывая саму комнату.
func (a *App) markWatchPartyPlaybackError(fileID, selected string, err error) {
	if a == nil || fileID == "" {
		return
	}
	msg := "не удалось запустить воспроизведение"
	if err != nil {
		msg = err.Error()
	}
	var notify bool
	var chID uint32
	var nick, state string
	var pct, buf int
	a.wpMu.Lock()
	if st := a.wpSessions[fileID]; st != nil {
		if selected != "" && st.SelectedSource != selected {
			a.wpMu.Unlock()
			return
		}
		st.PlaybackErr = msg
		st.PlaybackKey = ""
		st.PlaybackURL = ""
		st.PlaybackName = ""
		st.PlaybackSize = 0
		st.TorrentPreparedKey = ""
		st.TorrentGen++
		st.TorrentSession = nil
		st.TorrentPollAt = time.Time{}
		if selected != "" {
			st.SourceState = "error"
			selfNick := a.watchPartySelfNickLocked(st)
			pct = st.SourcePct
			buf = st.SourceBuffer
			st.Members[selfNick] = WatchPartyMember{
				Nick:     selfNick,
				Progress: pct,
				Ready:    false,
				Source:   selected,
				State:    "error",
				Buffer:   buf,
			}
			chID = st.ChannelID
			nick = selfNick
			state = "error"
			notify = true
		}
	}
	a.wpMu.Unlock()
	if selected != "" {
		a.releaseWatchPartyTorrent(fileID)
	}
	if notify {
		a.postWatchPartySourceState(fileID, nick, selected, state, pct, buf, chID)
	}
	a.refreshChatList(false)
}

func (a *App) watchPartyPlaybackFailed(fileID string) bool {
	if a == nil || fileID == "" {
		return false
	}
	a.wpMu.Lock()
	defer a.wpMu.Unlock()
	st := a.wpSessions[fileID]
	if st == nil {
		return false
	}
	return st.PlaybackErr != "" || st.SourceState == "error" || st.TorrentErr != ""
}

func watchPartyStateLabel(state string) string {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "idle":
		return "ожидание"
	case "loading":
		return "загрузка"
	case "buffering":
		return "буферизация"
	case "ready":
		return "готов"
	case "playing":
		return "смотрит"
	case "paused":
		return "пауза"
	case "error":
		return "ошибка"
	case "":
		return ""
	default:
		return state
	}
}

func watchPartyMemberSourceLabel(source string, sources []WatchPartySourceInfo) string {
	if source == "local" {
		return "локальный"
	}
	if src, ok := findWatchPartySource(sources, source); ok {
		return truncateRunes(watchPartySourceTitle(src), 24)
	}
	return source
}

func formatWatchPartyMembersWithSources(members map[string]WatchPartyMember, sources []WatchPartySourceInfo) string {
	if len(members) == 0 {
		return "участников пока нет"
	}
	keys := make([]string, 0, len(members))
	for k := range members {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	extra := 0
	if len(keys) > 6 {
		extra = len(keys) - 6
		keys = keys[:6]
	}

	lines := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		m := members[k]
		nick := strings.TrimSpace(m.Nick)
		if nick == "" {
			nick = k
		}
		details := make([]string, 0, 4)
		if strings.TrimSpace(m.Source) != "" {
			details = append(details, watchPartyMemberSourceLabel(m.Source, sources))
		}
		if label := watchPartyStateLabel(m.State); label != "" {
			details = append(details, label)
		}
		if m.Progress >= 100 {
			details = append(details, "100%")
		} else if m.Progress > 0 {
			details = append(details, fmt.Sprintf("%d%%", m.Progress))
		} else if m.Ready && strings.TrimSpace(m.State) == "" {
			details = append(details, "готов")
		}
		if m.Buffer > 0 && m.Buffer < 100 {
			details = append(details, fmt.Sprintf("буфер %d%%", m.Buffer))
		}
		line := nick
		if len(details) > 0 {
			line += " — " + strings.Join(details, ", ")
		}
		lines = append(lines, line)
	}
	if extra > 0 {
		lines = append(lines, fmt.Sprintf("… ещё %d", extra))
	}
	return strings.Join(lines, "\n")
}

// formatWatchPartyMembers форматирует строку готовности участников для карточки видео.
func formatWatchPartyMembers(members map[string]WatchPartyMember) string {
	return formatWatchPartyMembersWithSources(members, nil)
}

// formatWatchPartyCardInfo формирует компактную сводку комнаты для карточки:
// ведущий/права, локальный файл, общие источники, выбранный источник и зрители.
func formatWatchPartyCardInfo(wp watchPartyState) string {
	lines := make([]string, 0, 8)
	host := strings.TrimSpace(wp.Host)
	if host == "" {
		host = "—"
	}
	control := "только ведущий"
	if wp.FreeControl {
		control = "свободное"
	}
	lines = append(lines, fmt.Sprintf("Ведущий: %s · управление: %s", truncateRunes(host, 24), control))

	if wp.Joined && strings.TrimSpace(wp.LocalName) != "" {
		mark := ""
		if wp.SelectedSource == "local" {
			mark = " ✓"
		}
		lines = append(lines, "Локальный файл: "+truncateRunes(wp.LocalName, 40)+mark)
	}
	if len(wp.Sources) > 0 {
		parts := make([]string, 0, 5)
		for i, src := range wp.Sources {
			if i >= 4 {
				parts = append(parts, fmt.Sprintf("… ещё %d", len(wp.Sources)-4))
				break
			}
			title := truncateRunes(watchPartySourceTitle(src), 32)
			if wp.SelectedSource == src.ID {
				title = "✓ " + title
			}
			parts = append(parts, title+" ["+src.Kind+"]")
		}
		lines = append(lines, "Источники: "+strings.Join(parts, ", "))
	}
	if wp.Joined && strings.TrimSpace(wp.SelectedSource) != "" && strings.TrimSpace(wp.SourceState) != "" {
		name := watchPartyMemberSourceLabel(wp.SelectedSource, wp.Sources)
		status := fmt.Sprintf("Вы: %s — %s", name, watchPartyStateLabel(wp.SourceState))
		if wp.SourcePct > 0 || wp.SourceBuffer > 0 {
			status += fmt.Sprintf(" (%d%%", wp.SourcePct)
			if wp.SourceBuffer > 0 {
				status += fmt.Sprintf(", буфер %d%%", wp.SourceBuffer)
			}
			status += ")"
		}
		if strings.TrimSpace(wp.PlaybackErr) != "" {
			status += " · ошибка: " + truncateRunes(wp.PlaybackErr, 48)
		}
		lines = append(lines, status)
	}
	lines = append(lines, "Зрители:")
	lines = append(lines, formatWatchPartyMembersWithSources(wp.Members, wp.Sources))
	return strings.Join(lines, "\n")
}

func watchPartyCardLineCount(st *watchPartyState) int {
	if st == nil || (!st.Active && !st.Joined) {
		return 0
	}
	lines := 1 // ведущий/управление
	if st.Joined && strings.TrimSpace(st.LocalName) != "" {
		lines++
	}
	if len(st.Sources) > 0 {
		lines++
	}
	if st.Joined && strings.TrimSpace(st.SelectedSource) != "" && strings.TrimSpace(st.SourceState) != "" {
		lines++
	}
	lines++ // "Зрители:"
	n := len(st.Members)
	if n == 0 {
		lines++
	} else if n > 6 {
		lines += 7
	} else {
		lines += n
	}
	return lines
}

// watchPartyCardExtraHeight добавляет высоту карточке видео, чтобы сводка
// комнаты с источниками и участниками не обрезалась.
func (a *App) watchPartyCardExtraHeight(fileID string) float32 {
	if a == nil || fileID == "" {
		return 0
	}
	a.wpMu.Lock()
	lines := watchPartyCardLineCount(a.wpSessions[fileID])
	a.wpMu.Unlock()
	if lines <= 3 {
		return 0
	}
	extra := float32(lines-3) * 17
	if extra > 220 {
		extra = 220
	}
	return extra
}

// showWatchPartySourcesDialog открывает панель управления источниками:
// локальный файл, общие ссылки/magnet/.torrent и права управления комнатой.
func (a *App) showWatchPartySourcesDialog(msg ChatMessage) {
	if msg.FileID == "" || a.win == nil {
		return
	}
	a.wpMu.Lock()
	st := a.wpSessions[msg.FileID]
	if st == nil || !st.Active || !st.Joined {
		a.wpMu.Unlock()
		return
	}
	selfNick := a.watchPartySelfNickLocked(st)
	host := st.Host
	free := st.FreeControl
	localPath := strings.TrimSpace(st.LocalPath)
	localName := st.LocalName
	selected := strings.TrimSpace(st.SelectedSource)
	sources := append([]WatchPartySourceInfo(nil), st.Sources...)
	playbackErr := st.PlaybackErr
	sourceState := st.SourceState
	sourcePct := st.SourcePct
	sourceBuf := st.SourceBuffer
	a.wpMu.Unlock()

	isHost := strings.TrimSpace(host) == "" || host == selfNick
	var d *dialog.CustomDialog
	closeAndRun := func(fn func()) {
		if d != nil {
			d.Hide()
		}
		if fn != nil {
			fn()
		}
	}

	infoLines := make([]string, 0, 5)
	if isHost {
		infoLines = append(infoLines, "Вы ведущий комнаты.")
	} else {
		infoLines = append(infoLines, "Ведущий: "+host)
	}
	if free {
		infoLines = append(infoLines, "Управление: свободное — play/pause и источники доступны всем.")
	} else {
		infoLines = append(infoLines, "Управление: только у ведущего (перемотка доступна всем).")
	}
	switch {
	case selected == "":
		infoLines = append(infoLines, "Выбран источник: файл карточки.")
	case selected == "local":
		infoLines = append(infoLines, "Выбран источник: локальный файл.")
	default:
		if src, ok := findWatchPartySource(sources, selected); ok {
			infoLines = append(infoLines, "Выбран источник: "+watchPartySourceTitle(src))
		}
	}
	if selected != "" && sourceState != "" {
		stateLine := fmt.Sprintf("Состояние: %s (%d%%", watchPartyStateLabel(sourceState), sourcePct)
		if sourceBuf > 0 {
			stateLine += fmt.Sprintf(", буфер %d%%", sourceBuf)
		}
		stateLine += ")"
		infoLines = append(infoLines, stateLine)
	}
	if playbackErr != "" {
		infoLines = append(infoLines, "Ошибка: "+playbackErr)
	}
	info := widget.NewLabel(strings.Join(infoLines, "\n"))
	info.Wrapping = fyne.TextWrapWord
	info.SizeName = theme.SizeNameCaptionText

	items := []fyne.CanvasObject{info, widget.NewSeparator()}

	localLabel := "Локальный файл не выбран (путь не отправляется на сервер)."
	if localName != "" {
		localLabel = "Локальный файл: " + localName + " (путь не отправляется на сервер)."
	}
	localInfo := widget.NewLabel(localLabel)
	localInfo.Wrapping = fyne.TextWrapWord
	localInfo.SizeName = theme.SizeNameCaptionText
	localChoose := widget.NewButton("Выбрать…", func() {
		closeAndRun(func() { a.watchPartyChooseLocalFile(msg) })
	})
	items = append(items, container.NewBorder(nil, nil, nil, localChoose, localInfo))
	if localPath != "" {
		text := "Использовать локальный файл"
		if selected == "local" {
			text = "✓ Используется локальный файл"
		}
		items = append(items, widget.NewButton(text, func() {
			closeAndRun(func() { a.watchPartySelectSource(msg, "local") })
		}))
	}

	items = append(items, widget.NewSeparator(), widget.NewLabel("Общие источники комнаты:"))
	if len(sources) == 0 {
		items = append(items, widget.NewLabel("Пока нет общих источников."))
	} else {
		list := container.NewVBox()
		for _, src := range sources {
			src := src
			title := truncateRunes(watchPartySourceTitle(src), 42)
			label := fmt.Sprintf("%s · %s", title, src.Kind)
			if src.AddedBy != "" {
				label += " · +" + truncateRunes(src.AddedBy, 16)
			}
			if selected == src.ID {
				label = "✓ " + label
			}
			selBtn := widget.NewButton(label, func() {
				closeAndRun(func() { a.watchPartySelectSource(msg, src.ID) })
			})
			canRemove := isHost || free || strings.TrimSpace(src.AddedBy) == selfNick
			if canRemove {
				rmBtn := widget.NewButton("✕", func() {
					closeAndRun(func() { a.watchPartyRemoveSource(msg, src.ID) })
				})
				list.Add(container.NewBorder(nil, nil, nil, rmBtn, selBtn))
			} else {
				list.Add(selBtn)
			}
		}
		scroll := container.NewVScroll(list)
		scroll.SetMinSize(fyne.NewSize(460, 160))
		items = append(items, scroll)
	}

	urlEntry := widget.NewEntry()
	urlEntry.SetPlaceHolder("https://…/video.torrent или magnet:?xt=…")
	addBtn := widget.NewButton("Добавить источник", func() {
		if err := a.watchPartyAddSource(msg, urlEntry.Text); err != nil {
			dialog.ShowError(err, a.win)
			return
		}
		closeAndRun(nil)
	})
	items = append(items, widget.NewSeparator(),
		widget.NewLabel("Добавить общую ссылку, .torrent-URL или magnet:"),
		urlEntry, addBtn)

	if selected != "" {
		items = append(items, widget.NewButton("Смотреть файл карточки (сбросить источник)", func() {
			closeAndRun(func() { a.watchPartySelectSource(msg, "") })
		}))
	}
	if isHost {
		text := "Разрешить управление всем участникам"
		if free {
			text = "Вернуть управление только ведущему"
		}
		items = append(items, widget.NewSeparator(), widget.NewButton(text, func() {
			closeAndRun(func() { a.watchPartyToggleFreeControl(msg) })
		}))
	}

	d = dialog.NewCustom("Источники и управление", "Закрыть", container.NewVBox(items...), a.win)
	d.Show()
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
			st.SelectedSource = ""
			a.watchPartyResetPlaybackLocked(st)
			st.SourceState = "idle"
			st.LocalPending = false
			st.LocalActionAt = time.Time{}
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
		a.wpPlayerKey = ""
	}
	a.wpMu.Unlock()

	if playerToClose != nil {
		playerToClose.Close()
	}
	a.releaseWatchPartyTorrent(msg.FileID)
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
		a.wpPlayerKey = ""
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
