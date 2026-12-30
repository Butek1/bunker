package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// channelReporter — последний список каналов, увиденных одним клиентом.
type channelReporter struct {
	channels map[uint32]struct{}
	seen     time.Time
}

// channelCleanupTracker хранит наблюдателей каналов и одноразовые таймеры
// отложенного удаления данных исчезнувших каналов.
type channelCleanupTracker struct {
	mu        sync.Mutex
	reporters map[string]*channelReporter
	timers    map[uint32]*time.Timer
	pending   map[uint32]time.Time
}

// reporterKey различает клиентов с мастер-токеном по IP.
func reporterKey(owner string, r *http.Request) string {
	owner = strings.TrimSpace(owner)
	if owner != "" {
		return "user:" + owner
	}
	return "ip:" + remoteIP(r)
}

// handleActiveChannels принимает от клиента список актуальных каналов Mumble.
// POST /api/channels/active {"channels":[1,2,3]}
func (s *fileServer) handleActiveChannels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Channels []uint32 `json:"channels"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64*1024)).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	owner, _ := s.authenticate(r)
	s.reportActiveChannels(reporterKey(owner, r), req.Channels)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// reportActiveChannels обновляет снимок каналов клиента и пересчитывает
// таймеры очистки для каналов, которых больше нет ни у одного клиента.
func (s *fileServer) reportActiveChannels(reporter string, ids []uint32) {
	set := make(map[uint32]struct{}, len(ids))
	for _, id := range ids {
		if id > 0 {
			set[id] = struct{}{}
		}
	}
	ct := &s.channelTracker
	ct.mu.Lock()
	if ct.reporters == nil {
		ct.reporters = make(map[string]*channelReporter)
	}
	ct.reporters[reporter] = &channelReporter{channels: set, seen: time.Now()}
	ct.mu.Unlock()
	s.reconcileChannelCleanup(false)
}

// liveChannelObserversLocked удаляет устаревших наблюдателей и возвращает
// объединение видимых ими каналов. Вызывать под ct.mu.
func (s *fileServer) liveChannelObserversLocked(now time.Time) (bool, map[uint32]struct{}) {
	ct := &s.channelTracker
	active := make(map[uint32]struct{})
	hasLive := false
	for key, rep := range ct.reporters {
		if rep == nil || now.Sub(rep.seen) > channelReportTTL {
			delete(ct.reporters, key)
			continue
		}
		hasLive = true
		for id := range rep.channels {
			active[id] = struct{}{}
		}
	}
	return hasLive, active
}

func (s *fileServer) channelCleanupMinutes() int {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	return s.channelCleanupMin
}

func (s *fileServer) channelCleanupUnitDuration() time.Duration {
	unit := s.channelCleanupUnit
	if unit <= 0 {
		unit = time.Minute
	}
	return unit
}

// channelDataChannels возвращает каналы (кроме корня), для которых на сервере
// есть сообщения или файлы.
func (s *fileServer) channelDataChannels() map[uint32]struct{} {
	out := make(map[uint32]struct{})

	s.mu.Lock()
	for _, meta := range s.files {
		if meta != nil && meta.ChannelID > 0 {
			out[meta.ChannelID] = struct{}{}
		}
	}
	s.mu.Unlock()

	s.historyMu.Lock()
	s.ensureHistoryStateLocked()
	for ch, list := range s.messages {
		if ch > 0 && len(list) > 0 {
			out[ch] = struct{}{}
		}
	}
	s.historyMu.Unlock()

	if dir := s.stateDir(); dir != "" {
		entries, err := os.ReadDir(filepath.Join(dir, "messages"))
		if err == nil {
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
					continue
				}
				base := strings.TrimSuffix(entry.Name(), ".json")
				id, err := strconv.ParseUint(base, 10, 32)
				if err == nil && id > 0 {
					out[uint32(id)] = struct{}{}
				}
			}
		}
	}
	return out
}

// startChannelCleanupOnStartup ставит на очистку данные всех каналов,
// найденные на диске после запуска сервера. Клиенты отменят таймеры,
// когда пришлют актуальный список каналов Mumble.
func (s *fileServer) startChannelCleanupOnStartup() {
	ct := &s.channelTracker
	ct.mu.Lock()
	for ch, timer := range ct.timers {
		if timer != nil {
			timer.Stop()
		}
		delete(ct.timers, ch)
	}
	ct.pending = make(map[uint32]time.Time)
	ct.mu.Unlock()
	s.reconcileChannelCleanup(true)
}

// rescheduleChannelCleanups пересчитывает таймеры после изменения chanttl.
// Без живых наблюдателей новые таймеры не ставятся: их запустит следующий
// отчёт клиентов о каналах.
func (s *fileServer) rescheduleChannelCleanups() {
	ct := &s.channelTracker
	ct.mu.Lock()
	for ch, timer := range ct.timers {
		if timer != nil {
			timer.Stop()
		}
		delete(ct.timers, ch)
	}
	ct.pending = make(map[uint32]time.Time)
	ct.mu.Unlock()
	s.reconcileChannelCleanup(false)
}

// reconcileChannelCleanup отменяет таймеры вернувшихся каналов и назначает
// одноразовые таймеры исчезнувшим. При allWhenNoReporters=true данные всех
// каналов считаются осиротевшими, пока ни один клиент не прислал список.
func (s *fileServer) reconcileChannelCleanup(allWhenNoReporters bool) {
	ct := &s.channelTracker
	ct.mu.Lock()
	defer ct.mu.Unlock()

	if ct.reporters == nil {
		ct.reporters = make(map[string]*channelReporter)
	}
	if ct.timers == nil {
		ct.timers = make(map[uint32]*time.Timer)
	}
	if ct.pending == nil {
		ct.pending = make(map[uint32]time.Time)
	}

	now := time.Now()
	hasLive, active := s.liveChannelObserversLocked(now)
	if !hasLive && !allWhenNoReporters {
		return
	}

	// Вернувшийся канал отменяет запланированное удаление.
	for ch := range active {
		if timer := ct.timers[ch]; timer != nil {
			timer.Stop()
			delete(ct.timers, ch)
		}
		delete(ct.pending, ch)
	}

	mins := s.channelCleanupMinutes()
	if mins < 0 {
		for ch, timer := range ct.timers {
			if timer != nil {
				timer.Stop()
			}
			delete(ct.timers, ch)
		}
		ct.pending = make(map[uint32]time.Time)
		return
	}

	dataChannels := s.channelDataChannels()
	unit := s.channelCleanupUnitDuration()
	for ch := range dataChannels {
		if ch == 0 {
			continue
		}
		if _, ok := active[ch]; ok {
			continue
		}
		if mins == 0 {
			if timer := ct.timers[ch]; timer != nil {
				timer.Stop()
				delete(ct.timers, ch)
			}
			delete(ct.pending, ch)
			s.cleanupChannelData(ch)
			continue
		}
		if _, exists := ct.timers[ch]; exists {
			continue
		}
		id := ch
		duration := time.Duration(mins) * unit
		ct.timers[id] = time.AfterFunc(duration, func() {
			s.channelCleanupTimerFired(id)
		})
		ct.pending[id] = now.Add(duration)
	}
}

// channelCleanupTimerFired срабатывает по истечении срока хранения
// исчезнувшего канала. Если канал успел вернуться, данные сохраняются.
func (s *fileServer) channelCleanupTimerFired(channelID uint32) {
	ct := &s.channelTracker
	ct.mu.Lock()
	defer ct.mu.Unlock()
	delete(ct.timers, channelID)
	delete(ct.pending, channelID)

	hasLive, active := s.liveChannelObserversLocked(time.Now())
	if hasLive {
		if _, ok := active[channelID]; ok {
			return
		}
	}
	s.cleanupChannelData(channelID)
}

// cleanupChannelData удаляет историю сообщений и серверные файлы канала,
// закрывает его сеансы Watch Party и сохраняет метаданные/сиды для P2P.
func (s *fileServer) cleanupChannelData(channelID uint32) {
	if channelID == 0 {
		return
	}

	fileIDs := make(map[string]struct{})

	// История сообщений и пароль канала.
	s.historyMu.Lock()
	s.ensureHistoryStateLocked()
	s.loadChannelMessagesLocked(channelID)
	for _, msg := range s.messages[channelID] {
		if msg.FileID != "" {
			fileIDs[msg.FileID] = struct{}{}
		}
	}
	delete(s.messages, channelID)
	delete(s.messagesLoaded, channelID)
	delete(s.messageVersions, channelID)
	delete(s.channelPasswords, channelID)
	s.persistChannelPasswordsLocked()
	s.historyMu.Unlock()

	if dir := s.stateDir(); dir != "" {
		path := filepath.Join(dir, "messages", strconv.FormatUint(uint64(channelID), 10)+".json")
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			log.Printf("channel cleanup: не удалось удалить %s: %v", path, err)
		}
	}

	// Файлы канала: убираем с диска, но оставляем в retired ради выдачи
	// списка активных P2P-сидов уже начатым загрузкам.
	s.mu.Lock()
	if s.retired == nil {
		s.retired = make(map[string]*FileMeta)
	}
	var removed []*FileMeta
	for id, meta := range s.files {
		if meta == nil {
			continue
		}
		_, inMessages := fileIDs[id]
		if meta.ChannelID != channelID && !inMessages {
			continue
		}
		delete(s.files, id)
		s.retired[id] = meta
		removed = append(removed, meta)
		delete(fileIDs, id)
	}
	s.mu.Unlock()

	for _, meta := range removed {
		s.removeFileArtifacts(meta.ID, meta.DiskName)
		log.Printf("channel cleanup: удалён файл %s канала %d (%s)", meta.ID, channelID, meta.Name)
	}

	if len(fileIDs) > 0 || len(removed) > 0 {
		s.wpMu.Lock()
		for id := range fileIDs {
			delete(s.watchParties, id)
		}
		for _, meta := range removed {
			delete(s.watchParties, meta.ID)
		}
		s.wpMu.Unlock()
	}
}

// setChannelCleanupStatusLines добавляет в status сведения о таймере очистки.
func (s *fileServer) channelCleanupStatusLines() []string {
	mins := s.channelCleanupMinutes()
	mode := fmt.Sprintf("через %d мин", mins)
	if mins < 0 {
		mode = "отключена"
	} else if mins == 0 {
		mode = "сразу"
	}

	ct := &s.channelTracker
	ct.mu.Lock()
	type pendingView struct {
		channel uint32
		left    time.Duration
	}
	views := make([]pendingView, 0, len(ct.pending))
	now := time.Now()
	for ch, until := range ct.pending {
		left := until.Sub(now)
		if left < 0 {
			left = 0
		}
		views = append(views, pendingView{channel: ch, left: left})
	}
	ct.mu.Unlock()
	sort.Slice(views, func(i, j int) bool { return views[i].channel < views[j].channel })

	first := "Очистка каналов: " + mode
	if len(views) > 0 {
		first += fmt.Sprintf(" | ожидают: %d", len(views))
	}
	lines := []string{first}
	for _, v := range views {
		secs := int(v.left.Round(time.Second) / time.Second)
		if secs < 0 {
			secs = 0
		}
		var left string
		if secs >= 60 {
			left = fmt.Sprintf("%d мин %d с", secs/60, secs%60)
		} else {
			left = fmt.Sprintf("%d с", secs)
		}
		lines = append(lines, fmt.Sprintf("  канал %d: через %s", v.channel, left))
	}
	return lines
}
