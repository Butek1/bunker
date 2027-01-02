package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestServerVersionsAndTagPrefixes(t *testing.T) {
	if ServerVersion != "1.0.10" {
		t.Fatalf("ServerVersion = %q, ожидалось 1.0.10", ServerVersion)
	}
	if compareServerVersions("v1.0.2", "1.0.2") != 0 {
		t.Fatal("теги v1.0.2 и 1.0.2 должны считаться одной версией")
	}
	if compareServerVersions("1.0.10", "v1.0.2") <= 0 {
		t.Fatal("1.0.10 должна быть новее 1.0.2")
	}
}

func TestSelectLatestServerReleaseAsset(t *testing.T) {
	releases := []serverUpdateRelease{
		{
			TagName: "v1.0.4",
			Assets: []serverUpdateAsset{
				{Name: "Bunker.exe", BrowserDownloadURL: "https://example.invalid/Bunker.exe"},
			},
		},
		{
			TagName: "1.0.3",
			Assets: []serverUpdateAsset{
				{Name: "bunker-server.exe", BrowserDownloadURL: "https://example.invalid/bunker-server.exe"},
			},
		},
		{
			TagName: "v1.0.2",
			Assets: []serverUpdateAsset{
				{Name: "bunker-server.exe", BrowserDownloadURL: "https://example.invalid/old-server.exe"},
			},
		},
	}
	rel, asset, ver, err := selectLatestServerReleaseAsset(releases)
	if err != nil {
		t.Fatalf("selectLatestServerReleaseAsset: %v", err)
	}
	if rel.TagName != "1.0.3" || asset.Name != "bunker-server.exe" || ver.patch != 3 {
		t.Fatalf("выбран неверный релиз/ассет: rel=%+v asset=%+v ver=%+v", rel, asset, ver)
	}
}

func TestSelectLatestServerReleaseAssetForLinux(t *testing.T) {
	releases := []serverUpdateRelease{
		{
			TagName: "v1.0.6",
			Assets: []serverUpdateAsset{
				{Name: "bunker-server", BrowserDownloadURL: "https://example.invalid/bunker-server"},
				{Name: "bunker-server.exe", BrowserDownloadURL: "https://example.invalid/bunker-server.exe"},
			},
		},
		{
			TagName: "v1.0.5",
			Assets: []serverUpdateAsset{
				{Name: "bunker-server.exe", BrowserDownloadURL: "https://example.invalid/old.exe"},
			},
		},
	}
	rel, asset, ver, err := selectLatestServerReleaseAssetForOS(releases, "linux")
	if err != nil {
		t.Fatalf("selectLatestServerReleaseAssetForOS(linux): %v", err)
	}
	if rel.TagName != "v1.0.6" || asset.Name != "bunker-server" || ver.patch != 6 {
		t.Fatalf("linux: rel=%+v asset=%+v ver=%+v", rel, asset, ver)
	}
	// Если в релизе есть только старое имя, Linux тоже должен его принять.
	onlyOld := []serverUpdateRelease{releases[1]}
	rel, asset, _, err = selectLatestServerReleaseAssetForOS(onlyOld, "linux")
	if err != nil || rel.TagName != "v1.0.5" || asset.Name != "bunker-server.exe" {
		t.Fatalf("linux fallback: rel=%+v asset=%+v err=%v", rel, asset, err)
	}
	// Windows использует только bunker-server.exe.
	winRels := []serverUpdateRelease{{
		TagName: "v1.0.6",
		Assets: []serverUpdateAsset{
			{Name: "bunker-server", BrowserDownloadURL: "https://example.invalid/linux"},
		},
	}}
	if _, _, _, err := selectLatestServerReleaseAssetForOS(winRels, "windows"); err == nil {
		t.Fatal("windows не должен выбирать Linux-ассет bunker-server")
	}
}

func TestDownloadServerAssetVerifiesSHA256(t *testing.T) {
	payload := []byte("bunker-server test binary payload")
	sum := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(sum[:])

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer ts.Close()

	oldClient := serverUpdateHTTPClient
	serverUpdateHTTPClient = ts.Client()
	t.Cleanup(func() { serverUpdateHTTPClient = oldClient })

	dest := filepath.Join(t.TempDir(), "bunker-server.exe.new")
	got, err := downloadServerAsset(context.Background(), serverUpdateAsset{
		Name:               defaultServerReleaseAsset,
		BrowserDownloadURL: ts.URL,
		Digest:             digest,
		Size:               int64(len(payload)),
	}, dest)
	if err != nil {
		t.Fatalf("downloadServerAsset: %v", err)
	}
	if got != hex.EncodeToString(sum[:]) {
		t.Fatalf("неверный SHA-256: %s", got)
	}
	data, err := os.ReadFile(dest)
	if err != nil || string(data) != string(payload) {
		t.Fatalf("скачанный серверный файл повреждён: %v %q", err, data)
	}

	badDest := filepath.Join(t.TempDir(), "bunker-server.exe.bad")
	if _, err := downloadServerAsset(context.Background(), serverUpdateAsset{
		Name:               defaultServerReleaseAsset,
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

func TestSwapServerExecutableKeepsOldAndVerifiesSHA256(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "bunker-server.exe")
	newPath := filepath.Join(dir, "bunker-server.exe.new")
	if err := os.WriteFile(target, []byte("old-server"), 0o755); err != nil {
		t.Fatal(err)
	}
	newData := []byte("new-server")
	sum := sha256.Sum256(newData)
	if err := os.WriteFile(newPath, newData, 0o755); err != nil {
		t.Fatal(err)
	}
	backup, err := swapServerExecutable(target, newPath, hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("swapServerExecutable: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != string(newData) {
		t.Fatalf("новый серверный бинарник не установлен: %v %q", err, got)
	}
	oldData, err := os.ReadFile(backup)
	if err != nil || string(oldData) != "old-server" {
		t.Fatalf("резервная копия .old повреждена: %v %q", err, oldData)
	}

	badTarget := filepath.Join(dir, "bunker-server-bad.exe")
	badNew := filepath.Join(dir, "bunker-server-bad.exe.new")
	if err := os.WriteFile(badTarget, []byte("old-bad"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badNew, []byte("new-bad"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := swapServerExecutable(badTarget, badNew, hex.EncodeToString(make([]byte, sha256.Size))); err == nil {
		t.Fatal("ожидалась ошибка SHA-256")
	}
	got, err = os.ReadFile(badTarget)
	if err != nil || string(got) != "old-bad" {
		t.Fatalf("старый серверный бинарник повреждён при ошибке: %v %q", err, got)
	}
}
