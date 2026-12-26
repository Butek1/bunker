//go:build windows

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// captureSource — источник видео для трансляции экрана.
type captureSource struct {
	ID    string
	Label string
}

// captureMonitor — геометрия подключённого монитора в координатах рабочего стола.
type captureMonitor struct {
	Index  int
	Left   int
	Top    int
	Width  int
	Height int
}

var (
	user32DLL = syscall.NewLazyDLL("user32.dll")

	procEnumDisplayMonitors  = user32DLL.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW      = user32DLL.NewProc("GetMonitorInfoW")
	procEnumWindows          = user32DLL.NewProc("EnumWindows")
	procIsWindowVisible      = user32DLL.NewProc("IsWindowVisible")
	procGetWindowTextLengthW = user32DLL.NewProc("GetWindowTextLengthW")
	procGetWindowTextW       = user32DLL.NewProc("GetWindowTextW")
	procGetWindowRect        = user32DLL.NewProc("GetWindowRect")
	procMonitorFromWindow    = user32DLL.NewProc("MonitorFromWindow")
	procIsIconic             = user32DLL.NewProc("IsIconic")
	procShowWindow           = user32DLL.NewProc("ShowWindow")
)

// captureWindowGeometry — область окна для захвата через ddagrab:
// координаты и размеры относительно выбранного монитора (все значения чётные).
type captureWindowGeometry struct {
	MonitorIndex int
	X            int
	Y            int
	Width        int
	Height       int
}

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type winMonitorInfo struct {
	CbSize    uint32
	RcMonitor winRect
	RcWork    winRect
	DwFlags   uint32
}

// listCaptureMonitors перечисляет подключённые мониторы через WinAPI.
func listCaptureMonitors() []captureMonitor {
	var monitors []captureMonitor
	cb := syscall.NewCallback(func(hMonitor, hdc, lprcMonitor, lParam uintptr) uintptr {
		var mi winMonitorInfo
		mi.CbSize = uint32(unsafe.Sizeof(mi))
		if ok, _, _ := procGetMonitorInfoW.Call(hMonitor, uintptr(unsafe.Pointer(&mi))); ok == 0 {
			return 1
		}
		w := int(mi.RcMonitor.Right - mi.RcMonitor.Left)
		h := int(mi.RcMonitor.Bottom - mi.RcMonitor.Top)
		if w > 0 && h > 0 {
			monitors = append(monitors, captureMonitor{
				Index:  len(monitors),
				Left:   int(mi.RcMonitor.Left),
				Top:    int(mi.RcMonitor.Top),
				Width:  w,
				Height: h,
			})
		}
		return 1
	})
	_, _, _ = procEnumDisplayMonitors.Call(0, 0, cb, 0)
	return monitors
}

// findCaptureMonitor находит монитор по его индексу из списка источников.
func findCaptureMonitor(index int) (captureMonitor, bool) {
	for _, m := range listCaptureMonitors() {
		if m.Index == index {
			return m, true
		}
	}
	return captureMonitor{}, false
}

// isServiceWindowTitle отсекает служебные окна и окна самого Bunker.
func isServiceWindowTitle(title string) bool {
	lower := strings.ToLower(strings.TrimSpace(title))
	switch lower {
	case "program manager", "настройки", "добавить сервер", "изменить сервер",
		"default ime", "msctfime ui":
		return true
	}
	return strings.Contains(lower, "bunker") || strings.Contains(lower, "minidiscord")
}

// windowTitle возвращает заголовок окна или пустую строку.
func windowTitle(hwnd uintptr) string {
	n, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, int(n)+1)
	if copied, _, _ := procGetWindowTextW.Call(
		hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)),
	); copied == 0 {
		return ""
	}
	return strings.TrimSpace(syscall.UTF16ToString(buf))
}

// listCaptureWindowTitles перечисляет заголовки видимых окон верхнего уровня.
func listCaptureWindowTitles() []string {
	seen := make(map[string]bool)
	var titles []string
	cb := syscall.NewCallback(func(hwnd, lParam uintptr) uintptr {
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible == 0 {
			return 1
		}
		title := windowTitle(hwnd)
		if title == "" || isServiceWindowTitle(title) {
			return 1
		}
		key := strings.ToLower(title)
		if seen[key] {
			return 1
		}
		seen[key] = true
		titles = append(titles, title)
		return 1
	})
	_, _, _ = procEnumWindows.Call(cb, 0)
	return titles
}

// findWindowByTitle находит HWND видимого окна с указанным заголовком.
func findWindowByTitle(title string) uintptr {
	title = strings.TrimSpace(title)
	if title == "" {
		return 0
	}
	var found uintptr
	cb := syscall.NewCallback(func(hwnd, lParam uintptr) uintptr {
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible == 0 {
			return 1
		}
		got := windowTitle(hwnd)
		if got == "" || isServiceWindowTitle(got) {
			return 1
		}
		if strings.EqualFold(got, title) {
			found = hwnd
			return 0
		}
		return 1
	})
	_, _, _ = procEnumWindows.Call(cb, 0)
	return found
}

// restoreWindowIfMinimized разворачивает свёрнутое в панель задач окно,
// чтобы Windows Graphics Capture мог начать захват его содержимого.
func restoreWindowIfMinimized(hwnd uintptr) error {
	if hwnd == 0 {
		return errors.New("некорректный дескриптор окна")
	}
	if iconic, _, _ := procIsIconic.Call(hwnd); iconic == 0 {
		return nil
	}
	// SW_RESTORE = 9.
	_, _, _ = procShowWindow.Call(hwnd, 9)
	for i := 0; i < 20; i++ {
		if iconic, _, _ := procIsIconic.Call(hwnd); iconic == 0 {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return errors.New("окно свёрнуто в панель задач — разверните его и повторите запуск стрима")
}

// findCaptureWindowGeometry вычисляет координаты окна относительно его монитора
// через GetWindowRect + MonitorFromWindow и приводит их к чётным значениям,
// пригодным для фильтра crop=W:H:X:Y.
func findCaptureWindowGeometry(title string) (captureWindowGeometry, bool) {
	hwnd := findWindowByTitle(title)
	if hwnd == 0 {
		return captureWindowGeometry{}, false
	}
	var rect winRect
	if ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect))); ok == 0 {
		return captureWindowGeometry{}, false
	}
	// MONITOR_DEFAULTTONEAREST = 2.
	hmon, _, _ := procMonitorFromWindow.Call(hwnd, 2)
	if hmon == 0 {
		return captureWindowGeometry{}, false
	}
	var mi winMonitorInfo
	mi.CbSize = uint32(unsafe.Sizeof(mi))
	if ok, _, _ := procGetMonitorInfoW.Call(hmon, uintptr(unsafe.Pointer(&mi))); ok == 0 {
		return captureWindowGeometry{}, false
	}
	monLeft := int(mi.RcMonitor.Left)
	monTop := int(mi.RcMonitor.Top)
	monRight := int(mi.RcMonitor.Right)
	monBottom := int(mi.RcMonitor.Bottom)
	monW := monRight - monLeft
	monH := monBottom - monTop
	if monW < 2 || monH < 2 {
		return captureWindowGeometry{}, false
	}

	monitorIndex := 0
	for _, m := range listCaptureMonitors() {
		if m.Left == monLeft && m.Top == monTop && m.Width == monW && m.Height == monH {
			monitorIndex = m.Index
			break
		}
	}

	left := maxInt(int(rect.Left), monLeft)
	top := maxInt(int(rect.Top), monTop)
	right := minInt(int(rect.Right), monRight)
	bottom := minInt(int(rect.Bottom), monBottom)
	w := right - left
	h := bottom - top
	if w < 2 || h < 2 {
		return captureWindowGeometry{}, false
	}
	x := evenFloor(left - monLeft)
	y := evenFloor(top - monTop)
	w = evenFloor(w)
	h = evenFloor(h)
	if x+w > monW {
		w = evenFloor(monW - x)
	}
	if y+h > monH {
		h = evenFloor(monH - y)
	}
	if w < 2 || h < 2 {
		return captureWindowGeometry{}, false
	}
	return captureWindowGeometry{
		MonitorIndex: monitorIndex,
		X:            x,
		Y:            y,
		Width:        w,
		Height:       h,
	}, true
}

// windowExistsByTitle проверяет, что видимое окно с указанным заголовком ещё открыто.
func windowExistsByTitle(title string) bool {
	title = strings.TrimSpace(title)
	if title == "" {
		return false
	}
	for _, t := range listCaptureWindowTitles() {
		if strings.EqualFold(t, title) {
			return true
		}
	}
	return false
}

// listCaptureSources возвращает список источников видео для выпадающего списка.
func listCaptureSources() []captureSource {
	out := []captureSource{{
		ID:    StreamSourceDesktop,
		Label: "Весь экран (основной)",
	}}
	for _, m := range listCaptureMonitors() {
		out = append(out, captureSource{
			ID:    fmt.Sprintf("%s%d", StreamSourceMonitorPref, m.Index),
			Label: fmt.Sprintf("Монитор %d (%dx%d)", m.Index+1, m.Width, m.Height),
		})
	}
	for _, title := range listCaptureWindowTitles() {
		out = append(out, captureSource{
			ID:    StreamSourceWindowPref + title,
			Label: "Окно: " + title,
		})
	}
	return out
}

// parseDshowAudioDevices извлекает имена аудиоустройств из вывода
// `ffmpeg -list_devices true -f dshow -i dummy`.
func parseDshowAudioDevices(output string) []string {
	var devices []string
	seen := make(map[string]bool)
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(strings.TrimRight(raw, "\r"))
		idx := strings.Index(line, "(audio)")
		if idx < 0 {
			continue
		}
		before := line[:idx]
		first := strings.Index(before, "\"")
		last := strings.LastIndex(before, "\"")
		if first < 0 || last <= first {
			continue
		}
		name := strings.TrimSpace(before[first+1 : last])
		if name == "" || seen[strings.ToLower(name)] {
			continue
		}
		seen[strings.ToLower(name)] = true
		devices = append(devices, name)
	}
	return devices
}

// listStreamAudioDevices возвращает список dshow-устройств захвата звука.
func listStreamAudioDevices() []string {
	ffmpegPath, err := getBinaryPath("ffmpeg.exe")
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-list_devices", "true", "-f", "dshow", "-i", "dummy")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	_ = cmd.Run()
	return parseDshowAudioDevices(buf.String())
}
