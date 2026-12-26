package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// serverUpdateRepo — GitHub-репозиторий Bunker по умолчанию для команды update.
	serverUpdateRepo = defaultServerUpdateRepo

	serverUpdateAPIBaseURL = "https://api.github.com"
)

type serverUpdateAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type serverUpdateRelease struct {
	TagName string              `json:"tag_name"`
	Assets  []serverUpdateAsset `json:"assets"`
}

var serverUpdateHTTPClient = &http.Client{Timeout: 60 * time.Second}

func normalizeServerUpdateRepo(repo string) string {
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if repo == "" {
		return serverUpdateRepo
	}
	return repo
}

func latestServerRelease(ctx context.Context, repo string) (serverUpdateRelease, error) {
	repo = normalizeServerUpdateRepo(repo)
	url := serverUpdateAPIBaseURL + "/repos/" + repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return serverUpdateRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Bunker-Server-Updater")
	resp, err := serverUpdateHTTPClient.Do(req)
	if err != nil {
		return serverUpdateRelease{}, fmt.Errorf("запрос релиза %s: %w", repo, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return serverUpdateRelease{}, fmt.Errorf("GitHub вернул %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var rel serverUpdateRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return serverUpdateRelease{}, fmt.Errorf("разбор ответа GitHub: %w", err)
	}
	return rel, nil
}

func selectServerReleaseAsset(rel serverUpdateRelease, name string) (serverUpdateAsset, error) {
	for _, asset := range rel.Assets {
		if strings.EqualFold(strings.TrimSpace(asset.Name), name) {
			if strings.TrimSpace(asset.BrowserDownloadURL) == "" {
				return serverUpdateAsset{}, fmt.Errorf("у ассета %s пустая ссылка на скачивание", asset.Name)
			}
			return asset, nil
		}
	}
	return serverUpdateAsset{}, fmt.Errorf("в релизе %s нет файла %s", rel.TagName, name)
}

func downloadServerAsset(ctx context.Context, asset serverUpdateAsset, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Bunker-Server-Updater")
	resp, err := serverUpdateHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("скачивание %s: %w", asset.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("скачивание %s: GitHub вернул %s", asset.Name, resp.Status)
	}
	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// updateServerBinary скачивает bunker-server.exe из последнего релиза GitHub
// и заменяет им текущий исполняемый файл. Для применения изменений сервер
// нужно перезапустить.
func (s *fileServer) updateServerBinary(ctx context.Context, repo string, out io.Writer) error {
	repo = normalizeServerUpdateRepo(repo)
	rel, err := latestServerRelease(ctx, repo)
	if err != nil {
		return err
	}
	asset, err := selectServerReleaseAsset(rel, defaultServerReleaseAsset)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("не удалось определить путь к bunker-server.exe: %w", err)
	}
	newPath := exe + ".new"
	if err := downloadServerAsset(ctx, asset, newPath); err != nil {
		return err
	}
	backup := exe + ".old"
	_ = os.Remove(backup)
	if err := os.Rename(exe, backup); err != nil {
		fmt.Fprintf(out, "Новая версия %s скачана в %s, но заменить работающий файл не удалось: %v\n", rel.TagName, newPath, err)
		fmt.Fprintln(out, "Остановите сервер и замените bunker-server.exe скачанным файлом вручную.")
		return nil
	}
	if err := os.Rename(newPath, exe); err != nil {
		_ = os.Rename(backup, exe)
		return fmt.Errorf("не удалось заменить bunker-server.exe: %w", err)
	}
	_ = os.Remove(backup)
	fmt.Fprintf(out, "Сервер обновлён до %s (%s). Перезапустите bunker-server.exe, чтобы применить обновление.\n", rel.TagName, repo)
	return nil
}
