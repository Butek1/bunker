package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testShareHashes(payload []byte, chunkSize int) []string {
	hashes := make([]string, 0)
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

func TestShareMetadataOnlyAPI(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	srv := api.srv
	payload := []byte("0123456789abcdefghij")
	chunkSize := 8
	hashes := testShareHashes(payload, chunkSize)

	body := map[string]any{
		"Name":        "big-video.mp4",
		"Size":        len(payload),
		"ChunkSize":   chunkSize,
		"ChunkHashes": hashes,
		"ChannelID":   7,
		"Sender":      "user1",
	}
	status, data := api.request(http.MethodPost, "/api/share", body)
	if status != http.StatusOK {
		t.Fatalf("POST /api/share: status=%d body=%s", status, data)
	}
	var meta FileMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Fatalf("decode share meta: %v (%s)", err, data)
	}
	if meta.ID == "" || !meta.P2POnly || meta.DiskName != "" {
		t.Fatalf("ожидались metadata-only метаданные: %+v", meta)
	}
	if meta.Name != "big-video.mp4" || meta.Size != int64(len(payload)) || meta.ChunkSize != chunkSize {
		t.Fatalf("некорректные метаданные: %+v", meta)
	}
	if len(meta.ChunkHashes) != len(hashes) || meta.ChunkHashes[0] != hashes[0] {
		t.Fatalf("хеши чанков не совпали: %+v", meta.ChunkHashes)
	}

	// На диске остаётся только JSON метаданных, без байт файла.
	entries, err := os.ReadDir(srv.uploadsDir)
	if err != nil {
		t.Fatalf("ReadDir uploads: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != meta.ID+".json" && !strings.HasSuffix(entry.Name(), ".json") {
			t.Fatalf("в uploads не должно быть байт P2P-файла: %s", entry.Name())
		}
	}

	// Список файлов и /api/meta содержат признак P2POnly.
	status, data = api.request(http.MethodGet, "/api/files?channel=7", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/files: %d %s", status, data)
	}
	var files []fileListEntry
	if err := json.Unmarshal(data, &files); err != nil {
		t.Fatalf("decode files: %v", err)
	}
	if len(files) != 1 || files[0].ID != meta.ID || !files[0].P2POnly {
		t.Fatalf("P2POnly не отражён в списке файлов: %+v", files)
	}

	status, data = api.request(http.MethodGet, "/api/meta/"+meta.ID, nil)
	if status != http.StatusOK {
		t.Fatalf("GET /api/meta: %d %s", status, data)
	}
	var metaResp metaResponse
	if err := json.Unmarshal(data, &metaResp); err != nil {
		t.Fatalf("decode meta response: %v", err)
	}
	if !metaResp.P2POnly || metaResp.P2PToken == "" {
		t.Fatalf("meta P2POnly/P2PToken некорректны: %+v", metaResp)
	}

	// Сервер не должен отдавать чанки такого файла.
	status, _ = api.request(http.MethodGet, "/api/chunk/"+meta.ID+"/0", nil)
	if status != http.StatusNotFound {
		t.Fatalf("ожидался 404 для /api/chunk P2POnly, получен %d", status)
	}

	// Announce от клиента-источника работает и возвращает его в сиды.
	status, data = api.request(http.MethodPost, "/api/announce", map[string]any{"id": meta.ID, "port": 23456})
	if status != http.StatusOK {
		t.Fatalf("POST /api/announce: %d %s", status, data)
	}
	seeds := srv.activeSeeds(meta.ID)
	if len(seeds) != 1 || !strings.HasSuffix(seeds[0], ":23456") {
		t.Fatalf("сид не зарегистрирован: %v", seeds)
	}
}

func TestShareMetadataValidation(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	validHash := strings.Repeat("a", 64)
	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "bad hash length",
			body: map[string]any{"Name": "a.mp4", "Size": 3, "ChunkSize": 8, "ChunkHashes": []string{"abc"}},
		},
		{
			name: "bad hash hex",
			body: map[string]any{"Name": "a.mp4", "Size": 3, "ChunkSize": 8, "ChunkHashes": []string{strings.Repeat("z", 64)}},
		},
		{
			name: "chunk count mismatch",
			body: map[string]any{"Name": "a.mp4", "Size": 17, "ChunkSize": 8, "ChunkHashes": []string{validHash}},
		},
		{
			name: "negative size",
			body: map[string]any{"Name": "a.mp4", "Size": -1, "ChunkSize": 8, "ChunkHashes": []string{}},
		},
		{
			name: "bad chunk size",
			body: map[string]any{"Name": "a.mp4", "Size": 3, "ChunkSize": 0, "ChunkHashes": []string{}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, data := api.request(http.MethodPost, "/api/share", tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("ожидался 400, получен %d: %s", status, data)
			}
		})
	}
}

func TestP2POnlyNotCountedInStorageLimitAndCleanup(t *testing.T) {
	api := newWatchPartyTestAPI(t)
	srv := api.srv

	// Обычный файл на 400 КБ.
	payload := make([]byte, 400*1024)
	meta := api.upload("/api/upload?name=normal.bin&channel=7&sender=user1", payload)

	// P2POnly-файл на 4 МБ (только метаданные) не должен учитываться лимитом.
	hashes := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		sum := sha256.Sum256([]byte{byte(i)})
		hashes = append(hashes, hex.EncodeToString(sum[:]))
	}
	status, data := api.request(http.MethodPost, "/api/share", map[string]any{
		"Name":        "huge.mp4",
		"Size":        4 << 20,
		"ChunkSize":   1 << 20,
		"ChunkHashes": hashes,
		"ChannelID":   7,
		"Sender":      "user1",
	})
	if status != http.StatusOK {
		t.Fatalf("share: %d %s", status, data)
	}
	var shared FileMeta
	if err := json.Unmarshal(data, &shared); err != nil {
		t.Fatalf("decode shared: %v", err)
	}

	srv.mu.Lock()
	srv.maxStorageMB = 1
	srv.mu.Unlock()
	srv.enforceStorageLimit()

	srv.mu.Lock()
	_, normalExists := srv.files[meta.ID]
	_, sharedExists := srv.files[shared.ID]
	srv.mu.Unlock()
	if !normalExists || !sharedExists {
		t.Fatalf("P2POnly не должен вытеснять обычные файлы: normal=%v shared=%v", normalExists, sharedExists)
	}

	// Со старым CreatedAt, но живым сидом P2POnly-файл сохраняется.
	srv.mu.Lock()
	srv.files[shared.ID].CreatedAt = time.Now().UTC().Add(-3 * time.Hour)
	srv.seeds[shared.ID] = map[string]time.Time{"127.0.0.1:5555": time.Now()}
	srv.mu.Unlock()
	srv.cleanup()
	srv.mu.Lock()
	_, sharedExists = srv.files[shared.ID]
	srv.mu.Unlock()
	if !sharedExists {
		t.Fatal("P2POnly с живым сидом не должен удаляться cleanup")
	}

	// Без живых сидов и с истёкшим TTL метаданные удаляются с диска.
	srv.mu.Lock()
	srv.seeds[shared.ID] = map[string]time.Time{"127.0.0.1:5555": time.Now().Add(-2 * time.Minute)}
	srv.mu.Unlock()
	srv.cleanup()
	srv.mu.Lock()
	_, sharedExists = srv.files[shared.ID]
	srv.mu.Unlock()
	if sharedExists {
		t.Fatal("P2POnly без сидов должен удаляться cleanup")
	}
	if _, err := os.Stat(filepath.Join(srv.uploadsDir, shared.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("JSON метаданных P2POnly должен быть удалён: %v", err)
	}
}
