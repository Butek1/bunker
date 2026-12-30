package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	"sync/atomic"
	"testing"
	"time"
)

func TestBandwidthLimiter(t *testing.T) {
	var l bandwidthLimiter
	// 0 — без ограничений и без задержек.
	start := time.Now()
	if err := l.WaitContext(context.Background(), 4<<20); err != nil {
		t.Fatalf("WaitContext без лимита: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("без лимита ожидание слишком долгое: %v", elapsed)
	}

	// 200 КБ/с, 40 КБ => ~0.2 с.
	l.SetLimitKBps(200)
	if got := l.LimitKBps(); got != 200 {
		t.Fatalf("LimitKBps=%d, ожидалось 200", got)
	}
	start = time.Now()
	if err := l.WaitContext(context.Background(), 40*1024); err != nil {
		t.Fatalf("WaitContext с лимитом: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 120*time.Millisecond {
		t.Fatalf("лимит не применяется: прошло %v", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("слишком долгое ожидание лимитера: %v", elapsed)
	}

	// Отмена контекста во время ожидания.
	l.SetLimitKBps(10)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	start = time.Now()
	err := l.WaitContext(ctx, 100*1024)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ожидалась отмена по контексту, получено: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("отмена задерживается: %v", time.Since(start))
	}

	// Сброс лимита возвращает мгновенную работу.
	l.SetLimitKBps(0)
	start = time.Now()
	if err := l.WaitContext(context.Background(), 4<<20); err != nil {
		t.Fatalf("WaitContext после сброса: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("после сброса лимита ожидание слишком долгое: %v", elapsed)
	}
}

func TestDownloadFileContinuesFromPeersAfterServer404(t *testing.T) {
	payload := []byte("hello world!") // 12 байт
	chunkSize := 8
	chunks := [][]byte{payload[:8], payload[8:]}
	hashes := make([]string, len(chunks))
	for i, ch := range chunks {
		sum := sha256.Sum256(ch)
		hashes[i] = hex.EncodeToString(sum[:])
	}
	const id = "file404"

	seedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := "/p2p/chunk/" + id + "/"
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, prefix))
		if err != nil || idx < 0 || idx >= len(chunks) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(chunks[idx])
	}))
	defer seedSrv.Close()
	seedAddr := strings.TrimPrefix(seedSrv.URL, "http://")

	var metaCalls atomic.Int32
	var chunkCalls atomic.Int32
	meta := FileMeta{
		ID:          id,
		Name:        "file404.bin",
		Size:        int64(len(payload)),
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/meta/"):
			n := metaCalls.Add(1)
			var seeds []string
			if n >= 2 {
				seeds = []string{seedAddr}
			}
			resp := fileMetaResponse{FileMeta: meta, Seeds: seeds, P2PToken: "seed-token"}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
			chunkCalls.Add(1)
			http.NotFound(w, r)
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

	p := &P2PManager{
		dir:        t.TempDir(),
		httpClient: server.Client(),
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
	}
	p.SetServer(host, port, "secret-token")

	oldInterval := peerWaitRetryInterval
	peerWaitRetryInterval = 10 * time.Millisecond
	defer func() { peerWaitRetryInterval = oldInterval }()

	gotMeta, err := p.DownloadFile(context.Background(), id, nil)
	if err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	if gotMeta == nil || gotMeta.ID != id {
		t.Fatalf("неверные метаданные: %+v", gotMeta)
	}
	data, err := os.ReadFile(p.dataPath(gotMeta))
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if string(data) != string(payload) {
		t.Fatalf("содержимое файла = %q, ожидалось %q", data, payload)
	}
	if chunkCalls.Load() == 0 {
		t.Fatal("клиент ни разу не обратился к /api/chunk сервера")
	}
	if metaCalls.Load() < 2 {
		t.Fatalf("ожидалось обновление /api/meta после 404, вызовов: %d", metaCalls.Load())
	}
	if !p.IsComplete(id) {
		t.Fatal("файл не помечен завершённым")
	}

	var found *DownloadInfo
	for _, d := range p.Downloads() {
		if d.ID == id {
			cp := d
			found = &cp
			break
		}
	}
	if found == nil {
		t.Fatal("загрузка отсутствует в Downloads()")
	}
	if !found.Complete || found.Active {
		t.Fatalf("ожидалась завершённая загрузка: %+v", *found)
	}
	if found.ServerChunks != 0 || found.PeerChunks != len(chunks) {
		t.Fatalf("неверная статистика источников: сервер=%d, P2P=%d, ожидалось 0 и %d",
			found.ServerChunks, found.PeerChunks, len(chunks))
	}
}

func TestDownloadFileCountsServerAndPeerChunks(t *testing.T) {
	payload := []byte("server-and-peer!")
	chunkSize := 8
	chunks := [][]byte{payload[:8], payload[8:]}
	hashes := make([]string, len(chunks))
	for i, ch := range chunks {
		sum := sha256.Sum256(ch)
		hashes[i] = hex.EncodeToString(sum[:])
	}
	const id = "filemixed"

	// Сид отдаёт только чанк 1; чанк 0 приходит с FileServer.
	seedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := "/p2p/chunk/" + id + "/"
		if !strings.HasPrefix(r.URL.Path, prefix) || strings.TrimPrefix(r.URL.Path, prefix) != "1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(chunks[1])
	}))
	defer seedSrv.Close()
	seedAddr := strings.TrimPrefix(seedSrv.URL, "http://")

	meta := FileMeta{
		ID:          id,
		Name:        "filemixed.bin",
		Size:        int64(len(payload)),
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/meta/"):
			resp := fileMetaResponse{FileMeta: meta, Seeds: []string{seedAddr}, P2PToken: "seed-token"}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
		case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
			idx, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/api/chunk/"+id+"/"))
			if err != nil || idx < 0 || idx >= len(chunks) {
				http.NotFound(w, r)
				return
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

	dir := t.TempDir()
	p := &P2PManager{
		dir:        dir,
		httpClient: server.Client(),
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
	}
	p.SetServer(host, port, "secret-token")

	if _, err := p.DownloadFile(context.Background(), id, nil); err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}

	var found *DownloadInfo
	for _, d := range p.Downloads() {
		if d.ID == id {
			cp := d
			found = &cp
			break
		}
	}
	if found == nil {
		t.Fatal("загрузка отсутствует в Downloads()")
	}
	if found.ServerChunks != 1 || found.PeerChunks != 1 {
		t.Fatalf("неверная статистика источников: сервер=%d, P2P=%d, ожидалось 1 и 1",
			found.ServerChunks, found.PeerChunks)
	}

	// Счётчики должны сохраняться и после перезагрузки состояния с диска.
	reloaded := &P2PManager{dir: dir, states: make(map[string]*localFileState)}
	reloaded.loadStates()
	var persisted *DownloadInfo
	for _, d := range reloaded.Downloads() {
		if d.ID == id {
			cp := d
			persisted = &cp
			break
		}
	}
	if persisted == nil || persisted.ServerChunks != 1 || persisted.PeerChunks != 1 {
		t.Fatalf("счётчики не сохранились: %+v", persisted)
	}
}

func TestDownloadChunkURLAllowsSlowSteadyTransfer(t *testing.T) {
	payload := bytes.Repeat([]byte("a"), 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for off := 0; off < len(payload); off += 8 {
			_, _ = w.Write(payload[off : off+8])
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(15 * time.Millisecond)
		}
	}))
	defer srv.Close()

	p := &P2PManager{httpClient: srv.Client()}
	// Общая передача (~120 мс) дольше таймаута простоя (50 мс), но данные
	// приходят постоянно, поэтому запрос должен завершиться успешно.
	data, err := p.downloadChunkURL(context.Background(), srv.URL, "token", int64(len(payload)), "", 50*time.Millisecond)
	if err != nil {
		t.Fatalf("downloadChunkURL: %v", err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("получены неверные данные чанка")
	}
}

func TestDownloadChunkURLStallTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "64")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, 8))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer func() {
		close(release)
		srv.Close()
	}()

	p := &P2PManager{httpClient: srv.Client()}
	start := time.Now()
	_, err := p.downloadChunkURL(context.Background(), srv.URL, "token", 64, "", 60*time.Millisecond)
	if !errors.Is(err, errChunkStalled) {
		t.Fatalf("ожидалась ошибка таймаута простоя, получено: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("таймаут простоя сработал слишком поздно: %v", elapsed)
	}
}

func TestDownloadsListPauseAndRemove(t *testing.T) {
	dir := t.TempDir()
	makeState := func(id, name string, size int64, chunks []int, complete bool) *localFileState {
		meta := FileMeta{
			ID:          id,
			Name:        name,
			Size:        size,
			ChunkSize:   50,
			ChunkHashes: []string{"h1", "h2"},
		}
		st := &localFileState{Meta: meta, Chunks: append([]int(nil), chunks...), Complete: complete}
		st.chunkSet = make(map[int]bool, len(chunks))
		for _, idx := range chunks {
			st.chunkSet[idx] = true
		}
		return st
	}
	pathOf := func(id, name string) string {
		return filepath.Join(dir, id+"_"+safeLocalName(name))
	}

	p := &P2PManager{
		dir:        dir,
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
	}
	// Активная загрузка.
	p.states["active1"] = makeState("active1", "active.bin", 100, []int{0}, false)
	p.jobs["active1"] = &downloadJob{
		id: "active1", name: "active.bin", active: true,
		progress: 0.5, doneBytes: 50, total: 100, speedMBps: 1.5, seeds: 2,
		done: make(chan struct{}),
	}
	// Ожидание пиров.
	p.states["wait1"] = makeState("wait1", "wait.bin", 100, nil, false)
	p.jobs["wait1"] = &downloadJob{
		id: "wait1", name: "wait.bin", active: true, waitingPeers: true,
		serverUnavailable: true, progress: 0.25, doneBytes: 25, total: 100, seeds: 0,
		done: make(chan struct{}),
	}
	// Приостановленная загрузка.
	p.states["paused1"] = makeState("paused1", "paused.bin", 100, []int{0}, false)
	p.jobs["paused1"] = &downloadJob{
		id: "paused1", name: "paused.bin", userPaused: true,
		progress: 0.5, doneBytes: 50, total: 100,
		done: make(chan struct{}),
	}
	// Завершённая загрузка (файл на диске).
	completeState := makeState("done1", "done.bin", 100, []int{0, 1}, true)
	p.states["done1"] = completeState
	if err := os.WriteFile(pathOf("done1", "done.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatalf("write complete file: %v", err)
	}
	// Незавершённая локальная загрузка без активной задачи (после перезапуска).
	if err := os.WriteFile(pathOf("partial1", "partial.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatalf("write partial file: %v", err)
	}
	p.states["partial1"] = makeState("partial1", "partial.bin", 100, []int{0}, false)

	list := p.Downloads()
	byID := make(map[string]DownloadInfo, len(list))
	for _, d := range list {
		byID[d.ID] = d
	}
	if len(list) != 5 {
		t.Fatalf("ожидалось 5 загрузок, получено %d: %+v", len(list), list)
	}
	if d := byID["active1"]; !d.Active || d.Paused || d.Seeds != 2 || d.SpeedMBps != 1.5 {
		t.Fatalf("активная загрузка: %+v", d)
	}
	if d := byID["wait1"]; !d.WaitingPeers || !d.ServerUnavailable || !d.Active {
		t.Fatalf("ожидание пиров: %+v", d)
	}
	if d := byID["paused1"]; !d.Paused || d.Active {
		t.Fatalf("пауза: %+v", d)
	}
	if d := byID["partial1"]; !d.Paused {
		t.Fatalf("незавершённая загрузка после перезапуска должна быть на паузе: %+v", d)
	}
	if d := byID["done1"]; !d.Complete || d.Progress != 1 || d.Active || d.Paused {
		t.Fatalf("завершённая загрузка: %+v", d)
	}
	if p.ActiveDownloadsCount() != 2 {
		t.Fatalf("ActiveDownloadsCount=%d, ожидалось 2", p.ActiveDownloadsCount())
	}

	// Пауза активной загрузки.
	if !p.PauseDownload("active1") {
		t.Fatal("PauseDownload вернул false")
	}
	for _, d := range p.Downloads() {
		if d.ID == "active1" && (!d.Paused || d.Active) {
			t.Fatalf("после паузы: %+v", d)
		}
	}

	// Удаление незавершённой загрузки удаляет частичный файл и состояние.
	partialPath := pathOf("partial1", "partial.bin")
	if err := os.WriteFile(p.statePath("partial1"), []byte("state"), 0o644); err != nil {
		t.Fatalf("write partial state: %v", err)
	}
	if !p.RemoveDownload("partial1") {
		t.Fatal("RemoveDownload(partial1) вернул false")
	}
	if _, err := os.Stat(partialPath); !os.IsNotExist(err) {
		t.Fatalf("частичный файл не удалён: %v", err)
	}
	if _, err := os.Stat(p.statePath("partial1")); !os.IsNotExist(err) {
		t.Fatalf("состояние частичной загрузки не удалено: %v", err)
	}
	for _, d := range p.Downloads() {
		if d.ID == "partial1" {
			t.Fatal("partial1 остался в списке после удаления")
		}
	}

	// Удаление завершённой загрузки из списка не удаляет готовый файл.
	donePath := pathOf("done1", "done.bin")
	if !p.RemoveDownload("done1") {
		t.Fatal("RemoveDownload(done1) вернул false")
	}
	if _, err := os.Stat(donePath); err != nil {
		t.Fatalf("готовый файл должен остаться на диске: %v", err)
	}
	for _, d := range p.Downloads() {
		if d.ID == "done1" {
			t.Fatal("done1 остался в списке после удаления")
		}
	}
}

func TestResumeActiveDownloadsRespectsUserPause(t *testing.T) {
	const (
		resumeID  = "resume-auto"
		pausedID  = "paused-manual"
		chunkSize = 8
	)
	payloads := map[string][]byte{
		resumeID: []byte("0123456789abcdef"),
		pausedID: []byte("ABCDEFGHIJKLMNOP"),
	}
	metas := make(map[string]FileMeta, len(payloads))
	chunks := make(map[string][][]byte, len(payloads))
	for id, payload := range payloads {
		ch0 := payload[:chunkSize]
		ch1 := payload[chunkSize:]
		sum0 := sha256.Sum256(ch0)
		sum1 := sha256.Sum256(ch1)
		metas[id] = FileMeta{
			ID:          id,
			Name:        id + ".bin",
			Size:        int64(len(payload)),
			ChunkSize:   chunkSize,
			ChunkHashes: []string{hex.EncodeToString(sum0[:]), hex.EncodeToString(sum1[:])},
		}
		chunks[id] = [][]byte{ch0, ch1}
	}
	var resumeChunk0, resumeChunk1, pausedRequests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/meta/") {
			id := strings.TrimPrefix(r.URL.Path, "/api/meta/")
			meta, ok := metas[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fileMetaResponse{FileMeta: meta, P2PToken: "seed-token"})
			return
		}
		const chunkPrefix = "/api/chunk/"
		if strings.HasPrefix(r.URL.Path, chunkPrefix) {
			parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, chunkPrefix), "/", 2)
			if len(parts) == 2 {
				id := parts[0]
				idx, err := strconv.Atoi(parts[1])
				if err == nil && idx >= 0 && idx < len(chunks[id]) {
					switch {
					case id == resumeID && idx == 0:
						resumeChunk0.Add(1)
					case id == resumeID && idx == 1:
						resumeChunk1.Add(1)
					case id == pausedID:
						pausedRequests.Add(1)
					}
					w.Header().Set("Content-Type", "application/octet-stream")
					_, _ = w.Write(chunks[id][idx])
					return
				}
			}
		}
		http.NotFound(w, r)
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

	dir := t.TempDir()
	p := &P2PManager{
		dir:        dir,
		httpClient: server.Client(),
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
	}
	p.SetServer(host, port, "secret-token")

	for id, userPaused := range map[string]bool{resumeID: false, pausedID: true} {
		meta := metas[id]
		data := make([]byte, meta.Size)
		copy(data, chunks[id][0]) // чанк 0 уже скачан, чанк 1 отсутствует
		if err := os.WriteFile(p.dataPath(&meta), data, 0o644); err != nil {
			t.Fatalf("write partial file: %v", err)
		}
		st := &localFileState{
			Meta:       meta,
			Chunks:     []int{0},
			Requested:  true,
			UserPaused: userPaused,
		}
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatalf("marshal state: %v", err)
		}
		if err := os.WriteFile(p.statePath(id), raw, 0o644); err != nil {
			t.Fatalf("write state: %v", err)
		}
	}
	p.loadStates()
	p.jobs[pausedID] = &downloadJob{id: pausedID, userPaused: true, done: make(chan struct{})}

	if resumed := p.ResumeActiveDownloads(); resumed != 1 {
		t.Fatalf("ResumeActiveDownloads=%d, ожидалось 1", resumed)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !p.IsComplete(resumeID) {
		if time.Now().After(deadline) {
			t.Fatal("загрузка без ручной паузы не возобновилась")
		}
		time.Sleep(10 * time.Millisecond)
	}
	resumeMeta := metas[resumeID]
	got, err := os.ReadFile(p.dataPath(&resumeMeta))
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(got, payloads[resumeID]) {
		t.Fatalf("содержимое файла = %q, ожидалось %q", got, payloads[resumeID])
	}
	if resumeChunk0.Load() != 0 {
		t.Fatalf("уже скачанный чанк 0 запрошен повторно (%d раз)", resumeChunk0.Load())
	}
	if resumeChunk1.Load() == 0 {
		t.Fatal("недостающий чанк 1 не был скачан")
	}
	if p.IsComplete(pausedID) || pausedRequests.Load() != 0 {
		t.Fatalf("загрузка с ручной паузой была возобновлена (запросов: %d)", pausedRequests.Load())
	}
	p.stateMu.Lock()
	pausedState := p.states[pausedID]
	pausedKept := pausedState != nil && pausedState.UserPaused
	p.stateMu.Unlock()
	if !pausedKept {
		t.Fatal("флаг ручной паузы не сохранился в состоянии")
	}
}

func TestDownloadFileWaitsForNetworkAndResumes(t *testing.T) {
	const (
		id        = "net-wait"
		chunkSize = 8
	)
	payload := []byte("network-recovery")
	chunks := [][]byte{payload[:chunkSize], payload[chunkSize:]}
	hashes := make([]string, len(chunks))
	for i, ch := range chunks {
		sum := sha256.Sum256(ch)
		hashes[i] = hex.EncodeToString(sum[:])
	}
	meta := FileMeta{
		ID:          id,
		Name:        "network.bin",
		Size:        int64(len(payload)),
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
	}
	var chunkRequests [2]atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/meta/"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fileMetaResponse{FileMeta: meta})
		case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
			rest := strings.TrimPrefix(r.URL.Path, "/api/chunk/"+id+"/")
			idx, err := strconv.Atoi(rest)
			if err != nil || idx < 0 || idx >= len(chunks) {
				http.NotFound(w, r)
				return
			}
			if chunkRequests[idx].Add(1) == 1 {
				http.Error(w, "temporary unavailable", http.StatusServiceUnavailable)
				return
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

	p := &P2PManager{
		dir:        t.TempDir(),
		httpClient: server.Client(),
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
	}
	p.SetServer(host, port, "secret-token")

	errCh := make(chan error, 1)
	go func() {
		_, err := p.DownloadFile(context.Background(), id, nil)
		errCh <- err
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		waiting := false
		for _, d := range p.Downloads() {
			if d.ID == id {
				waiting = d.WaitingNetwork && !d.Active && !d.Paused
				break
			}
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("загрузка не перешла в ожидание сети после ошибки 503")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if resumed := p.ResumeActiveDownloads(); resumed < 1 {
		t.Fatalf("ResumeActiveDownloads не возобновил ожидающую загрузку: %d", resumed)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("DownloadFile: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("загрузка не возобновилась после сигнала восстановления сети")
	}
	got, err := os.ReadFile(p.dataPath(&meta))
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("содержимое файла = %q, ожидалось %q", got, payload)
	}
	if !p.IsComplete(id) {
		t.Fatal("файл не помечен завершённым после возобновления")
	}
	if chunkRequests[0].Load() < 2 || chunkRequests[1].Load() < 2 {
		t.Fatalf("ожидались повторные запросы чанков после 503: %d и %d",
			chunkRequests[0].Load(), chunkRequests[1].Load())
	}
}

func TestUploadFileNetworkErrorWrapsUnavailable(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split host: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	p := &P2PManager{
		dir:        t.TempDir(),
		httpClient: ts.Client(),
		states:     make(map[string]*localFileState),
	}
	p.SetServer(host, port, "secret-token")
	ts.Close()

	path := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatalf("write upload file: %v", err)
	}
	_, err = p.UploadFile(context.Background(), path, 1, "tester", nil)
	if err == nil {
		t.Fatal("ожидалась сетевая ошибка UploadFile")
	}
	if !errors.Is(err, ErrNetworkUnavailable) {
		t.Fatalf("ожидалась ErrNetworkUnavailable, получено: %v", err)
	}
}

func TestFetchChunkUsesLoopbackForAdvertisedSeed(t *testing.T) {
	payload := []byte("loopback-peer-data")
	sum := sha256.Sum256(payload)
	meta := &FileMeta{
		ID:          "loop1",
		Name:        "loop.bin",
		Size:        int64(len(payload)),
		ChunkSize:   len(payload),
		ChunkHashes: []string{hex.EncodeToString(sum[:])},
	}
	seedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/p2p/chunk/loop1/0" && r.Header.Get("X-Auth-Token") == "p2p-token" {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	defer seedSrv.Close()

	u, err := url.Parse(seedSrv.URL)
	if err != nil {
		t.Fatalf("parse seed url: %v", err)
	}
	_, port, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split seed host: %v", err)
	}
	// Такой адрес вернул бы FileServer для сида за тем же NAT/на том же ПК.
	advertised := "203.0.113.10:" + port

	p := &P2PManager{httpClient: seedSrv.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	data, fromPeer, err := p.fetchChunkWithSource(ctx, "", "", "p2p-token", meta, []string{advertised}, 0, nil, false)
	if err != nil {
		t.Fatalf("fetchChunkWithSource: %v", err)
	}
	if !fromPeer {
		t.Fatal("чанк должен быть получен от P2P-сида")
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("чанк = %q, ожидалось %q", data, payload)
	}
}

func TestDownloadFileRefreshesSeedCount(t *testing.T) {
	oldInterval := downloadSeedsRefreshInterval
	downloadSeedsRefreshInterval = 20 * time.Millisecond
	defer func() { downloadSeedsRefreshInterval = oldInterval }()

	const (
		id        = "seed-refresh"
		chunkSize = 8
	)
	payload := []byte("refresh-seeds!!!")
	chunks := [][]byte{payload[:chunkSize], payload[chunkSize:]}
	hashes := make([]string, len(chunks))
	for i, ch := range chunks {
		sum := sha256.Sum256(ch)
		hashes[i] = hex.EncodeToString(sum[:])
	}
	meta := FileMeta{
		ID:          id,
		Name:        "seeds.bin",
		Size:        int64(len(payload)),
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
	}
	var metaCalls atomic.Int32
	var seedsReady sync.Once
	ready := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/meta/"):
			n := metaCalls.Add(1)
			var seeds []string
			if n >= 2 {
				seeds = []string{"198.51.100.1:1111", "198.51.100.2:2222"}
				seedsReady.Do(func() { close(ready) })
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fileMetaResponse{FileMeta: meta, Seeds: seeds, P2PToken: "p2p-token"})
		case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
			select {
			case <-ready:
			case <-time.After(2 * time.Second):
			}
			idx, _ := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			if idx < 0 || idx >= len(chunks) {
				http.NotFound(w, r)
				return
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

	p := &P2PManager{
		dir:        t.TempDir(),
		httpClient: server.Client(),
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
	}
	p.SetServer(host, port, "secret-token")
	if _, err := p.DownloadFile(context.Background(), id, nil); err != nil {
		t.Fatalf("DownloadFile: %v", err)
	}
	if metaCalls.Load() < 2 {
		t.Fatalf("список сидов не обновлялся во время загрузки (запросов meta: %d)", metaCalls.Load())
	}
	p.activeMu.Lock()
	job := p.jobs[id]
	seeds := 0
	if job != nil {
		seeds = job.seeds
	}
	p.activeMu.Unlock()
	if seeds != 2 {
		t.Fatalf("число сидов в задаче = %d, ожидалось 2", seeds)
	}
}

func TestUploadFileStoresP2PTokenImmediately(t *testing.T) {
	payload := []byte("upload-body")
	sum := sha256.Sum256(payload)
	meta := FileMeta{
		ID:          "upload-token",
		Name:        "upload.bin",
		Size:        int64(len(payload)),
		ChunkSize:   fileChunkSizeDefault,
		ChunkHashes: []string{hex.EncodeToString(sum[:])},
		ChannelID:   1,
		Sender:      "tester",
	}
	var metaCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/upload":
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(meta)
		case strings.HasPrefix(r.URL.Path, "/api/meta/"):
			metaCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fileMetaResponse{FileMeta: meta, P2PToken: "derived-p2p-token"})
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

	dir := t.TempDir()
	p := &P2PManager{
		dir:        dir,
		httpClient: server.Client(),
		states:     make(map[string]*localFileState),
		stateDirty: make(map[string]bool),
		active:     make(map[string]bool),
		jobs:       make(map[string]*downloadJob),
	}
	p.SetServer(host, port, "secret-token")
	src := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatalf("write upload file: %v", err)
	}
	gotMeta, err := p.UploadFile(context.Background(), src, 1, "tester", nil)
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	if gotMeta == nil || gotMeta.ID != meta.ID {
		t.Fatalf("UploadFile вернул %+v", gotMeta)
	}
	if metaCalls.Load() == 0 {
		t.Fatal("после upload не запрошены метаданные для P2PToken")
	}
	if token := p.getP2PToken(meta.ID); token != "derived-p2p-token" {
		t.Fatalf("P2PToken = %q, ожидалось derived-p2p-token", token)
	}
}
