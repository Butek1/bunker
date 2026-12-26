package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCompareAppVersions(t *testing.T) {
	if compareAppVersions("v1.0.2", "1.0.2") != 0 {
		t.Fatal("теги v1.0.2 и 1.0.2 должны считаться одной версией")
	}
	if compareAppVersions("1.0.10", "v1.0.2") <= 0 {
		t.Fatal("1.0.10 должна быть новее 1.0.2")
	}
	if compareAppVersions("v1.0.2", "v1.0.3") >= 0 {
		t.Fatal("1.0.2 не должна быть новее 1.0.3")
	}
	if displayVersion("v1.0.2") != "v1.0.2" || normalizeVersion("1.0.2") != "1.0.2" {
		t.Fatalf("некорректное форматирование версии: %q / %q", displayVersion("v1.0.2"), normalizeVersion("1.0.2"))
	}
}

func TestCheckClientUpdateSelectsLatestReleaseWithAsset(t *testing.T) {
	releases := []updateRelease{
		{
			TagName: "v1.0.4",
			Assets: []updateReleaseAsset{
				{Name: "Bunker_Server.zip", BrowserDownloadURL: "https://example.invalid/server.zip"},
			},
		},
		{
			TagName: "1.0.3",
			Assets: []updateReleaseAsset{
				{Name: "Bunker.exe", BrowserDownloadURL: "https://example.invalid/Bunker.exe"},
			},
		},
		{
			TagName: "v1.0.2",
			Assets: []updateReleaseAsset{
				{Name: "Bunker.exe", BrowserDownloadURL: "https://example.invalid/Bunker-old.exe"},
			},
		},
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/Butek1/bunker/releases" {
			t.Fatalf("неожиданный путь запроса: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(releases)
	}))
	defer ts.Close()

	oldBase := githubAPIBaseURL
	oldClient := updaterHTTPClient
	githubAPIBaseURL = ts.URL
	updaterHTTPClient = ts.Client()
	t.Cleanup(func() {
		githubAPIBaseURL = oldBase
		updaterHTTPClient = oldClient
	})

	info, err := checkClientUpdate(context.Background(), defaultUpdateRepo, "1.0.2")
	if err != nil {
		t.Fatalf("checkClientUpdate: %v", err)
	}
	if !info.Available {
		t.Fatal("ожидалось доступное обновление 1.0.3")
	}
	if info.Version != "1.0.3" || info.Asset.Name != "Bunker.exe" {
		t.Fatalf("выбран неверный релиз/ассет: %+v", info)
	}

	info, err = checkClientUpdate(context.Background(), defaultUpdateRepo, "v1.0.3")
	if err != nil {
		t.Fatalf("checkClientUpdate для актуальной версии: %v", err)
	}
	if info.Available {
		t.Fatalf("версия v1.0.3 не должна считаться устаревшей: %+v", info)
	}
}

func TestDownloadReleaseAssetVerifiesSHA256(t *testing.T) {
	payload := []byte("Bunker test binary payload")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer ts.Close()

	oldClient := updaterHTTPClient
	updaterHTTPClient = ts.Client()
	t.Cleanup(func() { updaterHTTPClient = oldClient })

	dest := filepath.Join(t.TempDir(), "Bunker.exe.new")
	got, err := downloadReleaseAsset(context.Background(), updateReleaseAsset{
		Name:               clientReleaseAsset,
		BrowserDownloadURL: ts.URL,
		Digest:             digest,
		Size:               int64(len(payload)),
	}, dest)
	if err != nil {
		t.Fatalf("downloadReleaseAsset: %v", err)
	}
	if got != hex.EncodeToString(sum[:]) {
		t.Fatalf("неверный SHA-256: %s", got)
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != string(payload) {
		t.Fatalf("скачанный файл повреждён: %v %q", err, data)
	}

	badDest := filepath.Join(t.TempDir(), "Bunker.exe.bad")
	if _, err := downloadReleaseAsset(context.Background(), updateReleaseAsset{
		Name:               clientReleaseAsset,
		BrowserDownloadURL: ts.URL,
		Digest:             "sha256:" + hex.EncodeToString(make([]byte, sha256.Size)),
		Size:               int64(len(payload)),
	}, badDest); err == nil {
		t.Fatal("ожидалась ошибка несовпадения SHA-256")
	}
	if _, err := os.Stat(badDest); !os.IsNotExist(err) {
		t.Fatalf("файл с неверным SHA-256 не должен оставаться: %v", err)
	}
}

func TestReplaceExecutableVerifiesSHA256AndKeepsOld(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "Bunker.exe")
	newPath := filepath.Join(dir, "Bunker.exe.new")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	newData := []byte("new")
	sum := sha256.Sum256(newData)
	if err := os.WriteFile(newPath, newData, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceExecutable(target, newPath, hex.EncodeToString(sum[:])); err != nil {
		t.Fatalf("replaceExecutable: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != string(newData) {
		t.Fatalf("новый бинарник не установлен: %v %q", err, got)
	}

	// Неверный SHA-256 не должен портить текущий бинарник.
	badTarget := filepath.Join(dir, "Bunker-bad.exe")
	badNew := filepath.Join(dir, "Bunker-bad.exe.new")
	if err := os.WriteFile(badTarget, []byte("old-bad"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badNew, []byte("new-bad"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := replaceExecutable(badTarget, badNew, hex.EncodeToString(make([]byte, sha256.Size))); err == nil {
		t.Fatal("ожидалась ошибка SHA-256")
	}
	got, err = os.ReadFile(badTarget)
	if err != nil || string(got) != "old-bad" {
		t.Fatalf("старый бинарник повреждён при ошибке: %v %q", err, got)
	}
}
