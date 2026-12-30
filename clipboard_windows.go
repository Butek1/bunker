//go:build windows

package main

import (
	"bytes"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const (
	cfDIB             = 8
	cfHDROP           = 15
	cfDIBV5           = 17
	maxClipboardBytes = 256 << 20
)

var (
	clipUser32DLL  = syscall.NewLazyDLL("user32.dll")
	clipKernel32   = syscall.NewLazyDLL("kernel32.dll")
	clipShell32DLL = syscall.NewLazyDLL("shell32.dll")

	procOpenClipboard              = clipUser32DLL.NewProc("OpenClipboard")
	procCloseClipboard             = clipUser32DLL.NewProc("CloseClipboard")
	procGetClipboardData           = clipUser32DLL.NewProc("GetClipboardData")
	procIsClipboardFormatAvailable = clipUser32DLL.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormatW   = clipUser32DLL.NewProc("RegisterClipboardFormatW")
	procGlobalLock                 = clipKernel32.NewProc("GlobalLock")
	procGlobalUnlock               = clipKernel32.NewProc("GlobalUnlock")
	procGlobalSize                 = clipKernel32.NewProc("GlobalSize")
	procRtlMoveMemory              = clipKernel32.NewProc("RtlMoveMemory")
	procDragQueryFileW             = clipShell32DLL.NewProc("DragQueryFileW")
)

var pngClipboardSignature = []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}

// readClipboardPaste читает из системного буфера список файлов (CF_HDROP)
// или изображение (PNG / DIB). Вызывается из UI-потока; сырые данные только
// копируются, тяжёлое декодирование выполняется позже в фоновой горутине.
func readClipboardPaste() (clipboardPasteData, bool) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if !openClipboardRetry() {
		return clipboardPasteData{}, false
	}
	defer procCloseClipboard.Call()

	if files := readClipboardFilesLocked(); len(files) > 0 {
		return clipboardPasteData{FilePaths: files}, true
	}
	if pngFmt := clipboardPNGFormatID(); pngFmt != 0 {
		if avail, _, _ := procIsClipboardFormatAvailable.Call(pngFmt); avail != 0 {
			data := clipboardBytesLocked(pngFmt)
			if len(data) >= len(pngClipboardSignature) && bytes.HasPrefix(data, pngClipboardSignature) {
				return clipboardPasteData{ImageData: data, ImagePNG: true}, true
			}
		}
	}
	for _, format := range []uintptr{cfDIBV5, cfDIB} {
		if avail, _, _ := procIsClipboardFormatAvailable.Call(format); avail == 0 {
			continue
		}
		if data := clipboardBytesLocked(format); len(data) >= 40 {
			return clipboardPasteData{ImageData: data}, true
		}
	}
	return clipboardPasteData{}, false
}

func openClipboardRetry() bool {
	for attempt := 0; attempt < 4; attempt++ {
		if ok, _, _ := procOpenClipboard.Call(0); ok != 0 {
			return true
		}
		if attempt < 3 {
			time.Sleep(5 * time.Millisecond)
		}
	}
	return false
}

func clipboardPNGFormatID() uintptr {
	name, err := syscall.UTF16PtrFromString("PNG")
	if err != nil {
		return 0
	}
	id, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(name)))
	return id
}

func clipboardBytesLocked(format uintptr) []byte {
	h, _, _ := procGetClipboardData.Call(format)
	if h == 0 {
		return nil
	}
	size, _, _ := procGlobalSize.Call(h)
	if size == 0 || size > maxClipboardBytes {
		return nil
	}
	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		return nil
	}
	defer procGlobalUnlock.Call(h)
	data := make([]byte, int(size))
	procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&data[0])), ptr, size)
	return data
}

func readClipboardFilesLocked() []string {
	if avail, _, _ := procIsClipboardFormatAvailable.Call(cfHDROP); avail == 0 {
		return nil
	}
	h, _, _ := procGetClipboardData.Call(cfHDROP)
	if h == 0 {
		return nil
	}
	count, _, _ := procDragQueryFileW.Call(h, 0xFFFFFFFF, 0, 0)
	if count == 0 {
		return nil
	}
	// Читаем на один элемент больше лимита, чтобы отличить превышение
	// и сообщить пользователю вместо запуска сотен параллельных отправок.
	if count > maxAttachmentBatch {
		count = maxAttachmentBatch + 1
	}
	files := make([]string, 0, int(count))
	for i := uintptr(0); i < count; i++ {
		n, _, _ := procDragQueryFileW.Call(h, i, 0, 0)
		if n == 0 {
			continue
		}
		buf := make([]uint16, int(n)+1)
		got, _, _ := procDragQueryFileW.Call(h, i, uintptr(unsafe.Pointer(&buf[0])), n+1)
		if got == 0 {
			continue
		}
		if p := syscall.UTF16ToString(buf[:got]); p != "" {
			files = append(files, p)
		}
	}
	return files
}
