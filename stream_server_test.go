package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func makeStreamTestMeta(id string, payload []byte, chunkSize int) (FileMeta, [][]byte) {
	var chunks [][]byte
	hashes := make([]string, 0, (len(payload)+chunkSize-1)/chunkSize)
	for off := 0; off < len(payload); off += chunkSize {
		end := off + chunkSize
		if end > len(payload) {
			end = len(payload)
		}
		ch := append([]byte(nil), payload[off:end]...)
		chunks = append(chunks, ch)
		sum := sha256.Sum256(ch)
		hashes = append(hashes, hex.EncodeToString(sum[:]))
	}
	meta := FileMeta{
		ID:          id,
		Name:        "movie.mp4",
		Size:        int64(len(payload)),
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
	}
	return meta, chunks
}

func newStreamTestManager(t *testing.T) *P2PManager {
	t.Helper()
	return &P2PManager{
		dir:        t.TempDir(),
		httpClient: &http.Client{},
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
	}
}

func TestStreamContentTypeAudio(t *testing.T) {
	cases := map[string]string{
		"song.mp3":   "audio/mpeg",
		"voice.ogg":  "audio/ogg",
		"track.flac": "audio/flac",
		"album.m4a":  "audio/mp4",
	}
	for name, want := range cases {
		if got := videoContentType(name); got != want {
			t.Errorf("videoContentType(%q) = %q, ожидалось %q", name, got, want)
		}
	}
}

func TestStreamServerServesRangeHeadAndStopsOnRelease(t *testing.T) {
	payload := []byte("0123456789abcdef") // 16 байт
	chunkSize := 4
	meta, _ := makeStreamTestMeta("stream-range", payload, chunkSize)
	p := newStreamTestManager(t)
	path := p.dataPath(&meta)
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	st := &localFileState{
		Meta:     meta,
		Chunks:   []int{0, 1, 2, 3},
		Complete: true,
		chunkSet: map[int]bool{0: true, 1: true, 2: true, 3: true},
	}
	p.states[meta.ID] = st

	streamURL, release, err := p.OpenStream(meta.ID, meta.Name)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if !strings.Contains(streamURL, "/stream/stream-range/movie.mp4") {
		t.Fatalf("неожиданный URL потока: %s", streamURL)
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(streamURL)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("полный ответ: status=%d body=%q", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "video/mp4") {
		t.Fatalf("Content-Type = %q, ожидался video/mp4", ct)
	}
	if ar := resp.Header.Get("Accept-Ranges"); ar != "bytes" {
		t.Fatalf("Accept-Ranges = %q", ar)
	}

	req, _ := http.NewRequest(http.MethodGet, streamURL, nil)
	req.Header.Set("Range", "bytes=4-7")
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("Range GET: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("Range status = %d, ожидался 206", resp.StatusCode)
	}
	if got := resp.Header.Get("Content-Range"); got != "bytes 4-7/16" {
		t.Fatalf("Content-Range = %q", got)
	}
	if !bytes.Equal(body, payload[4:8]) {
		t.Fatalf("Range body = %q, ожидалось %q", body, payload[4:8])
	}

	req, _ = http.NewRequest(http.MethodHead, streamURL, nil)
	resp, err = client.Do(req)
	if err != nil {
		t.Fatalf("HEAD stream: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength != int64(len(payload)) {
		t.Fatalf("HEAD: status=%d length=%d", resp.StatusCode, resp.ContentLength)
	}

	release()
	p.streamMu.Lock()
	still := p.streamSrv != nil
	p.streamMu.Unlock()
	if still {
		t.Fatal("после release потоковый сервер должен остановиться")
	}
	client.CloseIdleConnections()
	shortClient := &http.Client{Timeout: 500 * time.Millisecond, Transport: &http.Transport{DisableKeepAlives: true}}
	if _, err := shortClient.Get(streamURL); err == nil {
		t.Fatal("после release сервер не должен принимать подключения")
	}
}

func TestStreamServerWaitsForChunkAndPrioritizes(t *testing.T) {
	// 8 чанков по 4 байта: 4 воркера загрузки занимают чанки 0..3,
	// а запрос Range к последнему чанку должен получить приоритет над 4..6.
	payload := []byte("abcdefghijklmnopqrstuvwxyz012345") // 32 байта
	chunkSize := 4
	const id = "stream-prio"
	meta, chunks := makeStreamTestMeta(id, payload, chunkSize)

	gates := make([]chan struct{}, len(chunks))
	for i := range gates {
		gates[i] = make(chan struct{})
	}
	closedGates := make([]bool, len(chunks))
	var gatesMu sync.Mutex
	releaseGate := func(idx int) {
		gatesMu.Lock()
		defer gatesMu.Unlock()
		if !closedGates[idx] {
			closedGates[idx] = true
			close(gates[idx])
		}
	}

	var orderMu sync.Mutex
	var order []int
	requested := make(chan int, len(chunks)+4)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/meta/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fileMetaResponse{FileMeta: meta})
		case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
			idx, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/api/chunk/"+id+"/"))
			if err != nil || idx < 0 || idx >= len(chunks) {
				http.NotFound(w, r)
				return
			}
			orderMu.Lock()
			order = append(order, idx)
			orderMu.Unlock()
			select {
			case requested <- idx:
			default:
			}
			if idx != 7 {
				select {
				case <-gates[idx]:
				case <-r.Context().Done():
					return
				}
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(chunks[idx])
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	p := newStreamTestManager(t)
	p.httpClient = server.Client()
	p.SetServer(host, port, "secret-token")

	streamURL, release, err := p.OpenStream(id, meta.Name)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer release()

	downloadDone := make(chan error, 1)
	go func() {
		_, err := p.DownloadFile(context.Background(), id, nil)
		downloadDone <- err
	}()

	// Ждём, пока 4 воркера возьмут первые чанки и упрутся в сервер.
	deadline := time.After(5 * time.Second)
	seen := make(map[int]bool)
	for len(seen) < fileDownloadWorkers {
		select {
		case idx := <-requested:
			seen[idx] = true
		case <-deadline:
			t.Fatalf("загрузка не запросила первые чанки: %v", seen)
		}
	}

	// Range-запрос к последнему чанку (как moov в конце MP4).
	type rangeResult struct {
		status int
		body   []byte
		err    error
	}
	rangeDone := make(chan rangeResult, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodGet, streamURL, nil)
		req.Header.Set("Range", "bytes=28-31")
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			rangeDone <- rangeResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		rangeDone <- rangeResult{status: resp.StatusCode, body: body, err: err}
	}()

	// Ждём, пока обработчик потока пометит чанк 7 приоритетным.
	deadline = time.After(3 * time.Second)
	for {
		p.activeMu.Lock()
		job := p.jobs[id]
		prioritized := false
		if job != nil {
			job.priorityMu.Lock()
			_, prioritized = job.priority[7]
			job.priorityMu.Unlock()
		}
		p.activeMu.Unlock()
		if prioritized {
			break
		}
		select {
		case <-deadline:
			t.Fatal("чанк 7 не получил приоритет")
		case <-time.After(5 * time.Millisecond):
		}
	}

	// Освобождаем один из уже начатых чанков, чтобы воркер взял следующий.
	first := -1
	for idx := range seen {
		if idx >= 0 && idx < fileDownloadWorkers {
			first = idx
			break
		}
	}
	if first < 0 {
		t.Fatalf("не найден начатый чанк: %v", seen)
	}
	releaseGate(first)

	var res rangeResult
	select {
	case res = <-rangeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Range-запрос не дождался последнего чанка")
	}
	if res.err != nil {
		t.Fatalf("Range-запрос: %v", res.err)
	}
	if res.status != http.StatusPartialContent || !bytes.Equal(res.body, chunks[7]) {
		t.Fatalf("Range ответ: status=%d body=%q, ожидалось 206 и %q", res.status, res.body, chunks[7])
	}

	orderMu.Lock()
	posFirst7, posFirst4 := -1, -1
	for i, idx := range order {
		if idx == 7 && posFirst7 < 0 {
			posFirst7 = i
		}
		if idx >= 4 && idx <= 6 && posFirst4 < 0 {
			posFirst4 = i
		}
	}
	orderSnap := append([]int(nil), order...)
	orderMu.Unlock()
	if posFirst7 < 0 || (posFirst4 >= 0 && posFirst7 > posFirst4) {
		t.Fatalf("приоритетный чанк 7 должен запрашиваться раньше 4..6: порядок %v", orderSnap)
	}

	// Освобождаем остальные чанки и дожидаемся завершения загрузки.
	for i := range gates {
		releaseGate(i)
	}
	select {
	case err := <-downloadDone:
		if err != nil {
			t.Fatalf("DownloadFile: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("загрузка не завершилась")
	}

	// Потоковый сервер не должен дублировать запросы чанков.
	orderMu.Lock()
	counts := make(map[int]int)
	for _, idx := range order {
		counts[idx]++
	}
	orderMu.Unlock()
	for idx, n := range counts {
		if n != 1 {
			t.Fatalf("чанк %d запрошен %d раз, ожидался 1 (порядок %v)", idx, n, orderSnap)
		}
	}
	downloaded, err := os.ReadFile(filepath.Join(p.dir, id+"_"+safeLocalName(meta.Name)))
	if err != nil {
		t.Fatalf("read downloaded: %v", err)
	}
	if !bytes.Equal(downloaded, payload) {
		t.Fatalf("скачанный файл повреждён: %q", downloaded)
	}
}
