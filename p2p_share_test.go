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
	"sync/atomic"
	"testing"
	"time"
)

func shareTestHashes(payload []byte, chunkSize int) []string {
	hashes := make([]string, 0, (len(payload)+chunkSize-1)/chunkSize)
	for off := 0; off < len(payload); off += chunkSize {
		end := off + chunkSize
		if end > len(payload) {
			end = len(payload)
		}
		sum := sha256.Sum256(payload[off:end])
		hashes = append(hashes, hex.EncodeToString(sum[:]))
	}
	return hashes
}

func TestShareFileMetadataOnlyServesFromSource(t *testing.T) {
	chunkSize := fileChunkSizeDefault
	payload := make([]byte, chunkSize+123)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	hashes := shareTestHashes(payload, chunkSize)
	const id = "shared-source"
	const p2pToken = "share-p2p-token"

	meta := FileMeta{
		ID:          id,
		Name:        "movie.mp4",
		Size:        int64(len(payload)),
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
		ChannelID:   7,
		Sender:      "alice",
		P2POnly:     true,
	}
	var (
		shareCalls atomic.Int32
		gotReqMu   = make(chan shareFileRequest, 1)
	)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/share":
			shareCalls.Add(1)
			var req shareFileRequest
			if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&req); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			gotReqMu <- req
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(meta)
		case r.URL.Path == "/api/meta/"+id:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fileMetaResponse{
				FileMeta: meta,
				P2PToken: p2pToken,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(serverURL.Host)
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

	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "movie.mp4")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}

	var (
		progressCalls int
		lastDone      int64
		lastTotal     int64
	)
	gotMeta, err := p.ShareFile(context.Background(), src, 7, "alice", func(done, total int64) {
		progressCalls++
		lastDone = done
		lastTotal = total
	})
	if err != nil {
		t.Fatalf("ShareFile: %v", err)
	}
	if gotMeta == nil || gotMeta.ID != id || !gotMeta.P2POnly {
		t.Fatalf("некорректные метаданные после ShareFile: %+v", gotMeta)
	}
	if shareCalls.Load() != 1 {
		t.Fatalf("POST /api/share вызван %d раз, ожидался 1", shareCalls.Load())
	}
	req := <-gotReqMu
	if req.Name != "movie.mp4" || req.Size != int64(len(payload)) || req.ChunkSize != chunkSize ||
		req.ChannelID != 7 || req.Sender != "alice" {
		t.Fatalf("некорректное тело /api/share: %+v", req)
	}
	if len(req.ChunkHashes) != len(hashes) {
		t.Fatalf("хешей чанков %d, ожидалось %d", len(req.ChunkHashes), len(hashes))
	}
	for i := range hashes {
		if !strings.EqualFold(req.ChunkHashes[i], hashes[i]) {
			t.Fatalf("хеш чанка %d не совпал: got=%s want=%s", i, req.ChunkHashes[i], hashes[i])
		}
	}
	if progressCalls == 0 || lastDone != int64(len(payload)) || lastTotal != int64(len(payload)) {
		t.Fatalf("некорректный прогресс: calls=%d done=%d total=%d", progressCalls, lastDone, lastTotal)
	}
	if token := p.getP2PToken(id); token != p2pToken {
		t.Fatalf("P2PToken = %q, ожидался %q", token, p2pToken)
	}

	// В ./downloads не должно появиться копии файла — только JSON состояния.
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != id+".meta.json" {
			t.Fatalf("в папке загрузок лишний файл для P2P-раздачи: %s", entry.Name())
		}
	}
	if data, err := os.ReadFile(src); err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("исходный файл повреждён: err=%v", err)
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
		t.Fatal("P2P-раздача не отображается в Downloads()")
	}
	if !found.Complete || !found.P2POnly || !found.SharedSource || found.Path != src || found.DoneBytes != int64(len(payload)) {
		t.Fatalf("некорректное состояние раздачи: %+v", *found)
	}

	// Чанк отдаётся из исходного файла без копии.
	seedReq := httptest.NewRequest(http.MethodGet, "/p2p/chunk/"+id+"/1", nil)
	seedReq.Header.Set("X-Auth-Token", p2pToken)
	rec := httptest.NewRecorder()
	p.handleSeedChunk(rec, seedReq)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), payload[chunkSize:]) {
		t.Fatalf("handleSeedChunk: code=%d len=%d", rec.Code, rec.Body.Len())
	}

	ids := p.localIDs()
	hasID := false
	for _, got := range ids {
		if got == id {
			hasID = true
			break
		}
	}
	if !hasID {
		t.Fatalf("localIDs не содержит P2P-раздачу: %v", ids)
	}

	// Удаление из списка загрузок не удаляет исходный файл.
	if !p.RemoveDownload(id) {
		t.Fatal("RemoveDownload не нашёл P2P-раздачу")
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("RemoveDownload удалил исходный файл: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.dir, id+".meta.json")); !os.IsNotExist(err) {
		t.Fatalf("состояние P2P-раздачи не удалено: %v", err)
	}
}

func TestDownloadP2POnlyUsesPeersAndNeverWebSeed(t *testing.T) {
	payload := []byte("p2p-only-payload!")
	chunkSize := 8
	chunks := [][]byte{payload[:8], payload[8:16], payload[16:]}
	hashes := shareTestHashes(payload, chunkSize)
	const id = "p2p-only"
	meta := FileMeta{
		ID:          id,
		Name:        "p2p-only.bin",
		Size:        int64(len(payload)),
		ChunkSize:   chunkSize,
		ChunkHashes: hashes,
		P2POnly:     true,
	}

	seedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Auth-Token") != "seed-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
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
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/meta/"):
			n := metaCalls.Add(1)
			var seeds []string
			if n >= 2 {
				seeds = []string{seedAddr}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fileMetaResponse{
				FileMeta: meta,
				Seeds:    seeds,
				P2PToken: "seed-token",
			})
		case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
			chunkCalls.Add(1)
			http.Error(w, "webseed must not be used", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(serverURL.Host)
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
	if gotMeta == nil || !gotMeta.P2POnly {
		t.Fatalf("некорректные метаданные: %+v", gotMeta)
	}
	if chunkCalls.Load() != 0 {
		t.Fatalf("P2POnly-загрузка обратилась к /api/chunk %d раз", chunkCalls.Load())
	}
	if metaCalls.Load() < 2 {
		t.Fatalf("ожидалось ожидание появления сида с повторным /api/meta, вызовов: %d", metaCalls.Load())
	}
	data, err := os.ReadFile(p.dataPath(gotMeta))
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(data, payload) {
		t.Fatalf("скачанные данные = %q, ожидалось %q", data, payload)
	}
	if !p.IsComplete(id) {
		t.Fatal("P2POnly-файл не отмечен как скачанный")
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
		t.Fatal("загрузка не отображается в Downloads()")
	}
	if !found.Complete || !found.P2POnly || found.ServerChunks != 0 || found.PeerChunks != len(chunks) {
		t.Fatalf("некорректная статистика P2POnly-загрузки: %+v", *found)
	}
}

func TestDownloadP2POnlyWaitsForHostWithoutFatalError(t *testing.T) {
	payload := []byte("wait-host")
	hashes := shareTestHashes(payload, 4)
	const id = "p2p-only-wait"
	meta := FileMeta{
		ID:          id,
		Name:        "wait.bin",
		Size:        int64(len(payload)),
		ChunkSize:   4,
		ChunkHashes: hashes,
		P2POnly:     true,
	}
	var metaCalls atomic.Int32
	var chunkCalls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/meta/"):
			metaCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(fileMetaResponse{
				FileMeta: meta,
				P2PToken: "token",
			})
		case strings.HasPrefix(r.URL.Path, "/api/chunk/"):
			chunkCalls.Add(1)
			http.Error(w, "webseed must not be used", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	serverURL, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(serverURL.Host)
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

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = p.DownloadFile(ctx, id, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ожидалось ожидание хоста до таймаута контекста, получено: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond {
		t.Fatalf("загрузка завершилась слишком рано, не дождавшись хоста: %v", elapsed)
	}
	if chunkCalls.Load() != 0 {
		t.Fatalf("P2POnly-загрузка обратилась к /api/chunk %d раз", chunkCalls.Load())
	}
	if metaCalls.Load() < 2 {
		t.Fatalf("загрузка не продолжает опрашивать сидов: вызовов /api/meta %d", metaCalls.Load())
	}
}

func TestP2POnlyWatchPartyHelpers(t *testing.T) {
	const id = "wp-p2p"
	meta := FileMeta{
		ID:          id,
		Name:        "movie.mp4",
		Size:        100,
		ChunkSize:   10,
		ChunkHashes: make([]string, 10),
		P2POnly:     true,
	}
	p := &P2PManager{
		states: map[string]*localFileState{
			id: {
				Meta:     meta,
				Complete: false,
				chunkSet: map[int]bool{},
			},
		},
	}
	a := &App{p2p: p}
	if !a.isP2POnlyFile(id) {
		t.Fatal("isP2POnlyFile не распознал P2POnly в состоянии загрузки")
	}
	if a.localFileProgressPct(id) >= 100 {
		t.Fatalf("недокачанный P2POnly не должен считаться готовым: %d%%", a.localFileProgressPct(id))
	}

	aCard := &App{}
	aCard.updateFileCard("wp-card", func(st *fileCardRuntime) {
		m := meta
		m.ID = "wp-card"
		st.Meta = &m
	})
	if !aCard.isP2POnlyFile("wp-card") {
		t.Fatal("isP2POnlyFile не распознал P2POnly в карточке файла")
	}
	if aCard.isP2POnlyFile("regular-file") {
		t.Fatal("обычный файл ошибочно определён как P2POnly")
	}
}

func TestMPVControllerCloseReleasesStreamOnce(t *testing.T) {
	calls := 0
	ctrl := &MPVController{
		streamRelease: func() { calls++ },
	}
	ctrl.Close()
	ctrl.Close()
	if calls != 1 {
		t.Fatalf("streamRelease вызван %d раз, ожидался 1", calls)
	}
}

func TestStreamServerServesP2POnlySource(t *testing.T) {
	payload := []byte("0123456789abcdef")
	chunkSize := 4
	meta, _ := makeStreamTestMeta("p2p-stream", payload, chunkSize)
	meta.P2POnly = true

	p := newStreamTestManager(t)
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "original.mp4")
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	p.states[meta.ID] = &localFileState{
		Meta:       meta,
		Complete:   true,
		SourcePath: src,
		chunkSet:   map[int]bool{0: true, 1: true, 2: true, 3: true},
	}
	if _, err := os.Stat(p.dataPath(&meta)); !os.IsNotExist(err) {
		t.Fatalf("копия файла не должна существовать в downloads: %v", err)
	}

	streamURL, release, err := p.OpenStream(meta.ID, meta.Name)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer release()

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(streamURL)
	if err != nil {
		t.Fatalf("GET stream: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, payload) {
		t.Fatalf("поток вернул status=%d body=%q, ожидалось %q", resp.StatusCode, body, payload)
	}
}
