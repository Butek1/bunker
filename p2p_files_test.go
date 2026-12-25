package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestSeedServerAcceptsP2PToken(t *testing.T) {
	dir := t.TempDir()
	data := []byte("abc")
	sum := sha256.Sum256(data)
	meta := FileMeta{
		ID:          "file1",
		Name:        "a.bin",
		Size:        int64(len(data)),
		ChunkSize:   fileChunkSizeDefault,
		ChunkHashes: []string{hex.EncodeToString(sum[:])},
	}
	p := &P2PManager{
		dir:    dir,
		states: map[string]*localFileState{},
	}
	path := p.dataPath(&meta)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write local file: %v", err)
	}
	p.states[meta.ID] = &localFileState{
		Meta:     meta,
		Chunks:   []int{0},
		Complete: true,
		P2PToken: "p2p-secret-for-file1",
		chunkSet: map[int]bool{0: true},
	}

	req := httptest.NewRequest(http.MethodGet, "/p2p/chunk/file1/0", nil)
	req.Header.Set("X-Auth-Token", "p2p-secret-for-file1")
	rec := httptest.NewRecorder()
	p.handleSeedChunk(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "abc" {
		t.Fatalf("ожидался 200 с данными по P2PToken: code=%d body=%q", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/p2p/chunk/file1/0", nil)
	req.Header.Set("X-Auth-Token", "другой-токен")
	rec = httptest.NewRecorder()
	p.handleSeedChunk(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("с чужим токеном ожидался 401, получен %d", rec.Code)
	}
}

func TestGenerateAndUploadImageThumb(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 640, 480))
	for y := 0; y < 480; y++ {
		for x := 0; x < 640; x++ {
			src.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 0x80, A: 0xFF})
		}
	}
	imgPath := filepath.Join(t.TempDir(), "photo.png")
	f, err := os.Create(imgPath)
	if err != nil {
		t.Fatalf("create png: %v", err)
	}
	if err := png.Encode(f, src); err != nil {
		_ = f.Close()
		t.Fatalf("encode png: %v", err)
	}
	_ = f.Close()

	var (
		gotBody  []byte
		gotPath  string
		gotToken string
	)
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotToken = r.Header.Get("X-Auth-Token")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	u, err := url.Parse(ts.URL)
	if err != nil {
		t.Fatalf("parse test url: %v", err)
	}
	host, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split test host: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	p := &P2PManager{httpClient: ts.Client()}
	p.SetServer(host, port, "secret-token")
	p.GenerateAndUploadImageThumb(context.Background(), "img1", imgPath)

	if gotPath != "/api/thumb/img1" || gotToken != "secret-token" {
		t.Fatalf("неверный запрос превью: path=%q token=%q", gotPath, gotToken)
	}
	if len(gotBody) == 0 {
		t.Fatalf("сервер не получил JPEG-превью")
	}
	thumb, err := jpeg.Decode(bytes.NewReader(gotBody))
	if err != nil {
		t.Fatalf("превью не является JPEG: %v", err)
	}
	if b := thumb.Bounds(); b.Dx() != 320 || b.Dy() != 240 {
		t.Fatalf("ожидалось превью 320x240, получено %dx%d", b.Dx(), b.Dy())
	}
}
