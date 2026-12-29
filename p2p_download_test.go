package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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
		id: "paused1", name: "paused.bin", paused: true,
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
