package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anacrolix/torrent"
	"golang.org/x/time/rate"
)

type stubTorrentReader struct {
	torrent.Reader
	data []byte
	pos  int64
}

func (r *stubTorrentReader) Read(p []byte) (int, error) {
	if r.pos >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += int64(n)
	return n, nil
}

func (r *stubTorrentReader) Seek(offset int64, whence int) (int64, error) {
	var pos int64
	switch whence {
	case io.SeekStart:
		pos = offset
	case io.SeekCurrent:
		pos = r.pos + offset
	case io.SeekEnd:
		pos = int64(len(r.data)) + offset
	default:
		return 0, io.ErrUnexpectedEOF
	}
	if pos < 0 {
		pos = 0
	}
	r.pos = pos
	return pos, nil
}

func TestStreamReadSeekerTracksPositionAndSeek(t *testing.T) {
	data := []byte("0123456789abcdef")
	s := &torrentSession{}
	stub := &stubTorrentReader{data: data}
	rs := &streamReadSeeker{s: s, r: stub}

	buf := make([]byte, 4)
	if n, err := rs.Read(buf); err != nil || n != 4 || string(buf) != "0123" {
		t.Fatalf("первое чтение: n=%d err=%v data=%q", n, err, buf)
	}
	s.mu.Lock()
	got := s.readAt
	s.mu.Unlock()
	if got != 4 {
		t.Fatalf("readAt после чтения = %d, ожидалось 4", got)
	}

	if pos, err := rs.Seek(10, io.SeekStart); err != nil || pos != 10 {
		t.Fatalf("SeekStart: pos=%d err=%v", pos, err)
	}
	s.mu.Lock()
	got = s.readAt
	s.mu.Unlock()
	if got != 10 {
		t.Fatalf("readAt после Seek = %d, ожидалось 10", got)
	}
	if n, err := rs.Read(buf); err != nil || n != 4 || string(buf) != "abcd" {
		t.Fatalf("чтение после Seek: n=%d err=%v data=%q", n, err, buf)
	}
}

func TestServeTorrentHTTPRangeAndHead(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789"), 100)
	content := bytes.NewReader(data)

	req := httptest.NewRequest(http.MethodGet, "/t/key", nil)
	req.Header.Set("Range", "bytes=10-19")
	rec := httptest.NewRecorder()
	serveTorrentHTTP(rec, req, "movie.mp4", content)
	resp := rec.Result()
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read range response: %v", err)
	}
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range: status=%d body=%q", resp.StatusCode, body)
	}
	if string(body) != string(data[10:20]) {
		t.Fatalf("Range: body=%q, ожидалось %q", body, data[10:20])
	}
	if got := resp.Header.Get("Content-Range"); got != "bytes 10-19/1000" {
		t.Fatalf("Content-Range=%q", got)
	}
	if got := resp.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges=%q", got)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "video/mp4") && ct != "" {
		t.Fatalf("неожиданный Content-Type: %q", ct)
	}

	headReq := httptest.NewRequest(http.MethodHead, "/t/key", nil)
	headRec := httptest.NewRecorder()
	serveTorrentHTTP(headRec, headReq, "movie.mp4", bytes.NewReader(data))
	if headRec.Code != http.StatusOK {
		t.Fatalf("HEAD status=%d", headRec.Code)
	}
	if headRec.Body.Len() != 0 {
		t.Fatalf("HEAD не должен возвращать тело, получено %d байт", headRec.Body.Len())
	}
	if got := headRec.Header().Get("Content-Length"); got != "1000" {
		t.Fatalf("HEAD Content-Length=%q", got)
	}
}

func TestTorrentManagerLifecycleAndLimits(t *testing.T) {
	m := NewTorrentManager(t.TempDir())
	if m == nil {
		t.Fatal("NewTorrentManager вернул nil")
	}
	if got := torrentRateLimit(0); got != rate.Inf {
		t.Fatalf("0 КБ/с должно быть без ограничения, получено %v", got)
	}
	if got := torrentRateLimit(128); got != rate.Limit(128*1024) {
		t.Fatalf("128 КБ/с -> %v", got)
	}
	m.SetDownloadLimitKBps(-5)
	if m.limitKBps != 0 {
		t.Fatalf("отрицательный лимит должен стать 0, получено %d", m.limitKBps)
	}
	m.SetDownloadLimitKBps(256)
	if m.limitKBps != 256 {
		t.Fatalf("лимит должен сохраниться, получено %d", m.limitKBps)
	}
	if _, err := m.Open(t.Context(), "k", WatchPartySourceInfo{Kind: "direct", URL: "https://example.com/a.mp4"}, nil); err == nil {
		t.Fatal("Open должен отклонять неподдерживаемый тип источника")
	}
	if m.client != nil {
		t.Fatal("неудачный Open не должен запускать торрент-клиент")
	}
	m.Close()
	if _, err := m.Open(t.Context(), "k", WatchPartySourceInfo{Kind: "magnet", URL: "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567"}, nil); err == nil {
		t.Fatal("Open после Close должен возвращать ошибку")
	}
	// Повторный Close безопасен.
	m.Close()
}

func TestWatchPartyTorrentKeysUniqueByGeneration(t *testing.T) {
	a := watchPartyTorrentKey("f1", "torrent:src1", 1)
	b := watchPartyTorrentKey("f1", "torrent:src1", 2)
	if a == b {
		t.Fatalf("ключи разных поколений совпали: %q", a)
	}
	if !strings.HasPrefix(a, watchPartyTorrentKeyPrefix("f1")) {
		t.Fatalf("ключ %q не имеет префикса файла %q", a, watchPartyTorrentKeyPrefix("f1"))
	}
}
