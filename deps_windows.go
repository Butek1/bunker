//go:build windows

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

const (
	wingetMsixBundleURL = "https://github.com/microsoft/winget-cli/releases/latest/download/Microsoft.DesktopAppInstaller_8wekyb3d8bbwe.msixbundle"
	maxDepSearchDepth   = 8
)

// checkBinaryInstalled проверяет наличие бинарника (рядом с exe или в PATH).
func checkBinaryInstalled(name string) bool {
	_, err := getBinaryPath(name)
	return err == nil
}

// missingDependencyFlags определяет, каких из запрошенных компонентов не хватает.
func missingDependencyFlags(needFFmpeg, needMPV bool) (missingFFmpeg, missingMPV bool) {
	if needFFmpeg && (!checkBinaryInstalled("ffmpeg.exe") || !checkBinaryInstalled("ffplay.exe")) {
		missingFFmpeg = true
	}
	if needMPV && !checkBinaryInstalled("mpv.exe") {
		missingMPV = true
	}
	return missingFFmpeg, missingMPV
}

// installMissingDeps устанавливает недостающие ffmpeg/ffplay и mpv через winget,
// при отсутствии winget сначала ставит App Installer из GitHub, затем добавляет
// найденные каталоги бинарников в пользовательский PATH и PATH текущего процесса.
func installMissingDeps(needFFmpeg, needMPV bool, onStatus func(string)) error {
	status := func(msg string) {
		if onStatus != nil {
			onStatus(msg)
		}
	}

	status("Проверка winget…")
	wingetPath, err := ensureWinget(status)
	if err != nil {
		return err
	}

	if needFFmpeg && (!checkBinaryInstalled("ffmpeg.exe") || !checkBinaryInstalled("ffplay.exe")) {
		status("Установка ffmpeg (Gyan.FFmpeg) через winget…")
		if err := runWingetInstall(wingetPath, "Gyan.FFmpeg"); err != nil {
			return err
		}
	}
	if needMPV && !checkBinaryInstalled("mpv.exe") {
		status("Установка mpv (shinchiro.mpv) через winget…")
		if err := runWingetInstall(wingetPath, "shinchiro.mpv"); err != nil {
			return err
		}
	}

	status("Поиск установленных компонентов…")
	dirs := findDependencyDirs()
	if len(dirs) > 0 {
		status("Добавление путей ffmpeg/mpv в PATH…")
		addDirsToProcessPath(dirs)
		if err := addDirsToUserPath(dirs); err != nil {
			status(fmt.Sprintf("Не удалось сохранить пользовательский PATH: %v", err))
		}
	}

	if needFFmpeg && (!checkBinaryInstalled("ffmpeg.exe") || !checkBinaryInstalled("ffplay.exe")) {
		return errors.New("ffmpeg/ffplay не найдены после установки (проверьте PATH или установите Gyan.FFmpeg вручную)")
	}
	if needMPV && !checkBinaryInstalled("mpv.exe") {
		return errors.New("mpv не найден после установки (проверьте PATH или установите shinchiro.mpv вручную)")
	}
	status("Необходимые компоненты установлены.")
	return nil
}

func findWingetPath() string {
	if p, err := exec.LookPath("winget.exe"); err == nil {
		return p
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		cand := filepath.Join(local, "Microsoft", "WindowsApps", "winget.exe")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
	}
	return ""
}

func ensureWinget(status func(string)) (string, error) {
	if p := findWingetPath(); p != "" {
		return p, nil
	}
	status("winget не найден — установка App Installer из GitHub…")
	if err := installWingetFromGitHub(); err != nil {
		return "", err
	}
	for i := 0; i < 10; i++ {
		if p := findWingetPath(); p != "" {
			return p, nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return "", errors.New("winget не найден даже после установки App Installer; перезапустите Windows или установите App Installer вручную")
}

func installWingetFromGitHub() error {
	msixPath := filepath.Join(os.TempDir(),
		fmt.Sprintf("Microsoft.DesktopAppInstaller_%d.msixbundle", time.Now().UnixNano()))
	defer os.Remove(msixPath)

	script := `$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12
Invoke-WebRequest -Uri $env:MD_WINGET_URL -OutFile $env:MD_WINGET_MSIX -UseBasicParsing
Add-AppxPackage -Path $env:MD_WINGET_MSIX`
	out, err := runPowerShell(script, map[string]string{
		"MD_WINGET_URL":  wingetMsixBundleURL,
		"MD_WINGET_MSIX": msixPath,
	})
	if err != nil {
		return fmt.Errorf("не удалось установить App Installer (winget): %w: %s",
			err, summarizeCommandOutput(out))
	}
	return nil
}

func runWingetInstall(wingetPath, id string) error {
	out, err := runHiddenCommand(nil, wingetPath,
		"install",
		"--id", id,
		"-e",
		"--silent",
		"--accept-package-agreements",
		"--accept-source-agreements",
	)
	if err == nil {
		return nil
	}
	if isWingetAlreadyInstalled(err, out) {
		return nil
	}
	return fmt.Errorf("winget install %s: %w: %s", id, err, summarizeCommandOutput(out))
}

func isWingetAlreadyInstalled(err error, out string) bool {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// 0x8A15002B — APPINSTALLER_CLI_ERROR_PACKAGE_ALREADY_INSTALLED.
		if uint32(exitErr.ExitCode()) == 0x8A15002B {
			return true
		}
	}
	lower := strings.ToLower(out)
	for _, marker := range []string{
		"already installed",
		"уже установлен",
		"no applicable update",
		"no newer package versions",
		"all files are already installed",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func dependencySearchRoots() []string {
	var roots []string
	seen := make(map[string]bool)
	add := func(root string) {
		root = strings.TrimSpace(root)
		if root == "" {
			return
		}
		cleaned := filepath.Clean(root)
		key := strings.ToLower(cleaned)
		if seen[key] {
			return
		}
		seen[key] = true
		roots = append(roots, cleaned)
	}

	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		add(filepath.Join(local, "Microsoft", "WinGet", "Packages"))
		add(filepath.Join(local, "Microsoft", "WinGet", "Links"))
	}
	add(os.Getenv("ProgramFiles"))
	add(`C:\Program Files`)
	add(os.Getenv("ProgramFiles(x86)"))
	add(`C:\Program Files (x86)`)
	return roots
}

// findDependencyDirs ищет каталоги с ffmpeg.exe/ffplay.exe/mpv.exe в каталогах WinGet и Program Files.
func findDependencyDirs() []string {
	targets := map[string]bool{
		"ffmpeg.exe": true,
		"ffplay.exe": true,
		"mpv.exe":    true,
	}
	seen := make(map[string]bool)
	var dirs []string
	addDir := func(dir string) {
		cleaned := filepath.Clean(dir)
		if cleaned == "" || cleaned == "." {
			return
		}
		key := strings.ToLower(cleaned)
		if seen[key] {
			return
		}
		seen[key] = true
		dirs = append(dirs, cleaned)
	}

	for _, root := range dependencySearchRoots() {
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		rootClean := filepath.Clean(root)
		_ = filepath.WalkDir(rootClean, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if path == rootClean {
					return nil
				}
				if rel, relErr := filepath.Rel(rootClean, path); relErr == nil {
					if strings.Count(rel, string(os.PathSeparator)) >= maxDepSearchDepth {
						return fs.SkipDir
					}
				}
				return nil
			}
			if targets[strings.ToLower(d.Name())] {
				addDir(filepath.Dir(path))
			}
			return nil
		})
	}
	sort.Strings(dirs)
	return dirs
}

func addDirsToProcessPath(dirs []string) {
	parts := filepath.SplitList(os.Getenv("PATH"))
	seen := make(map[string]bool, len(parts)+len(dirs))
	cleanParts := make([]string, 0, len(parts)+len(dirs))
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			continue
		}
		key := strings.ToLower(filepath.Clean(p))
		if seen[key] {
			continue
		}
		seen[key] = true
		cleanParts = append(cleanParts, p)
	}
	added := false
	for _, d := range dirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		key := strings.ToLower(filepath.Clean(d))
		if seen[key] {
			continue
		}
		seen[key] = true
		cleanParts = append(cleanParts, d)
		added = true
	}
	if added {
		_ = os.Setenv("PATH", strings.Join(cleanParts, string(os.PathListSeparator)))
	}
}

func addDirsToUserPath(dirs []string) error {
	if len(dirs) == 0 {
		return nil
	}
	script := `$ErrorActionPreference = 'Stop'
$dirs = ($env:MD_DEPS_DIRS -split ';') | Where-Object { $_ }
$cur = [Environment]::GetEnvironmentVariable('Path', 'User')
$parts = @()
if ($cur) { $parts = @($cur -split ';' | Where-Object { $_ }) }
foreach ($d in $dirs) {
  $dd = $d.TrimEnd('\')
  $exists = $false
  foreach ($p in $parts) {
    if ($p.TrimEnd('\') -ieq $dd) { $exists = $true; break }
  }
  if (-not $exists) { $parts += $d }
}
[Environment]::SetEnvironmentVariable('Path', ($parts -join ';'), 'User')`
	out, err := runPowerShell(script, map[string]string{
		"MD_DEPS_DIRS": strings.Join(dirs, ";"),
	})
	if err != nil {
		return fmt.Errorf("%w: %s", err, summarizeCommandOutput(out))
	}
	return nil
}

func runPowerShell(script string, extraEnv map[string]string) (string, error) {
	env := os.Environ()
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	return runHiddenCommand(env, "powershell.exe",
		"-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-Command", script)
}

func runHiddenCommand(env []string, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	if env != nil {
		cmd.Env = env
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func summarizeCommandOutput(out string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return ""
	}
	const maxLen = 600
	if len(out) > maxLen {
		out = out[len(out)-maxLen:]
	}
	return strings.ReplaceAll(out, "\r\n", "\n")
}

// ---------- UI: подтверждение и установка компонентов ----------

func depsConfirmationMessage(featureTitle string, missingFFmpeg, missingMPV bool) string {
	feature := strings.TrimSpace(featureTitle)
	if feature == "" {
		feature = "этой функции"
	} else {
		runes := []rune(feature)
		runes[0] = unicode.ToLower(runes[0])
		feature = string(runes)
	}
	switch {
	case missingFFmpeg && missingMPV:
		return fmt.Sprintf("Для %s требуются ffmpeg и mpv. Установить автоматически?", feature)
	case missingMPV:
		return fmt.Sprintf("Для %s требуется плеер mpv. Установить автоматически?", feature)
	default:
		return fmt.Sprintf("Для %s требуется ffmpeg. Установить автоматически?", feature)
	}
}

// ensureDependencies проверяет нужные компоненты перед запуском функции.
// Если всё установлено — возвращает true. Иначе показывает подтверждение
// и после согласия запускает установку в фоне; по успеху вызывает onReady в UI-потоке.
func (a *App) ensureDependencies(needFFmpeg, needMPV bool, featureTitle string, onReady func()) bool {
	missingFFmpeg, missingMPV := missingDependencyFlags(needFFmpeg, needMPV)
	if !missingFFmpeg && !missingMPV {
		return true
	}
	if a.closing.Load() || a.depsBusy.Load() {
		return false
	}

	msg := depsConfirmationMessage(featureTitle, missingFFmpeg, missingMPV)
	title := strings.TrimSpace(featureTitle)
	if title == "" {
		title = "Не хватает компонентов"
	}
	label := widget.NewLabel(msg)
	label.Wrapping = fyne.TextWrapWord
	dlg := dialog.NewCustomConfirm(title, "Установить", "Отмена", label, func(ok bool) {
		if !ok || a.closing.Load() {
			return
		}
		a.installDependenciesWithProgress(missingFFmpeg, missingMPV, onReady)
	}, a.uiParent())
	dlg.Show()
	return false
}

// installDependenciesWithProgress показывает окно прогресса и ставит недостающие компоненты в фоне.
func (a *App) installDependenciesWithProgress(needFFmpeg, needMPV bool, onDone func()) {
	if a.closing.Load() {
		return
	}
	if !a.depsBusy.CompareAndSwap(false, true) {
		dialog.ShowInformation("Установка компонентов", "Установка компонентов уже выполняется.", a.uiParent())
		return
	}
	status := widget.NewLabel("Подготовка к установке…")
	status.Wrapping = fyne.TextWrapWord
	bar := widget.NewProgressBarInfinite()
	prog := dialog.NewCustomWithoutButtons(
		"Установка компонентов",
		container.NewVBox(status, bar),
		a.uiParent(),
	)
	prog.Show()

	go func() {
		err := installMissingDeps(needFFmpeg, needMPV, func(msg string) {
			fyne.Do(func() {
				if a.closing.Load() {
					return
				}
				status.SetText(msg)
			})
		})
		a.depsBusy.Store(false)
		fyne.Do(func() {
			prog.Hide()
			if a.closing.Load() {
				return
			}
			if err != nil {
				dialog.ShowError(fmt.Errorf("Не удалось установить недостающие компоненты: %w", err), a.uiParent())
				return
			}
			if onDone != nil {
				onDone()
			}
		})
	}()
}

// installMissingDependenciesFromSettings устанавливает всё, чего не хватает для стрима и просмотра.
func (a *App) installMissingDependenciesFromSettings(onDone func()) {
	missingFFmpeg, missingMPV := missingDependencyFlags(true, true)
	if !missingFFmpeg && !missingMPV {
		dialog.ShowInformation("Компоненты", "ffmpeg и mpv уже установлены.", a.uiParent())
		return
	}
	a.installDependenciesWithProgress(missingFFmpeg, missingMPV, onDone)
}

func dependencyInstalledLabel(ok bool) string {
	if ok {
		return "установлен"
	}
	return "не найден"
}

func dependencyStatusText(ffmpegOK, mpvOK bool) (string, string) {
	return "ffmpeg: " + dependencyInstalledLabel(ffmpegOK),
		"mpv: " + dependencyInstalledLabel(mpvOK)
}

func checkFFmpegInstalled() bool {
	return checkBinaryInstalled("ffmpeg.exe") && checkBinaryInstalled("ffplay.exe")
}
