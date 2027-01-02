package main

import (
	"bufio"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2/test"
)

func startCommandReader(t *testing.T, r *os.File) <-chan string {
	t.Helper()
	lines := make(chan string, 32)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	return lines
}

func expectLines(t *testing.T, lines <-chan string, want ...string) {
	t.Helper()
	for _, w := range want {
		select {
		case got, ok := <-lines:
			if !ok {
				t.Fatalf("pipe closed before expected line %q", w)
			}
			if got != w {
				t.Fatalf("команда в mpv: получено %q, ожидалось %q", got, w)
			}
		case <-time.After(time.Second):
			t.Fatalf("таймаут ожидания команды %q", w)
		}
	}
}

func TestApplyRemoteCommandPipeNotReady(t *testing.T) {
	ctrl := &MPVController{lastPos: 10, paused: true}
	ctrl.ApplyRemoteCommand("play", 10)
	if pos, paused := ctrl.getState(); !paused || pos != 10 {
		t.Fatalf("без готового канала состояние не должно меняться: pos=%.3f paused=%v", pos, paused)
	}
}

func TestApplyRemoteCommandPlayPauseSync(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	lines := startCommandReader(t, r)

	ctrl := &MPVController{pipe: w, lastPos: 10, paused: true}
	defer w.Close()

	// Небольшое расхождение (<= 0.25 с): только переключаем паузу.
	ctrl.ApplyRemoteCommand("play", 10.1)
	expectLines(t, lines, `{"command":["set_property","pause",false]}`)
	if pos, paused := ctrl.getState(); paused || pos != 10 {
		t.Fatalf("после play: pos=%.3f paused=%v", pos, paused)
	}

	ctrl.ApplyRemoteCommand("pause", 10.1)
	expectLines(t, lines, `{"command":["set_property","pause",true]}`)
	if _, paused := ctrl.getState(); !paused {
		t.Fatalf("после pause должно быть paused=true")
	}

	// Расхождение больше 0.25 с: при play сначала перемотка, затем запуск.
	ctrl.ApplyRemoteCommand("play", 11)
	expectLines(t, lines,
		`{"command":["seek",11.000,"absolute"]}`,
		`{"command":["set_property","pause",false]}`,
	)
	if pos, paused := ctrl.getState(); paused || pos != 11 {
		t.Fatalf("после play с перемоткой: pos=%.3f paused=%v", pos, paused)
	}

	// При pause сначала пауза, затем перемотка.
	ctrl.ApplyRemoteCommand("pause", 14)
	expectLines(t, lines,
		`{"command":["set_property","pause",true]}`,
		`{"command":["seek",14.000,"absolute"]}`,
	)
	if pos, paused := ctrl.getState(); !paused || pos != 14 {
		t.Fatalf("после pause с перемоткой: pos=%.3f paused=%v", pos, paused)
	}

	// Явный seek не меняет состояние паузы.
	ctrl.ApplyRemoteCommand("seek", 20)
	expectLines(t, lines, `{"command":["seek",20.000,"absolute"]}`)
	if pos, paused := ctrl.getState(); !paused || pos != 20 {
		t.Fatalf("после seek: pos=%.3f paused=%v", pos, paused)
	}
}

func TestPipePollReaderReadsLinesWithoutPendingRead(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()

	ctrl := &MPVController{}
	reader := &pipePollReader{f: r, c: ctrl}
	lines := make(chan string, 4)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(reader)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()

	time.Sleep(50 * time.Millisecond)
	if _, err := io.WriteString(w, "first {\"event\":\"x\"}\n"); err != nil {
		t.Fatalf("write first: %v", err)
	}
	select {
	case got := <-lines:
		if !strings.Contains(got, "first") {
			t.Fatalf("неожиданная строка: %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("таймаут чтения первой строки")
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := io.WriteString(w, "second\n"); err != nil {
		t.Fatalf("write second: %v", err)
	}
	select {
	case got := <-lines:
		if got != "second" {
			t.Fatalf("неожиданная строка: %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("таймаут чтения второй строки")
	}

	// Останавливаем reader до закрытия pipe, чтобы не читать уже закрытый
	// дескриптор (иначе -race видит гонку с defer r.Close).
	ctrl.mu.Lock()
	ctrl.closed = true
	ctrl.mu.Unlock()
	deadline := time.After(time.Second)
	for {
		select {
		case _, ok := <-lines:
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("reader не завершился после остановки")
		}
	}
}

func TestMPVLocalSeekUsesFreshTimePos(t *testing.T) {
	var actions []struct {
		action string
		pos    float64
	}
	ctrl := &MPVController{fileID: "f1", lastPos: 10}
	ctrl.OnLocalAction = func(fileID, action string, pos float64) {
		actions = append(actions, struct {
			action string
			pos    float64
		}{action, pos})
	}

	// mpv сначала присылает seek, и только потом time-pos с новой позицией.
	ctrl.handleSeekEvent()
	if len(actions) != 0 {
		t.Fatalf("событие seek не должно сразу отправлять старую позицию: %+v", actions)
	}
	ctrl.handleTimePosChange(25)
	if len(actions) != 1 || actions[0].action != "seek" || actions[0].pos != 25 {
		t.Fatalf("ожидался seek на 25, получено %+v", actions)
	}
	// Следующее плавное обновление time-pos не должно повторять seek.
	ctrl.handleTimePosChange(25.05)
	if len(actions) != 1 {
		t.Fatalf("обычное обновление time-pos не должно давать seek: %+v", actions)
	}

	// Короткая перемотка (меньше порога скачка) ловится по событию seek.
	ctrl.handleSeekEvent()
	ctrl.handleTimePosChange(25.6)
	if len(actions) != 2 || actions[1].action != "seek" || actions[1].pos != 25.6 {
		t.Fatalf("короткая перемотка не распознана: %+v", actions)
	}

	// Эхо удалённой перемотки подавляется и не отправляется обратно.
	ctrl.mu.Lock()
	ctrl.suppressUntil = time.Now().Add(time.Second)
	ctrl.mu.Unlock()
	ctrl.handleSeekEvent()
	ctrl.handleTimePosChange(5)
	if len(actions) != 2 {
		t.Fatalf("удалённая перемотка не должна рассылаться обратно: %+v", actions)
	}
}

func TestLocalSeekNotRevertedByStaleSnapshots(t *testing.T) {
	a := &App{
		cfg: &Config{Nickname: "me"},
		p2p: &P2PManager{},
		wpSessions: map[string]*watchPartyState{
			"f1": {
				Active: true, Joined: true, FileID: "f1", Host: "me", SelfNick: "me",
				Playing: false, Position: 10, Seq: 5,
				Members: map[string]WatchPartyMember{
					"me":    {Nick: "me", Progress: 100, Ready: true},
					"other": {Nick: "other", Progress: 100, Ready: true},
				},
			},
		},
	}
	mkSnap := func(seq int64, pos float64, playing bool) WatchPartySnapshot {
		return WatchPartySnapshot{
			Active: true, Host: "me", Playing: playing, Position: pos, Seq: seq,
			Members: map[string]WatchPartyMemberInfo{
				"me":    {Nick: "me", Progress: 100, Ready: true},
				"other": {Nick: "other", Progress: 100, Ready: true},
			},
		}
	}

	a.onLocalMPVAction("f1", "seek", 30)
	st := a.wpSessions["f1"]
	if !st.LocalPending || st.LocalActionID != 1 || st.Position != 30 {
		t.Fatalf("локальная перемотка не отмечена: %+v", st)
	}

	// Опрос, начатый до отправки seek, принёс старую позицию — не откатываем.
	a.applyWatchPartySnapshot("f1", 0, "", mkSnap(5, 10, false), true)
	if st.Position != 30 || !st.LocalPending {
		t.Fatalf("устаревший снимок откатил локальную перемотку: %+v", st)
	}

	// Подтверждение нашего POST применяет состояние и снимает pending.
	a.applyWatchPartySnapshotWithLocal("f1", 0, "", mkSnap(6, 30, false), true, 1)
	if st.LocalPending || st.Position != 30 || st.Seq != 6 {
		t.Fatalf("подтверждение локального seek не применено: %+v", st)
	}

	// Запоздавший старый GET после подтверждения отбрасывается по Seq.
	a.applyWatchPartySnapshot("f1", 0, "", mkSnap(5, 10, false), true)
	if st.Position != 30 || st.Seq != 6 {
		t.Fatalf("старый снимок после подтверждения откатил состояние: %+v", st)
	}

	// Две быстрые перемотки: ответ на первую не должен откатывать вторую.
	a.onLocalMPVAction("f1", "seek", 40)
	a.applyWatchPartySnapshotWithLocal("f1", 0, "", mkSnap(7, 30, false), true, 1)
	if st.Position != 40 || !st.LocalPending {
		t.Fatalf("ответ на старую перемотку откатил новую: %+v", st)
	}
	a.applyWatchPartySnapshotWithLocal("f1", 0, "", mkSnap(8, 40, false), true, 2)
	if st.Position != 40 || st.LocalPending || st.Seq != 8 {
		t.Fatalf("ответ на новую перемотку не применён: %+v", st)
	}

	// Ошибка отправки снимает pending, чтобы следующий опрос восстановил серверное состояние.
	a.onLocalMPVAction("f1", "seek", 50)
	a.clearWatchPartyLocalPendingOnFail("f1", 3)
	if st.LocalPending {
		t.Fatal("ошибка POST должна снимать LocalPending")
	}
	a.applyWatchPartySnapshot("f1", 0, "", mkSnap(9, 45, false), true)
	if st.Position != 45 || st.Seq != 9 {
		t.Fatalf("после ошибки не применено серверное состояние: %+v", st)
	}
}

func TestMPVLocalAndRemoteSpeed(t *testing.T) {
	type speedAction struct {
		action string
		value  float64
	}
	var actions []speedAction
	ctrl := &MPVController{
		fileID: "f1",
		speed:  1,
		OnLocalAction: func(fileID, act string, v float64) {
			actions = append(actions, speedAction{action: act, value: v})
		},
	}
	ctrl.handleSpeedChange(1.5)
	if len(actions) != 1 || actions[0].action != "speed" || math.Abs(actions[0].value-1.5) > 1e-6 {
		t.Fatalf("локальное изменение скорости не отправлено: %+v", actions)
	}
	// Повторное событие с той же скоростью не должно рассылаться.
	ctrl.handleSpeedChange(1.5)
	if len(actions) != 1 {
		t.Fatalf("дублирующее событие скорости отправлено: %+v", actions)
	}

	// Удалённая команда обновляет скорость и подавляет эхо.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	ctrl.mu.Lock()
	ctrl.pipe = w
	ctrl.mu.Unlock()
	ctrl.ApplyRemoteSpeed(2)
	ctrl.handleSpeedChange(2)
	if got := ctrl.getSpeed(); math.Abs(got-2) > 1e-6 {
		t.Fatalf("скорость после удалённой команды: %v", got)
	}
	if len(actions) != 1 {
		t.Fatalf("эхо удалённой скорости не должно отправляться: %+v", actions)
	}
	_ = w.Close()

	// Некорректные значения не ломают состояние.
	ctrl.handleSpeedChange(math.NaN())
	ctrl.handleSpeedChange(math.Inf(1))
	if got := ctrl.getSpeed(); math.Abs(got-2) > 1e-6 {
		t.Fatalf("некорректная скорость изменила состояние: %v", got)
	}
	ctrl.ApplyRemoteSpeed(100)
	if got := ctrl.getSpeed(); math.Abs(got-4) > 1e-6 {
		t.Fatalf("скорость должна ограничиваться 4, получено %v", got)
	}
}

func TestWatchPartySpeedLocalPendingAndSnapshot(t *testing.T) {
	a := &App{
		cfg: &Config{Nickname: "me"},
		p2p: &P2PManager{},
		wpSessions: map[string]*watchPartyState{
			"f1": {
				Active: true, Joined: true, FileID: "f1", Host: "me", SelfNick: "me",
				Playing: true, Position: 10, Speed: 1, Seq: 5, UpdatedAt: time.Now(),
				Members: map[string]WatchPartyMember{
					"me":    {Nick: "me", Progress: 100, Ready: true},
					"other": {Nick: "other", Progress: 100, Ready: true},
				},
			},
		},
	}
	mkSnap := func(seq int64, speed float64) WatchPartySnapshot {
		return WatchPartySnapshot{
			Active: true, Host: "me", Playing: true, Position: 10, Speed: speed, Seq: seq,
			Members: map[string]WatchPartyMemberInfo{
				"me":    {Nick: "me", Progress: 100, Ready: true},
				"other": {Nick: "other", Progress: 100, Ready: true},
			},
		}
	}
	a.onLocalMPVAction("f1", "speed", 2)
	st := a.wpSessions["f1"]
	if !st.LocalPending || math.Abs(st.Speed-2) > 1e-6 {
		t.Fatalf("локальная скорость не отмечена: %+v", st)
	}
	// Устаревший снимок со старой скоростью не откатывает изменение.
	a.applyWatchPartySnapshot("f1", 0, "", mkSnap(5, 1), true)
	if math.Abs(st.Speed-2) > 1e-6 || !st.LocalPending {
		t.Fatalf("устаревший снимок откатил скорость: %+v", st)
	}
	// Подтверждение нашего действия применяет скорость и снимает pending.
	a.applyWatchPartySnapshotWithLocal("f1", 0, "", mkSnap(6, 2), true, 1)
	if st.LocalPending || math.Abs(st.Speed-2) > 1e-6 {
		t.Fatalf("подтверждение скорости не применено: %+v", st)
	}
	// Удалённое изменение скорости применяется.
	a.applyWatchPartySnapshot("f1", 0, "", mkSnap(7, 0.5), true)
	if math.Abs(st.Speed-0.5) > 1e-6 {
		t.Fatalf("удалённая скорость не применена: %+v", st)
	}
}

func TestLeaveOtherWatchParties(t *testing.T) {
	a := &App{
		cfg: &Config{Nickname: "user1"},
		wpSessions: map[string]*watchPartyState{
			"keep": {
				Active: true, Joined: true, Host: "user1", SelfNick: "user1",
				Members: map[string]WatchPartyMember{"user1": {Nick: "user1"}},
			},
			"only": {
				Active: true, Joined: true, Host: "user1", SelfNick: "user1",
				Members: map[string]WatchPartyMember{"user1": {Nick: "user1"}},
			},
			"shared": {
				Active: true, Joined: true, Host: "user1", SelfNick: "user1",
				Members: map[string]WatchPartyMember{
					"user1": {Nick: "user1"},
					"butek": {Nick: "butek"},
				},
			},
			"memberOnly": {
				Active: true, Joined: false, SelfNick: "user1",
				Members: map[string]WatchPartyMember{"user1": {Nick: "user1"}},
			},
			"other": {
				Active: true, Joined: false, Host: "butek",
				Members: map[string]WatchPartyMember{"butek": {Nick: "butek"}},
			},
		},
	}
	oldPlayer := &MPVController{fileID: "only"}
	a.wpPlayer = oldPlayer

	a.leaveOtherWatchParties("keep")

	if _, ok := a.wpSessions["only"]; ok {
		t.Fatal("сеанс only должен быть удалён")
	}
	if _, ok := a.wpSessions["memberOnly"]; ok {
		t.Fatal("сеанс memberOnly должен быть удалён")
	}
	shared := a.wpSessions["shared"]
	if shared == nil {
		t.Fatal("сеанс shared должен остаться активным для butek")
	}
	if shared.Joined || shared.Host != "butek" || len(shared.Members) != 1 {
		t.Fatalf("некорректное состояние shared после выхода user1: %+v", shared)
	}
	if _, exists := shared.Members["user1"]; exists {
		t.Fatalf("user1 не должен оставаться в shared: %+v", shared.Members)
	}
	if shared.Members["butek"].Nick != "butek" {
		t.Fatalf("butek должен остаться в shared: %+v", shared.Members)
	}
	keep := a.wpSessions["keep"]
	if keep == nil || !keep.Joined || keep.Members["user1"].Nick != "user1" {
		t.Fatalf("сеанс keep должен остаться без изменений: %+v", keep)
	}
	if other := a.wpSessions["other"]; other == nil || len(other.Members) != 1 {
		t.Fatalf("чужой сеанс other не должен затрагиваться: %+v", other)
	}
	if !oldPlayer.isClosed() {
		t.Fatal("старый mpv должен быть закрыт")
	}
	if a.wpPlayer != nil {
		t.Fatal("ссылка на старый mpv должна быть очищена")
	}
}

func TestWatchPartySnapshotCopiesSourcesAndClearsRemovedSelection(t *testing.T) {
	a := &App{
		cfg: &Config{Nickname: "me"},
		wpSessions: map[string]*watchPartyState{
			"f1": {
				Active: true, Joined: true, FileID: "f1", Host: "me", SelfNick: "me",
				Playing: false, Position: 10, Speed: 1, Seq: 5,
				Sources: []WatchPartySourceInfo{
					{ID: "src1", Kind: "direct", URL: "https://example.com/a.mp4", Name: "A"},
				},
				SelectedSource:     "src1",
				PlaybackKey:        "direct:src1",
				PlaybackURL:        "https://example.com/a.mp4",
				PlaybackName:       "A",
				PlaybackSize:       123,
				PlaybackErr:        "old error",
				TorrentPreparedKey: "torrent:src1",
				TorrentGen:         3,
				TorrentErr:         "torrent error",
				SourcePct:          42,
				SourceBuffer:       30,
				SourceState:        "buffering",
				SourceReportedPct:  40,
				Members: map[string]WatchPartyMember{
					"me": {Nick: "me", Progress: 42, Source: "src1", State: "buffering", Buffer: 30},
				},
			},
		},
	}
	snap, ok := a.getWatchPartySnapshot("f1")
	if !ok || len(snap.Sources) != 1 {
		t.Fatalf("снимок не получен: ok=%v snap=%+v", ok, snap)
	}
	snap.Sources[0].Name = "изменено"
	if a.wpSessions["f1"].Sources[0].Name != "A" {
		t.Fatal("getWatchPartySnapshot должен копировать срез источников")
	}

	// Сервер удалил выбранный источник: локальная подготовка сбрасывается.
	a.applyWatchPartySnapshot("f1", 0, "", WatchPartySnapshot{
		Active: true, Host: "me", Seq: 6, Position: 10, Speed: 1,
		Members: map[string]WatchPartyMemberInfo{
			"me": {Nick: "me", Progress: 100, Ready: true},
		},
	}, false)
	st := a.wpSessions["f1"]
	if st.SelectedSource != "" {
		t.Fatalf("удалённый источник должен очиститься: %+v", st)
	}
	if st.PlaybackKey != "" || st.PlaybackURL != "" || st.PlaybackName != "" || st.PlaybackSize != 0 || st.PlaybackErr != "" {
		t.Fatalf("данные воспроизведения удалённого источника не очищены: %+v", st)
	}
	if st.TorrentPreparedKey != "" || st.TorrentErr != "" || st.TorrentSession != nil || st.TorrentGen <= 3 {
		t.Fatalf("торрент-подготовка удалённого источника не сброшена: %+v", st)
	}
	if st.SourceState != "idle" || st.SourcePct != 0 || st.SourceBuffer != 0 {
		t.Fatalf("состояние источника не сброшено: %+v", st)
	}
	if m := st.Members["me"]; m.Source != "" || m.State != "idle" || m.Ready {
		t.Fatalf("участник должен вернуться в idle после удаления источника: %+v", m)
	}
}

func TestWatchPartyRemoveSourceOnlyResetsSelected(t *testing.T) {
	mkApp := func() *App {
		return &App{
			cfg: &Config{Nickname: "me"},
			p2p: &P2PManager{},
			wpSessions: map[string]*watchPartyState{
				"f1": {
					Active: true, Joined: true, FileID: "f1", Host: "me", SelfNick: "me", ChannelID: 7,
					Sources: []WatchPartySourceInfo{
						{ID: "src1", Kind: "direct", URL: "https://example.com/a.mp4"},
						{ID: "src2", Kind: "direct", URL: "https://example.com/b.mp4"},
					},
					SelectedSource: "src1",
					SourcePct:      100,
					SourceBuffer:   100,
					SourceState:    "playing",
					Members: map[string]WatchPartyMember{
						"me": {Nick: "me", Progress: 100, Source: "src1", State: "playing", Buffer: 100},
					},
				},
			},
		}
	}

	a := mkApp()
	a.watchPartyRemoveSource(ChatMessage{FileID: "f1", ChannelID: 7}, "src2")
	st := a.wpSessions["f1"]
	if st.SelectedSource != "src1" || st.SourceState != "playing" || st.SourcePct != 100 {
		t.Fatalf("удаление невыбранного источника не должно сбрасывать воспроизведение: %+v", st)
	}
	if len(a.wpSendQueue) != 1 || a.wpSendQueue[0].action != "source_remove" || a.wpSendQueue[0].sourceID != "src2" {
		t.Fatalf("ожидалось только source_remove для src2: %+v", a.wpSendQueue)
	}

	a = mkApp()
	a.watchPartyRemoveSource(ChatMessage{FileID: "f1", ChannelID: 7}, "src1")
	st = a.wpSessions["f1"]
	if st.SelectedSource != "" || st.SourceState != "idle" || st.SourcePct != 0 || st.SourceBuffer != 0 {
		t.Fatalf("удаление выбранного источника должно сбросить состояние: %+v", st)
	}
	if m := st.Members["me"]; m.State != "idle" || m.Ready || m.Source != "" {
		t.Fatalf("участник должен перейти в idle: %+v", m)
	}
	if len(a.wpSendQueue) != 2 ||
		a.wpSendQueue[0].action != "source_remove" || a.wpSendQueue[0].sourceID != "src1" ||
		a.wpSendQueue[1].action != "state" || a.wpSendQueue[1].state != "idle" {
		t.Fatalf("ожидались source_remove и state idle: %+v", a.wpSendQueue)
	}
}

func TestWatchPartyAddSourceAndQueueDedupe(t *testing.T) {
	cases := []struct {
		raw  string
		kind string
		ok   bool
	}{
		{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567", "magnet", true},
		{"https://example.com/video.torrent", "torrent", true},
		{"https://example.com/video.torrent?token=1", "torrent", true},
		{"http://example.com/video.mp4", "direct", true},
		{"ftp://example.com/video.mp4", "", false},
		{"not a url", "", false},
	}
	for _, tc := range cases {
		kind, ok := detectWatchPartySourceKind(tc.raw)
		if ok != tc.ok || kind != tc.kind {
			t.Fatalf("detectWatchPartySourceKind(%q) = (%q,%v), ожидалось (%q,%v)", tc.raw, kind, ok, tc.kind, tc.ok)
		}
	}

	a := &App{
		cfg: &Config{Nickname: "me"},
		p2p: &P2PManager{},
		wpSessions: map[string]*watchPartyState{
			"f1": {
				Active: true, Joined: true, FileID: "f1", Host: "me", SelfNick: "me", ChannelID: 7,
				Members: map[string]WatchPartyMember{"me": {Nick: "me"}},
			},
		},
	}
	if err := a.watchPartyAddSource(ChatMessage{FileID: "f1", ChannelID: 7}, ""); err == nil {
		t.Fatal("пустая ссылка должна отклоняться")
	}
	if err := a.watchPartyAddSource(ChatMessage{FileID: "f1", ChannelID: 7}, "ftp://example.com/a.mp4"); err == nil {
		t.Fatal("ftp-ссылка должна отклоняться")
	}
	if err := a.watchPartyAddSource(ChatMessage{FileID: "f1", ChannelID: 7}, "https://example.com/a.torrent?x=1"); err != nil {
		t.Fatalf("добавление .torrent-ссылки: %v", err)
	}
	if len(a.wpSendQueue) != 1 {
		t.Fatalf("ожидалось одно действие source_add: %+v", a.wpSendQueue)
	}
	job := a.wpSendQueue[0]
	if job.action != "source_add" || job.nick != "me" || job.sourceInfo == nil ||
		job.sourceInfo.Kind != "torrent" || job.sourceInfo.URL != "https://example.com/a.torrent?x=1" {
		t.Fatalf("некорректное действие source_add: %+v", job)
	}

	// Повторные state-отчёты одного файла заменяются последними.
	a.wpSendQueue = nil
	a.postWatchPartySourceState("f1", "me", "src1", "buffering", 10, 5, 7)
	a.postWatchPartySourceState("f1", "me", "src1", "playing", 20, 15, 7)
	if len(a.wpSendQueue) != 1 {
		t.Fatalf("state-отчёты должны схлопываться: %+v", a.wpSendQueue)
	}
	last := a.wpSendQueue[0]
	if last.action != "state" || last.progress != 20 || last.buffer != 15 || last.state != "playing" {
		t.Fatalf("оставлен не последний state: %+v", last)
	}

	// Очередь ограничена.
	for i := 0; i < wpSendQueueLimit+10; i++ {
		a.postWatchPartyAction("f1", "me", "seek", 100, float64(i), false, 7, "")
	}
	if len(a.wpSendQueue) != wpSendQueueLimit {
		t.Fatalf("размер очереди = %d, ожидалось %d", len(a.wpSendQueue), wpSendQueueLimit)
	}
	if lastJob := a.wpSendQueue[len(a.wpSendQueue)-1]; lastJob.position != float64(wpSendQueueLimit+9) {
		t.Fatalf("последнее действие потеряно: %+v", lastJob)
	}
}

func TestWatchPartyPlaybackErrorAndReset(t *testing.T) {
	a := &App{
		cfg: &Config{Nickname: "me"},
		p2p: &P2PManager{},
		wpSessions: map[string]*watchPartyState{
			"f1": {
				Active: true, Joined: true, FileID: "f1", Host: "me", SelfNick: "me", ChannelID: 7,
				SelectedSource: "local", LocalPath: "C:/video.mp4", LocalName: "video.mp4",
				PlaybackKey: "local:C:/video.mp4", SourcePct: 100, SourceBuffer: 100,
				SourceState: "ready", TorrentGen: 5,
				Members: map[string]WatchPartyMember{
					"me": {Nick: "me", Progress: 100, Source: "local", State: "ready", Buffer: 100, Ready: true},
				},
			},
		},
	}
	a.markWatchPartyPlaybackError("f1", "local", errors.New("файл недоступен"))
	st := a.wpSessions["f1"]
	if st.PlaybackErr != "файл недоступен" || st.SourceState != "error" || st.PlaybackKey != "" {
		t.Fatalf("ошибка воспроизведения не зафиксирована: %+v", st)
	}
	if st.TorrentGen <= 5 {
		t.Fatalf("поколение подготовки должно увеличиться: %d", st.TorrentGen)
	}
	if m := st.Members["me"]; m.State != "error" || m.Ready || m.Source != "local" {
		t.Fatalf("участник должен быть в состоянии error: %+v", m)
	}
	if !a.watchPartyPlaybackFailed("f1") {
		t.Fatal("watchPartyPlaybackFailed должен вернуть true после ошибки")
	}
	if len(a.wpSendQueue) == 0 || a.wpSendQueue[len(a.wpSendQueue)-1].action != "state" ||
		a.wpSendQueue[len(a.wpSendQueue)-1].state != "error" {
		t.Fatalf("состояние error не отправлено: %+v", a.wpSendQueue)
	}

	// Повторный выбор/сброс источника снимает ошибку и разрешает новый запуск.
	a.wpMu.Lock()
	a.watchPartyResetPlaybackLocked(st)
	a.wpMu.Unlock()
	if a.watchPartyPlaybackFailed("f1") {
		t.Fatalf("после сброса ошибка не должна блокировать запуск: %+v", st)
	}
}

func TestWatchPartyFailTorrentGuardsGeneration(t *testing.T) {
	fyneApp := test.NewApp()
	defer fyneApp.Quit()

	a := &App{
		cfg: &Config{Nickname: "me"},
		p2p: &P2PManager{},
		wpSessions: map[string]*watchPartyState{
			"f1": {
				Active: true, Joined: true, FileID: "f1", Host: "me", SelfNick: "me", ChannelID: 7,
				SelectedSource: "src1", TorrentPreparedKey: "torrent:src1", TorrentGen: 5,
				SourcePct: 42, SourceBuffer: 30, SourceState: "buffering",
				Members: map[string]WatchPartyMember{
					"me": {Nick: "me", Progress: 42, Source: "src1", State: "buffering", Buffer: 30},
				},
			},
		},
	}
	st := a.wpSessions["f1"]

	// Ошибка старого поколения подготовки не должна портить новый выбор.
	a.failWatchPartyTorrent("f1", "src1", "torrent:src1", 4, errors.New("старая ошибка"))
	if st.SourceState != "buffering" || st.TorrentErr != "" || st.PlaybackErr != "" ||
		st.TorrentPreparedKey != "torrent:src1" || st.TorrentGen != 5 || len(a.wpSendQueue) != 0 {
		t.Fatalf("устаревшая ошибка не должна менять состояние: %+v queue=%+v", st, a.wpSendQueue)
	}

	a.failWatchPartyTorrent("f1", "src1", "torrent:src1", 5, errors.New("boom"))
	if st.SourceState != "error" || st.TorrentPreparedKey != "" || st.TorrentGen != 6 ||
		st.TorrentErr != "boom" || st.PlaybackErr != "boom" || st.PlaybackKey != "" {
		t.Fatalf("текущая ошибка торрента не зафиксирована: %+v", st)
	}
	if m := st.Members["me"]; m.State != "error" || m.Ready || m.Progress != 42 || m.Buffer != 30 {
		t.Fatalf("участник должен получить error с текущим прогрессом/буфером: %+v", m)
	}
	if len(a.wpSendQueue) != 1 {
		t.Fatalf("ожидался один state-отчёт: %+v", a.wpSendQueue)
	}
	job := a.wpSendQueue[0]
	if job.action != "state" || job.state != "error" || job.progress != 42 || job.buffer != 30 {
		t.Fatalf("некорректный state-отчёт об ошибке: %+v", job)
	}
}

func TestWatchPartySnapshotMarksLocalMemberReady(t *testing.T) {
	a := &App{
		cfg: &Config{Nickname: "me"},
		wpSessions: map[string]*watchPartyState{
			"f1": {Active: true, Joined: true, FileID: "f1", Host: "me", SelfNick: "me", Seq: 1},
		},
	}
	a.applyWatchPartySnapshot("f1", 7, "movie.mp4", WatchPartySnapshot{
		Active: true, Host: "me", Seq: 2, Speed: 1,
		Members: map[string]WatchPartyMemberInfo{
			"me":    {Nick: "me", State: "local", Progress: 0, Ready: false},
			"other": {Nick: "other", State: "ready", Progress: 0, Ready: false},
		},
	}, false)
	st := a.wpSessions["f1"]
	if !st.Members["me"].Ready || !st.Members["other"].Ready {
		t.Fatalf("участники в состоянии local/ready должны считаться готовыми: %+v", st.Members)
	}
}

func TestWatchPartyCardFormattingAndHeight(t *testing.T) {
	state := watchPartyState{
		Active: true, Joined: true, Host: "user1", SelfNick: "user1",
		LocalName: "local.mkv", SelectedSource: "src1",
		SourceState: "buffering", SourcePct: 42, SourceBuffer: 30, PlaybackErr: "boom",
		Sources: []WatchPartySourceInfo{
			{ID: "src1", Kind: "magnet", URL: "magnet:?xt=urn:btih:abc&dn=Clip"},
			{ID: "src2", Kind: "torrent", URL: "https://cdn.example.com/movie.torrent"},
		},
		Members: map[string]WatchPartyMember{
			"user1": {Nick: "user1", Progress: 42, Ready: true, Source: "src1", State: "playing", Buffer: 30},
			"butek": {Nick: "butek", Progress: 100, Ready: true, Source: "local", State: "ready", Buffer: 100},
		},
	}
	info := formatWatchPartyCardInfo(state)
	for _, want := range []string{
		"Ведущий: user1", "управление: только ведущий",
		"Локальный файл: local.mkv", "✓ Clip [magnet]", "movie.torrent [torrent]",
		"Вы: Clip — буферизация (42%, буфер 30%)", "ошибка: boom",
		"butek — локальный, готов, 100%",
	} {
		if !strings.Contains(info, want) {
			t.Fatalf("в сводке карточки нет %q:\n%s", want, info)
		}
	}
	if got := watchPartyMemberSourceLabel("local", nil); got != "локальный" {
		t.Fatalf("подпись local: %q", got)
	}
	if got := watchPartyMemberSourceLabel("missing", state.Sources); got != "missing" {
		t.Fatalf("подпись отсутствующего источника: %q", got)
	}
	if got := watchPartyStateLabel("BUFFERING"); got != "буферизация" {
		t.Fatalf("подпись состояния: %q", got)
	}

	a := &App{
		wpSessions: map[string]*watchPartyState{
			"f1": {
				Active: true, Joined: true,
				LocalName: "local.mkv", SelectedSource: "src1", SourceState: "ready",
				Sources: []WatchPartySourceInfo{{ID: "src1", Kind: "direct", URL: "https://example.com/a.mp4"}},
				Members: map[string]WatchPartyMember{
					"u1": {Nick: "u1"}, "u2": {Nick: "u2"}, "u3": {Nick: "u3"},
					"u4": {Nick: "u4"}, "u5": {Nick: "u5"}, "u6": {Nick: "u6"},
					"u7": {Nick: "u7"},
				},
			},
		},
	}
	extra := a.watchPartyCardExtraHeight("f1")
	if extra <= 0 || extra > 220 {
		t.Fatalf("дополнительная высота карточки вне диапазона: %.2f", extra)
	}
	if got := a.watchPartyCardExtraHeight("missing"); got != 0 {
		t.Fatalf("для отсутствующего сеанса высота должна быть 0, получено %.2f", got)
	}
	a.wpSessions["f1"].Members = map[string]WatchPartyMember{"u1": {Nick: "u1"}}
	a.wpSessions["f1"].LocalName = ""
	a.wpSessions["f1"].Sources = nil
	a.wpSessions["f1"].SelectedSource = ""
	a.wpSessions["f1"].SourceState = ""
	if got := a.watchPartyCardExtraHeight("f1"); got != 0 {
		t.Fatalf("для короткой сводки (<=3 строк) доп. высота должна быть 0, получено %.2f", got)
	}
}
