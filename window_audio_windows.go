//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	waVirtualAudioDeviceProcessLoopback = `VAD\Process_Loopback`
	waActivationTypeProcessLoopback     = 1
	waProcessLoopbackIncludeTree        = 0

	waShareModeShared        = 0
	waStreamFlagsLoopback    = 0x00020000
	waStreamFlagsEvent       = 0x00040000
	waStreamFlagsAutoConvert = 0x80000000
	waCaptureFormatPCM       = 1 // WAVE_FORMAT_PCM
	waCaptureChannels        = 2
	waCaptureSampleRate      = 48000
	waCaptureBitsPerSample   = 16
	waCaptureBlockAlign      = waCaptureChannels * waCaptureBitsPerSample / 8

	waBufferFlagSilent = 0x2 // AUDCLNT_BUFFERFLAGS_SILENT

	waVTBlob         = 65
	waErrorNoIface   = 0x80004002
	waErrorPending   = 997
	waPipeConnected  = 535
	waWaitObject0    = 0
	waWaitObject1    = 1
	waWaitFailed     = 0xFFFFFFFF
	waPipeAccessOut  = 0x00000002
	waFileFlagOverl  = 0x40000000
	waPipeTypeByte   = 0x00000000
	waPipeReadByte   = 0x00000000
	waPipeWait       = 0x00000000
	waPipeBufferSize = 64 * 1024
)

var (
	waMmdevapiDLL = syscall.NewLazyDLL("mmdevapi.dll")
	waOle32DLL    = syscall.NewLazyDLL("ole32.dll")
	waKernel32DLL = syscall.NewLazyDLL("kernel32.dll")

	waProcActivateAudioInterfaceAsync = waMmdevapiDLL.NewProc("ActivateAudioInterfaceAsync")
	waProcCoInitializeEx              = waOle32DLL.NewProc("CoInitializeEx")
	waProcCoUninitialize              = waOle32DLL.NewProc("CoUninitialize")

	waProcCreateNamedPipeW       = waKernel32DLL.NewProc("CreateNamedPipeW")
	waProcConnectNamedPipe       = waKernel32DLL.NewProc("ConnectNamedPipe")
	waProcCreateEventW           = waKernel32DLL.NewProc("CreateEventW")
	waProcSetEvent               = waKernel32DLL.NewProc("SetEvent")
	waProcResetEvent             = waKernel32DLL.NewProc("ResetEvent")
	waProcWaitForMultipleObjects = waKernel32DLL.NewProc("WaitForMultipleObjects")
	waProcCancelIoEx             = waKernel32DLL.NewProc("CancelIoEx")
	waProcGetOverlappedResult    = waKernel32DLL.NewProc("GetOverlappedResult")
	waProcWriteFile              = waKernel32DLL.NewProc("WriteFile")
	waProcCloseHandle            = waKernel32DLL.NewProc("CloseHandle")
)

var (
	waIIDUnknown        = wgcGUID{0x00000000, 0x0000, 0x0000, [8]byte{0xc0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x46}}
	waIIDIAudioClient   = wgcGUID{0x1cb9ad4c, 0xdbfa, 0x4c32, [8]byte{0xb1, 0x78, 0xc2, 0xf5, 0x68, 0xa7, 0x03, 0xb2}}
	waIIDIAudioCapture  = wgcGUID{0xc8adbd64, 0xe71e, 0x48a0, [8]byte{0xa4, 0xde, 0x18, 0x5c, 0x39, 0x5c, 0xd3, 0x17}}
	waIIDCompletionHndl = wgcGUID{0x41d949ab, 0x9862, 0x444a, [8]byte{0x80, 0xf6, 0xc2, 0x61, 0x33, 0x4d, 0xa5, 0xeb}}
	waIIDIAgileObject   = wgcGUID{0x94ea2b94, 0xe9cc, 0x49e0, [8]byte{0xc0, 0xff, 0xee, 0x64, 0xca, 0x8f, 0x5b, 0x90}}
)

var waPipeSeq atomic.Uint64

// windowAudioCapture — запущенный захват звука окна через WASAPI Process
// Loopback с записью PCM в именованный канал для ffmpeg.
type windowAudioCapture struct {
	pipePath string
	stopOnce sync.Once
	stopFn   func()
}

func (c *windowAudioCapture) PipePath() string {
	if c == nil {
		return ""
	}
	return c.pipePath
}

func (c *windowAudioCapture) Stop() {
	if c == nil {
		return
	}
	c.stopOnce.Do(func() {
		if c.stopFn != nil {
			c.stopFn()
		}
	})
}

// findWindowPIDByTitle возвращает PID процесса видимого окна по заголовку.
func findWindowPIDByTitle(title string) uint32 {
	hwnd := findWindowByTitle(title)
	if hwnd == 0 {
		return 0
	}
	var pid uint32
	if ok, _, _ := procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid))); ok == 0 {
		return 0
	}
	return pid
}

func windowAudioPipePath(pid uint32) string {
	id := waPipeSeq.Add(1)
	return fmt.Sprintf(`\\.\pipe\bunker_win_audio_%d_%d`, pid, id)
}

// waActivationParams повторяет AUDIOCLIENT_ACTIVATION_PARAMS (12 байт).
type waActivationParams struct {
	ActivationType      uint32
	TargetProcessID     uint32
	ProcessLoopbackMode uint32
}

// waPropVariant повторяет PROPVARIANT для VT_BLOB (24 байта на x64).
type waPropVariant struct {
	VT        uint16
	Reserved1 uint16
	Reserved2 uint16
	Reserved3 uint16
	CbSize    uint32
	_         uint32
	PBlobData unsafe.Pointer
}

type waWaveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CbSize         uint16
}

type waOverlapped struct {
	Internal     uintptr
	InternalHigh uintptr
	Offset       uint32
	OffsetHigh   uint32
	HEvent       uintptr
}

// waActivationHandler реализует IActivateAudioInterfaceCompletionHandler
// как COM-объект с собственной vtable в памяти Go.
type waActivationHandler struct {
	vtbl         unsafe.Pointer // обязательно первое поле для COM this
	refs         int32
	done         chan struct{}
	closeOnce    sync.Once
	abandoned    bool
	resultHR     uintptr
	interfacePtr unsafe.Pointer
	mu           sync.Mutex
}

type waActivationHandlerVtbl struct {
	QueryInterface    uintptr
	AddRef            uintptr
	Release           uintptr
	ActivateCompleted uintptr
}

var waActivationHandlerVtblData = waActivationHandlerVtbl{
	QueryInterface:    syscall.NewCallback(waHandlerQueryInterface),
	AddRef:            syscall.NewCallback(waHandlerAddRef),
	Release:           syscall.NewCallback(waHandlerRelease),
	ActivateCompleted: syscall.NewCallback(waHandlerActivateCompleted),
}

var waActivationHandlers sync.Map // uintptr(this) -> *waActivationHandler

// waPointerFromUintptr восстанавливает сохранённый C-указатель из uintptr
// без прямого преобразования uintptr -> unsafe.Pointer.
func waPointerFromUintptr(v uintptr) unsafe.Pointer {
	if v == 0 {
		return nil
	}
	var p unsafe.Pointer
	*(*uintptr)(unsafe.Pointer(&p)) = v
	return p
}

func waActivationHandlerByPtr(this uintptr) *waActivationHandler {
	if v, ok := waActivationHandlers.Load(this); ok {
		if h, ok := v.(*waActivationHandler); ok {
			return h
		}
	}
	return nil
}

func waHandlerQueryInterface(this, riid, ppv uintptr) uintptr {
	if ppv == 0 {
		return 0x80004003 // E_POINTER
	}
	if riid != 0 {
		guid := *(*wgcGUID)(waPointerFromUintptr(riid))
		if guid != waIIDUnknown && guid != waIIDCompletionHndl && guid != waIIDIAgileObject {
			*(*uintptr)(waPointerFromUintptr(ppv)) = 0
			return waErrorNoIface
		}
	}
	*(*uintptr)(waPointerFromUintptr(ppv)) = this
	waHandlerAddRef(this)
	return 0
}

func waHandlerAddRef(this uintptr) uintptr {
	h := waActivationHandlerByPtr(this)
	if h == nil {
		return 0
	}
	n := atomic.AddInt32(&h.refs, 1)
	if n < 0 {
		n = 0
	}
	return uintptr(n)
}

func waHandlerRelease(this uintptr) uintptr {
	h := waActivationHandlerByPtr(this)
	if h == nil {
		return 0
	}
	n := atomic.AddInt32(&h.refs, -1)
	if n <= 0 {
		waActivationHandlers.Delete(this)
		return 0
	}
	return uintptr(n)
}

func waHandlerActivateCompleted(this, operation uintptr) uintptr {
	h := waActivationHandlerByPtr(this)
	if h == nil {
		return 0
	}
	var (
		activateHR uintptr
		iface      unsafe.Pointer
	)
	hr := wgcVtblCall(waPointerFromUintptr(operation), 3,
		uintptr(unsafe.Pointer(&activateHR)),
		uintptr(unsafe.Pointer(&iface)),
	)
	if wgcFailed(hr) {
		activateHR = hr
		if iface != nil {
			wgcRelease(&iface)
		}
		iface = nil
	}

	h.mu.Lock()
	if h.abandoned {
		h.mu.Unlock()
		if iface != nil {
			wgcRelease(&iface)
		}
	} else {
		h.resultHR = activateHR
		h.interfacePtr = iface
		h.mu.Unlock()
	}
	h.closeOnce.Do(func() { close(h.done) })
	return 0
}

// waActivateProcessLoopback создаёт IAudioClient для захвата звука процесса
// PID и всех его дочерних процессов. Должно вызываться на MTA-потоке.
func waActivateProcessLoopback(pid uint32) (unsafe.Pointer, error) {
	// params и pv должны оставаться на неподвижном участке памяти: Windows
	// может обращаться к PROPVARIANT асинхронно во время активации.
	params := &waActivationParams{
		ActivationType:      waActivationTypeProcessLoopback,
		TargetProcessID:     pid,
		ProcessLoopbackMode: waProcessLoopbackIncludeTree,
	}
	pv := &waPropVariant{
		VT:        waVTBlob,
		CbSize:    uint32(unsafe.Sizeof(*params)),
		PBlobData: unsafe.Pointer(params),
	}
	devicePath, err := syscall.UTF16PtrFromString(waVirtualAudioDeviceProcessLoopback)
	if err != nil {
		return nil, err
	}

	h := &waActivationHandler{
		vtbl: unsafe.Pointer(&waActivationHandlerVtblData),
		refs: 1,
		done: make(chan struct{}),
	}
	handlerKey := uintptr(unsafe.Pointer(h))
	waActivationHandlers.Store(handlerKey, h)

	var operation unsafe.Pointer
	hr, _, _ := waProcActivateAudioInterfaceAsync.Call(
		uintptr(unsafe.Pointer(devicePath)),
		uintptr(unsafe.Pointer(&waIIDIAudioClient)),
		uintptr(unsafe.Pointer(pv)),
		handlerKey,
		uintptr(unsafe.Pointer(&operation)),
	)
	if wgcFailed(hr) {
		waHandlerRelease(handlerKey)
		runtime.KeepAlive(devicePath)
		runtime.KeepAlive(params)
		runtime.KeepAlive(pv)
		return nil, wgcHRESULTError("ActivateAudioInterfaceAsync", hr)
	}

	timer := time.NewTimer(5 * time.Second)
	timedOut := false
	select {
	case <-h.done:
		timer.Stop()
	case <-timer.C:
		timedOut = true
	}
	runtime.KeepAlive(devicePath)
	runtime.KeepAlive(params)
	runtime.KeepAlive(pv)

	if timedOut {
		h.mu.Lock()
		h.abandoned = true
		iface := h.interfacePtr
		h.interfacePtr = nil
		h.mu.Unlock()
		if iface != nil {
			wgcRelease(&iface)
		}
		if operation != nil {
			wgcRelease(&operation)
		}
		waHandlerRelease(handlerKey)
		return nil, errors.New("ActivateAudioInterfaceAsync: превышено время ожидания")
	}

	if operation != nil {
		wgcRelease(&operation)
	}
	h.mu.Lock()
	resultHR := h.resultHR
	audioClient := h.interfacePtr
	h.interfacePtr = nil
	h.mu.Unlock()
	waHandlerRelease(handlerKey)
	if wgcFailed(resultHR) {
		if audioClient != nil {
			wgcRelease(&audioClient)
		}
		return nil, wgcHRESULTError("ActivateAudioInterfaceAsync", resultHR)
	}
	if audioClient == nil {
		return nil, errors.New("ActivateAudioInterfaceAsync не вернул IAudioClient")
	}
	return audioClient, nil
}

func waCloseHandle(h uintptr) {
	if h != 0 {
		_, _, _ = waProcCloseHandle.Call(h)
	}
}

func waCreateEvent(manualReset, initialState bool) (uintptr, error) {
	manual := uintptr(0)
	if manualReset {
		manual = 1
	}
	initial := uintptr(0)
	if initialState {
		initial = 1
	}
	r, _, e := waProcCreateEventW.Call(0, manual, initial, 0)
	if r == 0 {
		return 0, fmt.Errorf("CreateEventW: %v", e)
	}
	return r, nil
}

func waSetEvent(h uintptr) {
	if h != 0 {
		_, _, _ = waProcSetEvent.Call(h)
	}
}

func waResetEvent(h uintptr) {
	if h != 0 {
		_, _, _ = waProcResetEvent.Call(h)
	}
}

func waIsErrno(err error, code syscall.Errno) bool {
	errno, ok := err.(syscall.Errno)
	return ok && errno == code
}

func waWaitTwo(first, second uintptr, timeout uint32) (uint32, error) {
	handles := [2]uintptr{first, second}
	r, _, e := waProcWaitForMultipleObjects.Call(
		2,
		uintptr(unsafe.Pointer(&handles[0])),
		0,
		uintptr(timeout),
	)
	if uint32(r) == waWaitFailed {
		return waWaitFailed, fmt.Errorf("WaitForMultipleObjects: %v", e)
	}
	return uint32(r), nil
}

func waCreateNamedPipe(path string) (uintptr, error) {
	namePtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	r, _, e := waProcCreateNamedPipeW.Call(
		uintptr(unsafe.Pointer(namePtr)),
		waPipeAccessOut|waFileFlagOverl,
		waPipeTypeByte|waPipeReadByte|waPipeWait,
		1,
		waPipeBufferSize,
		0,
		0,
		0,
	)
	runtime.KeepAlive(namePtr)
	if r == ^uintptr(0) {
		return 0, fmt.Errorf("CreateNamedPipeW: %v", e)
	}
	return r, nil
}

func waCancelOverlapped(pipe uintptr, ov *waOverlapped) {
	_, _, _ = waProcCancelIoEx.Call(pipe, uintptr(unsafe.Pointer(ov)))
	var transferred uint32
	_, _, _ = waProcGetOverlappedResult.Call(
		pipe,
		uintptr(unsafe.Pointer(ov)),
		uintptr(unsafe.Pointer(&transferred)),
		1,
	)
}

func waPipeConnect(pipe, ovEvent, stopEvent uintptr) error {
	waResetEvent(ovEvent)
	// ov выделяется в куче: Windows держит указатель на структуру до
	// завершения асинхронной операции, а стек горутины может переместиться.
	ov := &waOverlapped{HEvent: ovEvent}
	r, _, e := waProcConnectNamedPipe.Call(pipe, uintptr(unsafe.Pointer(ov)))
	if r != 0 {
		return nil
	}
	if waIsErrno(e, waPipeConnected) {
		return nil
	}
	if !waIsErrno(e, waErrorPending) {
		return fmt.Errorf("ConnectNamedPipe: %v", e)
	}
	idx, waitErr := waWaitTwo(stopEvent, ovEvent, waWaitFailed)
	if waitErr != nil {
		waCancelOverlapped(pipe, ov)
		return waitErr
	}
	if idx == waWaitObject0 {
		waCancelOverlapped(pipe, ov)
		return errors.New("захват звука остановлен")
	}
	var transferred uint32
	res, _, ge := waProcGetOverlappedResult.Call(
		pipe,
		uintptr(unsafe.Pointer(ov)),
		uintptr(unsafe.Pointer(&transferred)),
		0,
	)
	if res == 0 {
		return fmt.Errorf("ConnectNamedPipe: %v", ge)
	}
	return nil
}

func waPipeWriteAll(pipe, ovEvent, stopEvent uintptr, data []byte) error {
	for len(data) > 0 {
		waResetEvent(ovEvent)
		ov := &waOverlapped{HEvent: ovEvent}
		var written uint32
		r, _, e := waProcWriteFile.Call(
			pipe,
			uintptr(unsafe.Pointer(&data[0])),
			uintptr(len(data)),
			uintptr(unsafe.Pointer(&written)),
			uintptr(unsafe.Pointer(ov)),
		)
		if r == 0 {
			if !waIsErrno(e, waErrorPending) {
				return fmt.Errorf("WriteFile(pipe): %v", e)
			}
			idx, waitErr := waWaitTwo(stopEvent, ovEvent, waWaitFailed)
			if waitErr != nil {
				waCancelOverlapped(pipe, ov)
				return waitErr
			}
			if idx == waWaitObject0 {
				waCancelOverlapped(pipe, ov)
				return errors.New("захват звука остановлен")
			}
			var gwritten uint32
			res, _, ge := waProcGetOverlappedResult.Call(
				pipe,
				uintptr(unsafe.Pointer(ov)),
				uintptr(unsafe.Pointer(&gwritten)),
				0,
			)
			if res == 0 {
				return fmt.Errorf("WriteFile(pipe): %v", ge)
			}
			written = gwritten
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		data = data[written:]
	}
	return nil
}

func waPipeWriteSilence(pipe, ovEvent, stopEvent uintptr, total int, zeros []byte) error {
	for total > 0 {
		n := total
		if n > len(zeros) {
			n = len(zeros)
		}
		if err := waPipeWriteAll(pipe, ovEvent, stopEvent, zeros[:n]); err != nil {
			return err
		}
		total -= n
	}
	return nil
}

func waDrainPackets(captureClient unsafe.Pointer, pipe, ovEvent, stopEvent uintptr, blockAlign int, zeros []byte) error {
	for {
		var frames uint32
		hr := wgcVtblCall(captureClient, 5, uintptr(unsafe.Pointer(&frames)))
		if wgcFailed(hr) {
			return wgcHRESULTError("IAudioCaptureClient::GetNextPacketSize", hr)
		}
		if frames == 0 {
			return nil
		}

		var (
			data  unsafe.Pointer
			flags uint32
		)
		hr = wgcVtblCall(captureClient, 3,
			uintptr(unsafe.Pointer(&data)),
			uintptr(unsafe.Pointer(&frames)),
			uintptr(unsafe.Pointer(&flags)),
			0,
			0,
		)
		if wgcFailed(hr) {
			return wgcHRESULTError("IAudioCaptureClient::GetBuffer", hr)
		}

		nbytes := int(frames) * blockAlign
		var writeErr error
		if flags&waBufferFlagSilent != 0 || data == nil {
			writeErr = waPipeWriteSilence(pipe, ovEvent, stopEvent, nbytes, zeros)
		} else {
			buf := unsafe.Slice((*byte)(data), nbytes)
			writeErr = waPipeWriteAll(pipe, ovEvent, stopEvent, buf)
		}
		_ = wgcVtblCall(captureClient, 4, uintptr(frames))
		if writeErr != nil {
			return writeErr
		}
	}
}

func waRunWindowAudioCapture(pid uint32, pipePath string, stopEvent uintptr, initCh chan<- error, done chan<- struct{}) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(done)

	var (
		comInitialized bool
		audioClient    unsafe.Pointer
		captureClient  unsafe.Pointer
		audioEvent     uintptr
		ovEvent        uintptr
		pipeHandle     uintptr
		started        bool
	)
	defer func() {
		if started && audioClient != nil {
			_ = wgcVtblCall(audioClient, 11) // IAudioClient::Stop
		}
		if pipeHandle != 0 {
			waCloseHandle(pipeHandle)
		}
		if ovEvent != 0 {
			waCloseHandle(ovEvent)
		}
		if audioEvent != 0 {
			waCloseHandle(audioEvent)
		}
		wgcRelease(&captureClient)
		wgcRelease(&audioClient)
		if comInitialized {
			_, _, _ = waProcCoUninitialize.Call()
		}
	}()

	hr, _, _ := waProcCoInitializeEx.Call(0, 0) // COINIT_MULTITHREADED
	if wgcFailed(hr) {
		initCh <- wgcHRESULTError("CoInitializeEx", hr)
		return
	}
	comInitialized = true

	var err error
	audioClient, err = waActivateProcessLoopback(pid)
	if err != nil {
		initCh <- err
		return
	}

	format := waWaveFormatEx{
		FormatTag:      waCaptureFormatPCM,
		Channels:       waCaptureChannels,
		SamplesPerSec:  waCaptureSampleRate,
		AvgBytesPerSec: waCaptureSampleRate * waCaptureBlockAlign,
		BlockAlign:     waCaptureBlockAlign,
		BitsPerSample:  waCaptureBitsPerSample,
	}
	const flags = waStreamFlagsLoopback | waStreamFlagsEvent | waStreamFlagsAutoConvert
	hr = wgcVtblCall(audioClient, 3,
		uintptr(waShareModeShared),
		uintptr(flags),
		0,
		0,
		uintptr(unsafe.Pointer(&format)),
		0,
	)
	if wgcFailed(hr) {
		initCh <- wgcHRESULTError("IAudioClient::Initialize", hr)
		return
	}

	var bufferFrames uint32
	hr = wgcVtblCall(audioClient, 4, uintptr(unsafe.Pointer(&bufferFrames)))
	if wgcFailed(hr) {
		initCh <- wgcHRESULTError("IAudioClient::GetBufferSize", hr)
		return
	}

	hr = wgcVtblCall(audioClient, 14,
		uintptr(unsafe.Pointer(&waIIDIAudioCapture)),
		uintptr(unsafe.Pointer(&captureClient)),
	)
	if wgcFailed(hr) || captureClient == nil {
		initCh <- wgcHRESULTError("IAudioClient::GetService(IAudioCaptureClient)", hr)
		return
	}

	audioEvent, err = waCreateEvent(false, false)
	if err != nil {
		initCh <- err
		return
	}
	hr = wgcVtblCall(audioClient, 13, audioEvent) // IAudioClient::SetEventHandle
	if wgcFailed(hr) {
		initCh <- wgcHRESULTError("IAudioClient::SetEventHandle", hr)
		return
	}

	ovEvent, err = waCreateEvent(false, false)
	if err != nil {
		initCh <- err
		return
	}
	pipeHandle, err = waCreateNamedPipe(pipePath)
	if err != nil {
		initCh <- err
		return
	}

	// Инициализация завершена — можно запускать ffmpeg, который откроет pipe.
	initCh <- nil

	if err := waPipeConnect(pipeHandle, ovEvent, stopEvent); err != nil {
		return
	}
	hr = wgcVtblCall(audioClient, 10) // IAudioClient::Start
	if wgcFailed(hr) {
		return
	}
	started = true

	zeros := make([]byte, 4096)
	for {
		idx, waitErr := waWaitTwo(stopEvent, audioEvent, waWaitFailed)
		if waitErr != nil || idx != waWaitObject1 {
			return
		}
		if err := waDrainPackets(captureClient, pipeHandle, ovEvent, stopEvent, waCaptureBlockAlign, zeros); err != nil {
			return
		}
	}
}

// startWindowAudioCapture запускает фоновый захват звука процесса окна.
// При успехе возвращает объект с путём named pipe для ffmpeg и функцией Stop.
func startWindowAudioCapture(pid uint32) (*windowAudioCapture, error) {
	if pid == 0 {
		return nil, errors.New("некорректный PID окна для захвата звука")
	}
	stopEvent, err := waCreateEvent(true, false)
	if err != nil {
		return nil, err
	}
	pipePath := windowAudioPipePath(pid)
	initCh := make(chan error, 1)
	done := make(chan struct{})
	go waRunWindowAudioCapture(pid, pipePath, stopEvent, initCh, done)

	if err := <-initCh; err != nil {
		<-done
		waCloseHandle(stopEvent)
		return nil, err
	}

	return &windowAudioCapture{
		pipePath: pipePath,
		stopFn: func() {
			waSetEvent(stopEvent)
			<-done
			waCloseHandle(stopEvent)
		},
	}, nil
}
