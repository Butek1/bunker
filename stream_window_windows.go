//go:build windows

package main

import (
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const mpvGeometryPollInterval = 750 * time.Millisecond

var (
	dwmapiDLL = syscall.NewLazyDLL("dwmapi.dll")

	procDwmGetWindowAttribute    = dwmapiDLL.NewProc("DwmGetWindowAttribute")
	procGetWindowThreadProcessId = user32DLL.NewProc("GetWindowThreadProcessId")
	procGetClientRect            = user32DLL.NewProc("GetClientRect")
)

const dwmwaExtendedFrameBounds = 9

var (
	streamGeomWinMu       sync.Mutex
	streamGeomTargetPID   uint32
	streamGeomFoundHWND   uintptr
	streamGeomEnumWindows = syscall.NewCallback(func(hwnd, lParam uintptr) uintptr {
		if visible, _, _ := procIsWindowVisible.Call(hwnd); visible == 0 {
			return 1
		}
		var pid uint32
		procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid != streamGeomTargetPID {
			return 1
		}
		if windowTitle(hwnd) == "" {
			return 1
		}
		streamGeomFoundHWND = hwnd
		return 0
	})
)

// findVisibleWindowByPID находит видимое окно верхнего уровня указанного процесса.
func findVisibleWindowByPID(pid int) uintptr {
	if pid <= 0 {
		return 0
	}
	streamGeomWinMu.Lock()
	defer streamGeomWinMu.Unlock()
	streamGeomTargetPID = uint32(pid)
	streamGeomFoundHWND = 0
	_, _, _ = procEnumWindows.Call(streamGeomEnumWindows, 0)
	return streamGeomFoundHWND
}

// streamMPVWindowGeometry возвращает геометрию окна mpv в формате --geometry:
// "WxH+X+Y", где WxH — размер клиентской области, а X/Y — левый верхний угол
// видимой рамки окна (как их понимает сам mpv при разборе --geometry).
func streamMPVWindowGeometry(pid int) (string, bool) {
	hwnd := findVisibleWindowByPID(pid)
	if hwnd == 0 {
		return "", false
	}
	if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
		return "", false
	}
	var client winRect
	if ok, _, _ := procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&client))); ok == 0 {
		return "", false
	}
	w := int(client.Right - client.Left)
	h := int(client.Bottom - client.Top)
	if w <= 100 || h <= 100 {
		return "", false
	}

	var frame winRect
	hr, _, _ := procDwmGetWindowAttribute.Call(
		hwnd, dwmwaExtendedFrameBounds,
		uintptr(unsafe.Pointer(&frame)), uintptr(unsafe.Sizeof(frame)),
	)
	if hr != 0 {
		if ok, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&frame))); ok == 0 {
			return "", false
		}
	}
	return fmt.Sprintf("%dx%d%+d%+d", w, h, int(frame.Left), int(frame.Top)), true
}

// watchMPVWindowGeometry периодически опрашивает геометрию окна mpv по PID
// и вызывает onChange при изменении. Завершается при закрытии done.
func watchMPVWindowGeometry(pid int, done <-chan struct{}, onChange func(string)) {
	ticker := time.NewTicker(mpvGeometryPollInterval)
	defer ticker.Stop()
	last := ""
	check := func() bool {
		geom, ok := streamMPVWindowGeometry(pid)
		if !ok || geom == last {
			return false
		}
		last = geom
		if onChange != nil {
			onChange(geom)
		}
		return true
	}
	for {
		check()
		select {
		case <-done:
			return
		case <-ticker.C:
		}
	}
}
