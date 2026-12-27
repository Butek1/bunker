package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestProgressReaderThrottlesAndTracksAtomicBytes(t *testing.T) {
	const total = 1000
	var calls []int64
	pr := &progressReader{
		r:     bytes.NewReader(make([]byte, total)),
		total: total,
		onProgress: func(sent, gotTotal int64) {
			if gotTotal != total {
				t.Fatalf("ожидался total=%d, получен %d", total, gotTotal)
			}
			calls = append(calls, sent)
		},
	}
	buf := make([]byte, 20) // 2% файла
	if n, err := pr.Read(buf); n != 20 || err != nil {
		t.Fatalf("первое чтение: n=%d err=%v", n, err)
	}
	if len(calls) != 1 || calls[0] != 20 {
		t.Fatalf("ожидался первый колбэк на 20 байт, получено %v", calls)
	}
	if got := pr.sentBytes.Load(); got != 20 {
		t.Fatalf("sentBytes=%d, ожидалось 20", got)
	}

	// Следующее чтение происходит сразу же: <150 мс, колбэк должен быть подавлен.
	if n, err := pr.Read(buf); n != 20 || err != nil {
		t.Fatalf("второе чтение: n=%d err=%v", n, err)
	}
	if len(calls) != 1 {
		t.Fatalf("колбэк вызван чаще интервала троттлинга: %v", calls)
	}
	if got := pr.sentBytes.Load(); got != 40 {
		t.Fatalf("sentBytes=%d, ожидалось 40", got)
	}

	// Прошло больше 150 мс, но прирост меньше 1% (41 из 1000 = 4%): колбэк не нужен.
	pr.lastCall = time.Now().Add(-uploadProgressInterval - time.Millisecond)
	pr.lastPct = 4
	if n, err := pr.Read(buf[:1]); n != 1 || err != nil {
		t.Fatalf("чтение 1 байта: n=%d err=%v", n, err)
	}
	if len(calls) != 1 {
		t.Fatalf("колбэк при приросте меньше 1%%: %v", calls)
	}

	// 61 байт = 6%, интервал прошёл — колбэк должен сработать.
	if n, err := pr.Read(buf); n != 20 || err != nil {
		t.Fatalf("чтение 20 байт: n=%d err=%v", n, err)
	}
	if len(calls) != 2 || calls[1] != 61 {
		t.Fatalf("ожидался колбэк на 61 байт, получено %v", calls)
	}

	// Интервал прошёл, но 66 из 1000 всё ещё 6% — колбэк подавлен.
	pr.lastCall = time.Now().Add(-uploadProgressInterval - time.Millisecond)
	if n, err := pr.Read(buf[:5]); n != 5 || err != nil {
		t.Fatalf("чтение 5 байт: n=%d err=%v", n, err)
	}
	if len(calls) != 2 {
		t.Fatalf("колбэк при неизменном проценте: %v", calls)
	}

	// 71 байт = 7%, прирост 1% — колбэк срабатывает.
	if n, err := pr.Read(buf[:5]); n != 5 || err != nil {
		t.Fatalf("чтение 5 байт: n=%d err=%v", n, err)
	}
	if len(calls) != 3 || calls[2] != 71 {
		t.Fatalf("ожидался колбэк на 71 байт, получено %v", calls)
	}
	if got := pr.sentBytes.Load(); got != 71 {
		t.Fatalf("sentBytes=%d, ожидалось 71", got)
	}
}

func TestUploadFileCancel(t *testing.T) {
	payload := bytes.Repeat([]byte{0xAB}, 256*1024)
	path := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatalf("запись тестового файла: %v", err)
	}

	started := make(chan struct{})
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer ts.Close()

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("разбор URL сервера: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("разбор адреса сервера: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	p := &P2PManager{
		dir:        t.TempDir(),
		httpClient: ts.Client(),
		states:     map[string]*localFileState{},
	}
	p.SetServer(host, port, "secret-token")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, uploadErr := p.UploadFile(ctx, path, 1, "tester", nil)
		errCh <- uploadErr
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("загрузка не началась")
	}
	cancel()

	select {
	case uploadErr := <-errCh:
		if !errors.Is(uploadErr, context.Canceled) {
			t.Fatalf("ожидалась отмена контекста, получено: %v", uploadErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("загрузка не отменилась по контексту")
	}
}
