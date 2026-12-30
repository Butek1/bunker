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
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	// serverUpdateRepo — GitHub-репозиторий Bunker по умолчанию для команды update.
	serverUpdateRepo = defaultServerUpdateRepo

	serverUpdateAPIBaseURL = "https://api.github.com"
)

var serverUpdateHTTPClient = &http.Client{Timeout: 60 * time.Second}

type serverUpdateAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest"`
	Size               int64  `json:"size"`
}

type serverUpdateRelease struct {
	TagName     string              `json:"tag_name"`
	Name        string              `json:"name"`
	Body        string              `json:"body"`
	HTMLURL     string              `json:"html_url"`
	Draft       bool                `json:"draft"`
	Prerelease  bool                `json:"prerelease"`
	PublishedAt time.Time           `json:"published_at"`
	Assets      []serverUpdateAsset `json:"assets"`
}

type serverSemver struct {
	major int
	minor int
	patch int
	pre   string
}

func parseServerVersion(raw string) (serverSemver, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return serverSemver{}, false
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
		return serverSemver{}, false
	}
	parts := strings.Split(raw, ".")
	if len(parts) > 3 {
		return serverSemver{}, false
	}
	nums := [3]int{}
	for i, part := range parts {
		if part == "" {
			return serverSemver{}, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return serverSemver{}, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return serverSemver{}, false
		}
		nums[i] = n
	}
	return serverSemver{major: nums[0], minor: nums[1], patch: nums[2], pre: pre}, true
}

func compareServerSemver(a, b serverSemver) int {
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

func normalizeServerVersion(raw string) string {
	v, ok := parseServerVersion(raw)
	if !ok {
		return strings.TrimSpace(raw)
	}
	out := fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
	if v.pre != "" {
		out += "-" + v.pre
	}
	return out
}

func displayServerVersion(raw string) string {
	return "v" + strings.TrimPrefix(normalizeServerVersion(raw), "v")
}

func compareServerVersions(a, b string) int {
	av, aok := parseServerVersion(a)
	bv, bok := parseServerVersion(b)
	if aok && bok {
		return compareServerSemver(av, bv)
	}
	sa := strings.TrimPrefix(strings.TrimSpace(a), "v")
	sb := strings.TrimPrefix(strings.TrimSpace(b), "v")
	return strings.Compare(sa, sb)
}

func normalizeServerUpdateRepo(repo string) string {
	repo = strings.Trim(strings.TrimSpace(repo), "/")
	if repo == "" {
		return serverUpdateRepo
	}
	return repo
}

func listServerReleases(ctx context.Context, repo string) ([]serverUpdateRelease, error) {
	repo = normalizeServerUpdateRepo(repo)
	url := serverUpdateAPIBaseURL + "/repos/" + repo + "/releases?per_page=30"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Bunker-Server-Updater")
	resp, err := serverUpdateHTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("запрос релизов %s: %w", repo, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("GitHub вернул %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var releases []serverUpdateRelease
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return nil, fmt.Errorf("разбор ответа GitHub: %w", err)
	}
	if len(releases) == 0 {
		return nil, fmt.Errorf("в репозитории %s нет релизов", repo)
	}
	return releases, nil
}

// latestServerRelease возвращает самый новый по версии релиз Bunker.
func latestServerRelease(ctx context.Context, repo string) (serverUpdateRelease, error) {
	releases, err := listServerReleases(ctx, repo)
	if err != nil {
		return serverUpdateRelease{}, err
	}
	var best serverUpdateRelease
	var bestVer serverSemver
	found := false
	for _, rel := range releases {
		if rel.Draft {
			continue
		}
		ver, ok := parseServerVersion(rel.TagName)
		if !ok {
			continue
		}
		if !found || compareServerSemver(ver, bestVer) > 0 {
			best = rel
			bestVer = ver
			found = true
		}
	}
	if !found {
		return serverUpdateRelease{}, fmt.Errorf("в репозитории %s нет релизов с корректной версией", normalizeServerUpdateRepo(repo))
	}
	return best, nil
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

// serverReleaseAssetNames возвращает имена ассетов сервера в порядке приоритета
// для указанной ОС. На Linux основной ассет — bunker-server, а старое имя
// bunker-server.exe оставлено запасным для совместимости с прежними релизами.
func serverReleaseAssetNames(goos string) []string {
	if goos == "windows" {
		return []string{defaultServerReleaseAsset}
	}
	return []string{"bunker-server", defaultServerReleaseAsset}
}

func selectServerReleaseAssetAny(rel serverUpdateRelease, names []string) (serverUpdateAsset, error) {
	var lastErr error
	for _, name := range names {
		asset, err := selectServerReleaseAsset(rel, name)
		if err == nil {
			return asset, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return serverUpdateAsset{}, lastErr
	}
	return serverUpdateAsset{}, fmt.Errorf("не заданы имена ассетов сервера")
}

// selectLatestServerReleaseAsset выбирает самый новый релиз с серверным бинарником
// для текущей платформы.
func selectLatestServerReleaseAsset(releases []serverUpdateRelease) (serverUpdateRelease, serverUpdateAsset, serverSemver, error) {
	return selectLatestServerReleaseAssetForOS(releases, runtime.GOOS)
}

func selectLatestServerReleaseAssetForOS(releases []serverUpdateRelease, goos string) (serverUpdateRelease, serverUpdateAsset, serverSemver, error) {
	names := serverReleaseAssetNames(goos)
	var bestRel serverUpdateRelease
	var bestAsset serverUpdateAsset
	var bestVer serverSemver
	found := false
	for _, rel := range releases {
		if rel.Draft {
			continue
		}
		asset, err := selectServerReleaseAssetAny(rel, names)
		if err != nil {
			continue
		}
		ver, ok := parseServerVersion(rel.TagName)
		if !ok {
			continue
		}
		if !found || compareServerSemver(ver, bestVer) > 0 {
			bestRel = rel
			bestAsset = asset
			bestVer = ver
			found = true
		}
	}
	if !found {
		return serverUpdateRelease{}, serverUpdateAsset{}, serverSemver{},
			fmt.Errorf("не найден релиз с файлом %s и корректной версией", names[0])
	}
	return bestRel, bestAsset, bestVer, nil
}

func expectedServerSHA256FromDigest(digest string) string {
	digest = strings.TrimSpace(digest)
	if strings.HasPrefix(strings.ToLower(digest), "sha256:") {
		return strings.ToLower(strings.TrimSpace(digest[len("sha256:"):]))
	}
	return ""
}

func serverFileSHA256(path string) (string, error) {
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

func verifyServerFileSHA256(path, expected string) error {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return nil
	}
	got, err := serverFileSHA256(path)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, expected) {
		return fmt.Errorf("SHA-256 файла %s не совпадает: получен %s, ожидался %s",
			filepath.Base(path), got, strings.ToLower(expected))
	}
	return nil
}

// downloadServerAsset скачивает ассет во временный .part, проверяет SHA-256
// и переименовывает в dest. Возвращает SHA-256 скачанного файла.
func downloadServerAsset(ctx context.Context, asset serverUpdateAsset, dest string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "Bunker-Server-Updater")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := serverUpdateHTTPClient.Do(req)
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
	if expected := expectedServerSHA256FromDigest(asset.Digest); expected != "" && !strings.EqualFold(got, expected) {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("скачивание %s: SHA-256 %s не совпадает с ожидаемым %s", asset.Name, got, expected)
	}
	if err := verifyServerFileSHA256(tmp, got); err != nil {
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

// swapServerExecutable безопасно заменяет bunker-server.exe через .old,
// проверяя SHA-256 нового файла до и после замены. Возвращает путь к .old.
func swapServerExecutable(target, newPath, expectedHash string) (string, error) {
	if expectedHash != "" {
		if err := verifyServerFileSHA256(newPath, expectedHash); err != nil {
			return "", fmt.Errorf("проверка скачанного файла: %w", err)
		}
	}
	backup := target + ".old"
	if err := os.Remove(backup); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("не удалось удалить старый %s: %w", filepath.Base(backup), err)
	}
	if err := os.Rename(target, backup); err != nil {
		return "", fmt.Errorf("не удалось переместить %s в %s: %w", filepath.Base(target), filepath.Base(backup), err)
	}
	if err := os.Rename(newPath, target); err != nil {
		_ = os.Rename(backup, target)
		return "", fmt.Errorf("не удалось заменить %s: %w", filepath.Base(target), err)
	}
	if expectedHash != "" {
		if err := verifyServerFileSHA256(target, expectedHash); err != nil {
			_ = os.Remove(target)
			_ = os.Rename(backup, target)
			return "", fmt.Errorf("проверка SHA-256 после замены: %w", err)
		}
	}
	return backup, nil
}

func launchServerProcess(exe string) error {
	cmd := exec.Command(exe, os.Args[1:]...)
	if wd, err := os.Getwd(); err == nil {
		cmd.Dir = wd
	}
	cmd.Env = os.Environ()
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func (s *fileServer) requestRestart() {
	if s == nil || s.restartCh == nil {
		return
	}
	select {
	case s.restartCh <- struct{}{}:
	default:
	}
}

// updateServerBinary сохраняет прежнюю сигнатуру: проверяет обновление без force.
func (s *fileServer) updateServerBinary(ctx context.Context, repo string, out io.Writer) error {
	return s.updateServerBinaryWithOptions(ctx, repo, false, out)
}

// updateServerBinaryWithOptions ищет последний релиз с bunker-server.exe,
// скачивает и проверяет SHA-256, останавливает дочерние службы, заменяет
// бинарник через .old, запускает новую версию и завершает текущий процесс.
func (s *fileServer) updateServerBinaryWithOptions(ctx context.Context, repo string, force bool, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	repo = normalizeServerUpdateRepo(repo)
	releases, err := listServerReleases(ctx, repo)
	if err != nil {
		return err
	}
	rel, asset, _, err := selectLatestServerReleaseAsset(releases)
	if err != nil {
		return err
	}
	latestVersion := normalizeServerVersion(rel.TagName)
	currentVersion := normalizeServerVersion(ServerVersion)
	if !force && compareServerVersions(latestVersion, currentVersion) <= 0 {
		fmt.Fprintf(out, "Уже установлена последняя версия Bunker Server %s (на GitHub: %s).\n",
			displayServerVersion(currentVersion), rel.TagName)
		fmt.Fprintln(out, "Для принудительной переустановки используйте: update force")
		return nil
	}

	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("не удалось определить путь к bunker-server.exe: %w", err)
	}
	newPath := exe + ".new"
	_ = os.Remove(newPath)
	hash, err := downloadServerAsset(ctx, asset, newPath)
	if err != nil {
		_ = os.Remove(newPath)
		return err
	}
	fmt.Fprintf(out, "Скачан %s %s (SHA-256: %s).\n", asset.Name, rel.TagName, hash)

	// Останавливаем дочерние службы и HTTPS-слушатель перед заменой файла
	// и запуском нового экземпляра, чтобы порты освободились.
	s.stopAllServices()
	fmt.Fprintln(out, "Дочерние службы остановлены.")

	backup, err := swapServerExecutable(exe, newPath, hash)
	if err != nil {
		_ = os.Remove(newPath)
		if errs := s.startAllServices(); len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(out, "Ошибка запуска служб: %v\n", e)
			}
		}
		return err
	}
	if err := launchServerProcess(exe); err != nil {
		_ = os.Remove(exe)
		if rbErr := os.Rename(backup, exe); rbErr != nil {
			fmt.Fprintf(out, "Не удалось восстановить старый bunker-server.exe: %v\n", rbErr)
		}
		if errs := s.startAllServices(); len(errs) > 0 {
			for _, e := range errs {
				fmt.Fprintf(out, "Ошибка запуска служб: %v\n", e)
			}
		}
		return fmt.Errorf("не удалось запустить новый bunker-server.exe: %w", err)
	}
	_ = os.Remove(backup)
	fmt.Fprintf(out, "Bunker Server обновлён до %s и перезапускается...\n", displayServerVersion(latestVersion))
	s.requestRestart()
	return nil
}
