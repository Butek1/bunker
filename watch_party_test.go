package main

import (
	"bufio"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"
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
