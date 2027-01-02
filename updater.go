package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// AppVersion — текущая версия клиента Bunker (читается release.bat).
	AppVersion = "1.0.10"

	// defaultUpdateRepo — GitHub-репозиторий Bunker по умолчанию для обновлений.
	defaultUpdateRepo = "Butek1/bunker"
	// clientReleaseAsset — имя бинарника клиента в релизах GitHub.
	clientReleaseAsset = "Bunker.exe"
	// serverReleaseAsset — имя бинарника сервера в релизах GitHub.
	serverReleaseAsset = "bunker-server.exe"
)

// githubAPIBaseURL вынесен в переменную, чтобы тесты могли подменить GitHub API.
var githubAPIBaseURL = "https://api.github.com"

type updateReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest"`
	Size               int64  `json:"size"`
}

type updateRelease struct {
	TagName     string               `json:"tag_name"`
	Name        string               `json:"name"`
	Body        string               `json:"body"`
	HTMLURL     string               `json:"html_url"`
	Draft       bool                 `json:"draft"`
	Prerelease  bool                 `json:"prerelease"`
	PublishedAt time.Time            `json:"published_at"`
	Assets      []updateReleaseAsset `json:"assets"`
}

// clientUpdateInfo — результат проверки обновления клиента.
type clientUpdateInfo struct {
	Repo           string
	Release        updateRelease
	Asset          updateReleaseAsset
	Version        string // нормализованная версия, например "1.0.2"
	CurrentVersion string
	Available      bool
}

var updaterHTTPClient = &http.Client{Timeout: 60 * time.Second}

// appSemver — разобранная версия вида 1.0.2 (с необязательным префиксом v).
type appSemver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseAppVersion(raw string) (appSemver, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return appSemver{}, false
	}
	if raw[0] == 'v' || raw[0] == 'V' {
		raw = raw[1:]
	}
	if idx := strings.IndexByte(raw, '+'); idx >= 0 {
		raw = raw[:idx]
	}
	pre := ""
	if idx := strings.IndexByte(raw, '-'); idx >= 0 {
		pre = raw[idx+1:]
		raw = raw[:idx]
	}
	if raw == "" {
		return appSemver{}, false
	}
	parts := strings.Split(raw, ".")
	if len(parts) > 3 {
		return appSemver{}, false
	}
	nums := [3]int{}
	for i, part := range parts {
		if part == "" {
			return appSemver{}, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return appSemver{}, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return appSemver{}, false
		}
		nums[i] = n
	}
	return appSemver{major: nums[0], minor: nums[1], patch: nums[2], pre: pre}, true
}

func compareAppSemver(a, b appSemver) int {
	if a.major != b.major {
		if a.major < b.major {
			return -1
		}
		return 1
	}
	if a.minor != b.minor {
		if a.minor < b.minor {
			return -1
		}
		return 1
	}
	if a.patch != b.patch {
		if a.patch < b.patch {
			return -1
		}
		return 1
	}
	if a.pre == b.pre {
		return 0
	}
	if a.pre == "" {
		return 1
	}
	if b.pre == "" {
		return -1
	}
	return strings.Compare(a.pre, b.pre)
}

// normalizeVersion приводит тег v1.0.2 или 1.0.2 к виду 1.0.2.
func normalizeVersion(raw string) string {
	v, ok := parseAppVersion(raw)
	if !ok {
		return strings.TrimSpace(raw)
	}
	out := fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
	if v.pre != "" {
		out += "-" + v.pre
	}
	return out
}

// displayVersion форматирует версию для пользователя как v1.0.2.
func displayVersion(raw string) string {
	return "v" + strings.TrimPrefix(normalizeVersion(raw), "v")
}

// compareAppVersions сравнивает версии, поддерживая теги с префиксом v и без него.
func compareAppVersions(a, b string) int {
	av, aok := parseAppVersion(a)
	bv, bok := parseAppVersion(b)
	if aok && bok {
		return compareAppSemver(av, bv)
	}
	sa := strings.TrimPrefix(strings.TrimSpace(a), "v")
	sb := strings.TrimPrefix(strings.TrimSpace(b), "v")
	return strings.Compare(sa, sb)
}

func normalizeUpdateRepo(repo string) string {
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if repo == "" {
		return defaultUpdateRepo
	}
	return repo
}

// fetchBunkerReleases запрашивает список релизов Bunker из GitHub API.
func fetchBunkerReleases(ctx context.Context, repo string) ([]updateRelease, error) {
	repo = normalizeUpdateRepo(repo)
	url := githubAPIBaseURL + "/repos/" + repo + "/releases?per_page=30"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Bunker-Updater")

	resp, err := updaterHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("запрос релизов %s: %w", repo, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("GitHub вернул %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var releases []updateRelease
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return nil, fmt.Errorf("разбор ответа GitHub: %w", err)
	}
	if len(releases) == 0 {
		return nil, fmt.Errorf("в репозитории %s нет релизов", repo)
	}
	return releases, nil
}

// latestBunkerRelease возвращает самый новый по версии релиз Bunker.
func latestBunkerRelease(ctx context.Context, repo string) (updateRelease, error) {
	releases, err := fetchBunkerReleases(ctx, repo)
	if err != nil {
		return updateRelease{}, err
	}
	var best updateRelease
	var bestVer appSemver
	found := false
	for _, rel := range releases {
		if rel.Draft {
			continue
		}
		ver, ok := parseAppVersion(rel.TagName)
		if !ok {
			continue
		}
		if !found || compareAppSemver(ver, bestVer) > 0 {
			best = rel
			bestVer = ver
			found = true
		}
	}
	if !found {
		return updateRelease{}, fmt.Errorf("в репозитории %s нет релизов с корректной версией", normalizeUpdateRepo(repo))
	}
	return best, nil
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

// selectLatestReleaseAsset выбирает релиз с максимальной версией, в котором есть нужный ассет.
func selectLatestReleaseAsset(releases []updateRelease, assetName string) (updateRelease, updateReleaseAsset, appSemver, error) {
	var bestRel updateRelease
	var bestAsset updateReleaseAsset
	var bestVer appSemver
	found := false
	for _, rel := range releases {
		if rel.Draft {
			continue
		}
		asset, err := findReleaseAsset(rel, assetName)
		if err != nil {
			continue
		}
		ver, ok := parseAppVersion(rel.TagName)
		if !ok {
			continue
		}
		if !found || compareAppSemver(ver, bestVer) > 0 {
			bestRel = rel
			bestAsset = asset
			bestVer = ver
			found = true
		}
	}
	if !found {
		return updateRelease{}, updateReleaseAsset{}, appSemver{},
			fmt.Errorf("не найден релиз с файлом %s и корректной версией", assetName)
	}
	return bestRel, bestAsset, bestVer, nil
}

// checkClientUpdate проверяет, есть ли на GitHub релиз новее текущей AppVersion.
func checkClientUpdate(ctx context.Context, repo, currentVersion string) (clientUpdateInfo, error) {
	repo = normalizeUpdateRepo(repo)
	releases, err := fetchBunkerReleases(ctx, repo)
	if err != nil {
		return clientUpdateInfo{}, err
	}
	rel, asset, _, err := selectLatestReleaseAsset(releases, clientReleaseAsset)
	if err != nil {
		return clientUpdateInfo{}, err
	}
	latest := normalizeVersion(rel.TagName)
	current := normalizeVersion(currentVersion)
	return clientUpdateInfo{
		Repo:           repo,
		Release:        rel,
		Asset:          asset,
		Version:        latest,
		CurrentVersion: current,
		Available:      compareAppVersions(latest, current) > 0,
	}, nil
}

func expectedSHA256FromDigest(digest string) string {
	digest = strings.TrimSpace(digest)
	if strings.HasPrefix(strings.ToLower(digest), "sha256:") {
		return strings.ToLower(strings.TrimSpace(digest[len("sha256:"):]))
	}
	return ""
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func verifyFileSHA256(path, expected string) error {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return nil
	}
	got, err := fileSHA256(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, expected) {
		return fmt.Errorf("SHA-256 файла %s не совпадает: получен %s, ожидался %s",
			filepath.Base(path), got, strings.ToLower(expected))
	}
	return nil
}

// downloadReleaseAsset скачивает файл релиза во временный .part, проверяет
// SHA-256 (по digest из GitHub API и по фактически записанному файлу) и
// переименовывает в dest. Возвращает SHA-256 скачанного файла.
func downloadReleaseAsset(ctx context.Context, asset updateReleaseAsset, dest string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Bunker-Updater")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := updaterHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("скачивание %s: %w", asset.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("скачивание %s: GitHub вернул %s", asset.Name, resp.Status)
	}

	tmp := dest + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return "", closeErr
	}
	if asset.Size > 0 && written != asset.Size {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("скачивание %s: получено %d байт вместо %d", asset.Name, written, asset.Size)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if expected := expectedSHA256FromDigest(asset.Digest); expected != "" && !strings.EqualFold(got, expected) {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("скачивание %s: SHA-256 %s не совпадает с ожидаемым %s", asset.Name, got, expected)
	}
	if err := verifyFileSHA256(tmp, got); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("проверка записанного %s: %w", asset.Name, err)
	}
	_ = os.Chmod(tmp, 0o755)
	_ = os.Remove(dest)
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return got, nil
}

// replaceExecutable подменяет работающий бинарник скачанным файлом.
// Текущий exe переименовывается в .old (на Windows это удаётся даже для
// запущенного процесса), после чего на его место встаёт новая версия.
// Перед заменой и после неё проверяется SHA-256.
func replaceExecutable(target, newPath, expectedHash string) error {
	if expectedHash != "" {
		if err := verifyFileSHA256(newPath, expectedHash); err != nil {
			return fmt.Errorf("проверка скачанного файла: %w", err)
		}
	}
	backup := target + ".old"
	if err := os.Remove(backup); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("не удалось удалить старый %s: %w", filepath.Base(backup), err)
	}
	if err := os.Rename(target, backup); err != nil {
		return fmt.Errorf("не удалось переместить %s в %s: %w", filepath.Base(target), filepath.Base(backup), err)
	}
	if err := os.Rename(newPath, target); err != nil {
		_ = os.Rename(backup, target)
		return fmt.Errorf("не удалось заменить %s: %w", filepath.Base(target), err)
	}
	if expectedHash != "" {
		if err := verifyFileSHA256(target, expectedHash); err != nil {
			_ = os.Remove(target)
			_ = os.Rename(backup, target)
			return fmt.Errorf("проверка SHA-256 после замены: %w", err)
		}
	}
	// На Windows работающий старый процесс может удерживать .old до выхода;
	// в этом случае он будет удалён при следующем обновлении.
	_ = os.Remove(backup)
	return nil
}

// installClientUpdateRelease скачивает Bunker.exe из выбранного релиза,
// проверяет SHA-256 и безопасно подменяет текущий исполняемый файл.
func installClientUpdateRelease(ctx context.Context, info clientUpdateInfo, out io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("не удалось определить путь к Bunker.exe: %w", err)
	}
	newPath := exe + ".new"
	_ = os.Remove(newPath)
	hash, err := downloadReleaseAsset(ctx, info.Asset, newPath)
	if err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err := replaceExecutable(exe, newPath, hash); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if out != nil {
		fmt.Fprintf(out, "Bunker обновлён до %s (%s), SHA-256: %s\n",
			displayVersion(info.Version), normalizeUpdateRepo(info.Repo), hash)
	}
	return nil
}

// updateClientFromGitHub проверяет последний релиз Butek1/bunker и, если
// доступна новая версия, скачивает и устанавливает Bunker.exe.
func updateClientFromGitHub(ctx context.Context, repo string, out io.Writer) error {
	info, err := checkClientUpdate(ctx, repo, AppVersion)
	if err != nil {
		return err
	}
	if !info.Available {
		if out != nil {
			fmt.Fprintf(out, "Установлена последняя версия Bunker %s\n", displayVersion(AppVersion))
		}
		return nil
	}
	return installClientUpdateRelease(ctx, info, out)
}

// startDetachedClientProcess запускает новую версию Bunker.exe и отвязывает
// процесс от текущего экземпляра, чтобы тот мог завершиться.
func startDetachedClientProcess(exe string, args []string) error {
	cmd := exec.Command(exe, args...)
	if wd, err := os.Getwd(); err == nil {
		cmd.Dir = wd
	}
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
