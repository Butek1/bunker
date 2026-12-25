package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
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
