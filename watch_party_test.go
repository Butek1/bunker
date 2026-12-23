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
