package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// defaultUpdateRepo — GitHub-репозиторий Bunker по умолчанию для обновлений.
	defaultUpdateRepo = "Butek1/bunker"
	// clientReleaseAsset — имя бинарника клиента в релизах GitHub.
	clientReleaseAsset = "Bunker.exe"
	// serverReleaseAsset — имя бинарника сервера в релизах GitHub.
	serverReleaseAsset = "bunker-server.exe"

	githubAPIBaseURL = "https://api.github.com"
)

type updateReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

type updateRelease struct {
	TagName string               `json:"tag_name"`
	HTMLURL string               `json:"html_url"`
	Assets  []updateReleaseAsset `json:"assets"`
}

var updaterHTTPClient = &http.Client{Timeout: 60 * time.Second}

func normalizeUpdateRepo(repo string) string {
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if repo == "" {
		return defaultUpdateRepo
	}
	return repo
}

// latestBunkerRelease запрашивает последний релиз Bunker из GitHub API.
func latestBunkerRelease(ctx context.Context, repo string) (updateRelease, error) {
	repo = normalizeUpdateRepo(repo)
	url := githubAPIBaseURL + "/repos/" + repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return updateRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Bunker-Updater")

	resp, err := updaterHTTPClient.Do(req)
	if err != nil {
		return updateRelease{}, fmt.Errorf("запрос релиза %s: %w", repo, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return updateRelease{}, fmt.Errorf("GitHub вернул %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var rel updateRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return updateRelease{}, fmt.Errorf("разбор ответа GitHub: %w", err)
	}
	return rel, nil
}

// findReleaseAsset ищет бинарник по имени среди ассетов релиза.
func findReleaseAsset(rel updateRelease, name string) (updateReleaseAsset, error) {
	for _, asset := range rel.Assets {
		if strings.EqualFold(strings.TrimSpace(asset.Name), name) {
			if strings.TrimSpace(asset.BrowserDownloadURL) == "" {
				return updateReleaseAsset{}, fmt.Errorf("у ассета %s пустая ссылка на скачивание", asset.Name)
			}
			return asset, nil
		}
	}
	return updateReleaseAsset{}, fmt.Errorf("в релизе %s нет файла %s", rel.TagName, name)
}

func downloadReleaseAsset(ctx context.Context, asset updateReleaseAsset, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Bunker-Updater")
	resp, err := updaterHTTPClient.Do(req)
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
	_ = os.Chmod(tmp, 0o755)
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// replaceExecutable подменяет работающий бинарник скачанным файлом.
// Текущий exe переименовывается в .old (на Windows это удаётся даже для
// запущенного процесса), после чего на его место встаёт новая версия.
func replaceExecutable(target, newPath string) error {
	backup := target + ".old"
	_ = os.Remove(backup)
	if err := os.Rename(target, backup); err != nil {
		return fmt.Errorf("не удалось переместить %s: %w", filepath.Base(target), err)
	}
	if err := os.Rename(newPath, target); err != nil {
		_ = os.Rename(backup, target)
		return fmt.Errorf("не удалось заменить %s: %w", filepath.Base(target), err)
	}
	_ = os.Remove(backup)
	return nil
}

// updateClientFromGitHub скачивает свежий Bunker.exe из последнего релиза
// Butek1/bunker и подменяет им текущий исполняемый файл.
func updateClientFromGitHub(ctx context.Context, repo string, out io.Writer) error {
	repo = normalizeUpdateRepo(repo)
	rel, err := latestBunkerRelease(ctx, repo)
	if err != nil {
		return err
	}
	asset, err := findReleaseAsset(rel, clientReleaseAsset)
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("не удалось определить путь к Bunker.exe: %w", err)
	}
	newPath := exe + ".new"
	if err := downloadReleaseAsset(ctx, asset, newPath); err != nil {
		return err
	}
	if err := replaceExecutable(exe, newPath); err != nil {
		return err
	}
	if out != nil {
		fmt.Fprintf(out, "Bunker обновлён до %s (%s)\n", rel.TagName, repo)
	}
	return nil
}
