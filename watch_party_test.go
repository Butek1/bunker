package main

import (
	"bufio"
	"io"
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
