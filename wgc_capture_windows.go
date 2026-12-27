//go:build windows

package main

import (
	"errors"
	"fmt"
	"io"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// wgcGUID — GUID в раскладке Windows (REFIID/REFCLSID).
type wgcGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	wgcIIDGraphicsCaptureItem                = wgcGUID{0x79c3f95b, 0x31f7, 0x4ec2, [8]byte{0xa4, 0x64, 0x63, 0x2e, 0xf5, 0xd3, 0x07, 0x60}}
	wgcIIDGraphicsCaptureItemInterop         = wgcGUID{0x3628e81b, 0x3cac, 0x4c60, [8]byte{0xb7, 0xf4, 0x23, 0xce, 0x0e, 0x0c, 0x33, 0x56}}
	wgcIIDDirect3D11CaptureFramePoolStatics2 = wgcGUID{0x589b103f, 0x6bbc, 0x5df5, [8]byte{0xa9, 0x91, 0x02, 0xe2, 0x8b, 0x3b, 0x66, 0xd5}}
	wgcIIDDirect3DDxgiInterfaceAccess        = wgcGUID{0xa9b3d012, 0x3df2, 0x4ee3, [8]byte{0xb8, 0xd1, 0x86, 0x95, 0xf4, 0x57, 0xd3, 0xc1}}
	wgcIIDID3D11Texture2D                    = wgcGUID{0x6f15aaf2, 0xd208, 0x4e89, [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
	wgcIIDIDXGIDevice                        = wgcGUID{0x54ec77fa, 0x1377, 0x44e6, [8]byte{0x8c, 0x32, 0x88, 0xfd, 0x5f, 0x44, 0xc8, 0x4c}}
	wgcIIDIClosable                          = wgcGUID{0x30d5a829, 0x7fa4, 0x4026, [8]byte{0x83, 0xbb, 0xd7, 0x5b, 0xae, 0x4e, 0xa9, 0x9e}}
	wgcIIDGraphicsCaptureSession3            = wgcGUID{0xf2cdd966, 0x22ae, 0x5ea1, [8]byte{0x95, 0x96, 0x3a, 0x28, 0x93, 0x44, 0xc3, 0xbe}}
)

var (
	combaseDLL = syscall.NewLazyDLL("combase.dll")
	d3d11DLL   = syscall.NewLazyDLL("d3d11.dll")

	procRoInitialize             = combaseDLL.NewProc("RoInitialize")
	procRoUninitialize           = combaseDLL.NewProc("RoUninitialize")
	procRoGetActivationFactory   = combaseDLL.NewProc("RoGetActivationFactory")
	procWindowsCreateString      = combaseDLL.NewProc("WindowsCreateString")
	procWindowsDeleteString      = combaseDLL.NewProc("WindowsDeleteString")
	procD3D11CreateDevice        = d3d11DLL.NewProc("D3D11CreateDevice")
	procDirect3D11FromDXGIDevice = d3d11DLL.NewProc("CreateDirect3D11DeviceFromDXGIDevice")
)

const (
	wgcPixelFormatBGRA   = 87 // DirectXPixelFormat.B8G8R8A8UIntNormalized / DXGI_FORMAT_B8G8R8A8_UNORM
	wgcFrameBufferCount  = 2
	wgcD3D11SDKVersion   = 7
	wgcD3D11CreateBGRA   = 0x20
	wgcD3DDriverHardware = 1
	wgcD3DDriverWARP     = 5
	wgcD3DUsageStaging   = 3
	wgcD3DCPUAccessRead  = 0x20000
	wgcD3DMapRead        = 1
)

type wgcSizeInt32 struct {
	Width  int32
	Height int32
}

type d3d11SampleDesc struct {
	Count   uint32
	Quality uint32
}

type d3d11Texture2DDesc struct {
	Width          uint32
	Height         uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         uint32
	SampleDesc     d3d11SampleDesc
	Usage          uint32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

type d3d11MappedSubresource struct {
	Data       unsafe.Pointer
	RowPitch   uint32
	DepthPitch uint32
}

// wgcVtblCall вызывает метод COM-объекта по индексу в vtable.
// Указатели COM хранятся как unsafe.Pointer, чтобы не делать обратное
// преобразование uintptr -> unsafe.Pointer. Для типовых вызовов (до 5
// аргументов) не создаётся промежуточный срез в куче — аргументы идут на стек.
func wgcVtblCall(obj unsafe.Pointer, index int, args ...uintptr) uintptr {
	if obj == nil {
		return uintptr(0x80004003) // E_POINTER
	}
	vtbl := *(*unsafe.Pointer)(obj)
	fn := *(*uintptr)(unsafe.Add(vtbl, uintptr(index)*unsafe.Sizeof(uintptr(0))))
	o := uintptr(obj)
	var r1 uintptr
	switch len(args) {
	case 0:
		r1, _, _ = syscall.SyscallN(fn, o)
	case 1:
		r1, _, _ = syscall.SyscallN(fn, o, args[0])
	case 2:
		r1, _, _ = syscall.SyscallN(fn, o, args[0], args[1])
	case 3:
		r1, _, _ = syscall.SyscallN(fn, o, args[0], args[1], args[2])
	case 4:
		r1, _, _ = syscall.SyscallN(fn, o, args[0], args[1], args[2], args[3])
	case 5:
		r1, _, _ = syscall.SyscallN(fn, o, args[0], args[1], args[2], args[3], args[4])
	default:
		callArgs := make([]uintptr, 0, len(args)+1)
		callArgs = append(callArgs, o)
		callArgs = append(callArgs, args...)
		r1, _, _ = syscall.SyscallN(fn, callArgs...)
	}
	return r1
}

func wgcFailed(hr uintptr) bool {
	return int32(hr) < 0
}

func wgcHRESULTError(op string, hr uintptr) error {
	return fmt.Errorf("%s: HRESULT 0x%08X", op, uint32(hr))
}

func wgcRelease(obj *unsafe.Pointer) {
	if obj == nil || *obj == nil {
		return
	}
	_ = wgcVtblCall(*obj, 2) // IUnknown::Release
	*obj = nil
}

func wgcCloseCOM(obj unsafe.Pointer) {
	if obj == nil {
		return
	}
	var closable unsafe.Pointer
	hr := wgcVtblCall(obj, 0,
		uintptr(unsafe.Pointer(&wgcIIDIClosable)),
		uintptr(unsafe.Pointer(&closable)),
	)
	if wgcFailed(hr) || closable == nil {
		return
	}
	_ = wgcVtblCall(closable, 6) // IClosable::Close
	wgcRelease(&closable)
}

func wgcQueryInterface(obj unsafe.Pointer, iid *wgcGUID) unsafe.Pointer {
	if obj == nil {
		return nil
	}
	var out unsafe.Pointer
	hr := wgcVtblCall(obj, 0,
		uintptr(unsafe.Pointer(iid)),
		uintptr(unsafe.Pointer(&out)),
	)
	if wgcFailed(hr) {
		return nil
	}
	return out
}

func wgcCreateHString(s string) (uintptr, error) {
	utf16, err := syscall.UTF16FromString(s)
	if err != nil {
		return 0, err
	}
	var hstr uintptr
	hr, _, _ := procWindowsCreateString.Call(
		uintptr(unsafe.Pointer(&utf16[0])),
		uintptr(len(utf16)-1),
		uintptr(unsafe.Pointer(&hstr)),
	)
	if wgcFailed(hr) {
		return 0, wgcHRESULTError("WindowsCreateString", hr)
	}
	return hstr, nil
}

func wgcGetActivationFactory(className string, iid *wgcGUID) (unsafe.Pointer, error) {
	hstr, err := wgcCreateHString(className)
	if err != nil {
		return nil, err
	}
	defer procWindowsDeleteString.Call(hstr)

	var factory unsafe.Pointer
	hr, _, _ := procRoGetActivationFactory.Call(
		hstr,
		uintptr(unsafe.Pointer(iid)),
		uintptr(unsafe.Pointer(&factory)),
	)
	if wgcFailed(hr) || factory == nil {
		return nil, wgcHRESULTError("RoGetActivationFactory("+className+")", hr)
	}
	return factory, nil
}

func wgcCreateD3D11Device(driverType uintptr) (device, context unsafe.Pointer, err error) {
	levels := [4]uint32{0xb100, 0xb000, 0xa100, 0xa000} // 11_1, 11_0, 10_1, 10_0
	var featureLevel uint32
	hr, _, _ := procD3D11CreateDevice.Call(
		0, // adapter
		driverType,
		0, // software
		wgcD3D11CreateBGRA,
		uintptr(unsafe.Pointer(&levels[0])),
		uintptr(len(levels)),
		wgcD3D11SDKVersion,
		uintptr(unsafe.Pointer(&device)),
		uintptr(unsafe.Pointer(&featureLevel)),
		uintptr(unsafe.Pointer(&context)),
	)
	if wgcFailed(hr) {
		return nil, nil, wgcHRESULTError("D3D11CreateDevice", hr)
	}
	if device == nil || context == nil {
		wgcRelease(&context)
		wgcRelease(&device)
		return nil, nil, errors.New("D3D11CreateDevice не создал устройство")
	}
	return device, context, nil
}

func wgcPackSize(width, height int) uintptr {
	return uintptr(uint64(uint32(width)) | uint64(uint32(height))<<32)
}

func wgcNormalizeFPS(fps int) int {
	if fps < 1 {
		return 30
	}
	if fps > 60 {
		return 60
	}
	return fps
}

// startWindowWGCStream запускает нативный захват окна Windows Graphics Capture
// API и пишет сырые кадры BGRA (width*height*4 байт) в out.
// При успехе владение out переходит захвату: stop() закрывает out и освобождает
// COM/D3D11-ресурсы. При ошибке out тоже закрывается.
func startWindowWGCStream(hwnd uintptr, fps int, out io.WriteCloser) (stop func(), width, height int, err error) {
	if hwnd == 0 {
		_ = out.Close()
		return nil, 0, 0, errors.New("некорректный дескриптор окна для WGC")
	}
	if out == nil {
		return nil, 0, 0, errors.New("не задан поток вывода кадров WGC")
	}
	fps = wgcNormalizeFPS(fps)

	if err := restoreWindowIfMinimized(hwnd); err != nil {
		_ = out.Close()
		return nil, 0, 0, err
	}

	type wgcInitResult struct {
		width  int
		height int
		err    error
	}
	initCh := make(chan wgcInitResult, 1)
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})

	var closeOutOnce sync.Once
	closeOut := func() {
		closeOutOnce.Do(func() { _ = out.Close() })
	}

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()

		var (
			roInitialized bool
			item          unsafe.Pointer
			winrtDevice   unsafe.Pointer
			pool          unsafe.Pointer
			session       unsafe.Pointer
			device        unsafe.Pointer
			context       unsafe.Pointer
			staging       unsafe.Pointer
		)
		cleanup := func() {
			wgcRelease(&staging)
			wgcCloseCOM(session)
			wgcRelease(&session)
			wgcCloseCOM(pool)
			wgcRelease(&pool)
			wgcRelease(&item)
			wgcRelease(&context)
			wgcRelease(&device)
			wgcRelease(&winrtDevice)
			if roInitialized {
				_, _, _ = procRoUninitialize.Call()
			}
		}
		fail := func(initErr error) {
			cleanup()
			closeOut()
			initCh <- wgcInitResult{err: initErr}
			close(doneCh)
		}

		hr, _, _ := procRoInitialize.Call(1) // RO_INIT_MULTITHREADED
		if wgcFailed(hr) {
			fail(wgcHRESULTError("RoInitialize", hr))
			return
		}
		roInitialized = true

		// D3D11-устройство с поддержкой BGRA (нужно WGC).
		var d3dErr error
		device, context, d3dErr = wgcCreateD3D11Device(wgcD3DDriverHardware)
		if d3dErr != nil {
			device, context, d3dErr = wgcCreateD3D11Device(wgcD3DDriverWARP)
		}
		if d3dErr != nil {
			fail(fmt.Errorf("не удалось создать D3D11-устройство для WGC: %w", d3dErr))
			return
		}

		dxgiDevice := wgcQueryInterface(device, &wgcIIDIDXGIDevice)
		if dxgiDevice == nil {
			fail(errors.New("D3D11-устройство не поддерживает IDXGIDevice для WGC"))
			return
		}
		hr, _, _ = procDirect3D11FromDXGIDevice.Call(
			uintptr(dxgiDevice),
			uintptr(unsafe.Pointer(&winrtDevice)),
		)
		wgcRelease(&dxgiDevice)
		if wgcFailed(hr) || winrtDevice == nil {
			fail(wgcHRESULTError("CreateDirect3D11DeviceFromDXGIDevice", hr))
			return
		}

		// IGraphicsCaptureItemInterop::CreateForWindow.
		interop, err := wgcGetActivationFactory(
			"Windows.Graphics.Capture.GraphicsCaptureItem",
			&wgcIIDGraphicsCaptureItemInterop,
		)
		if err != nil {
			fail(err)
			return
		}
		hr = wgcVtblCall(interop, 3,
			hwnd,
			uintptr(unsafe.Pointer(&wgcIIDGraphicsCaptureItem)),
			uintptr(unsafe.Pointer(&item)),
		)
		wgcRelease(&interop)
		if wgcFailed(hr) || item == nil {
			fail(wgcHRESULTError("IGraphicsCaptureItemInterop::CreateForWindow", hr))
			return
		}

		var itemSize wgcSizeInt32
		hr = wgcVtblCall(item, 7, uintptr(unsafe.Pointer(&itemSize)))
		if wgcFailed(hr) || itemSize.Width <= 0 || itemSize.Height <= 0 {
			fail(wgcHRESULTError("IGraphicsCaptureItem::Size", hr))
			return
		}
		w, h := int(itemSize.Width), int(itemSize.Height)

		// Direct3D11CaptureFramePool::CreateFreeThreaded.
		poolStatics, err := wgcGetActivationFactory(
			"Windows.Graphics.Capture.Direct3D11CaptureFramePool",
			&wgcIIDDirect3D11CaptureFramePoolStatics2,
		)
		if err != nil {
			fail(err)
			return
		}
		hr = wgcVtblCall(poolStatics, 6,
			uintptr(winrtDevice),
			wgcPixelFormatBGRA,
			wgcFrameBufferCount,
			wgcPackSize(w, h),
			uintptr(unsafe.Pointer(&pool)),
		)
		wgcRelease(&poolStatics)
		if wgcFailed(hr) || pool == nil {
			fail(wgcHRESULTError("CreateFreeThreaded", hr))
			return
		}

		hr = wgcVtblCall(pool, 10,
			uintptr(item),
			uintptr(unsafe.Pointer(&session)),
		)
		if wgcFailed(hr) || session == nil {
			fail(wgcHRESULTError("CreateCaptureSession", hr))
			return
		}

		// Windows 11: убираем жёлтую рамку захвата, если интерфейс доступен.
		if session3 := wgcQueryInterface(session, &wgcIIDGraphicsCaptureSession3); session3 != nil {
			_ = wgcVtblCall(session3, 7, 0) // put_IsBorderRequired(false)
			wgcRelease(&session3)
		}

		hr = wgcVtblCall(session, 6) // StartCapture
		if wgcFailed(hr) {
			fail(wgcHRESULTError("IGraphicsCaptureSession::StartCapture", hr))
			return
		}

		// Staging-текстура для считывания BGRA-кадров на CPU.
		desc := d3d11Texture2DDesc{
			Width:          uint32(w),
			Height:         uint32(h),
			MipLevels:      1,
			ArraySize:      1,
			Format:         wgcPixelFormatBGRA,
			SampleDesc:     d3d11SampleDesc{Count: 1},
			Usage:          wgcD3DUsageStaging,
			CPUAccessFlags: wgcD3DCPUAccessRead,
		}
		hr = wgcVtblCall(device, 5, // ID3D11Device::CreateTexture2D
			uintptr(unsafe.Pointer(&desc)),
			0,
			uintptr(unsafe.Pointer(&staging)),
		)
		if wgcFailed(hr) || staging == nil {
			fail(wgcHRESULTError("ID3D11Device::CreateTexture2D(staging)", hr))
			return
		}

		initCh <- wgcInitResult{width: w, height: h}

		frameSize := w * h * 4
		cached := make([]byte, frameSize)
		haveFrame := false
		frameBytes := w * 4
		period := time.Second / time.Duration(fps)
		if period <= 0 {
			period = time.Second / 30
		}
		ticker := time.NewTicker(period)
		defer ticker.Stop()

	loop:
		for {
			select {
			case <-stopCh:
				break loop
			case <-ticker.C:
			}

			var frame unsafe.Pointer
			hr = wgcVtblCall(pool, 7, uintptr(unsafe.Pointer(&frame)))
			if wgcFailed(hr) {
				break loop
			}
			if frame != nil {
				copied, ok := wgcCopyFrameToBGRA(frame, context, staging, w, h, cached, frameBytes)
				wgcCloseCOM(frame)
				wgcRelease(&frame)
				if !ok {
					break loop
				}
				if copied {
					haveFrame = true
				}
			}
			if !haveFrame {
				continue
			}
			if err := wgcWriteAll(out, cached); err != nil {
				break loop
			}
		}

		cleanup()
		closeOut()
		close(doneCh)
	}()

	res := <-initCh
	if res.err != nil {
		return nil, 0, 0, res.err
	}

	var stopOnce sync.Once
	stop = func() {
		stopOnce.Do(func() {
			close(stopCh)
			closeOut()
			<-doneCh
		})
	}
	return stop, res.width, res.height, nil
}

// wgcCopyFrameToBGRA копирует кадр WGC в staging-текстуру и считывает строки BGRA в dst.
// copied=false, ok=true означает, что кадр пропущен (например, размер изменился);
// ok=false — фатальную ошибку захвата.
func wgcCopyFrameToBGRA(frame, context, staging unsafe.Pointer, width, height int, dst []byte, frameBytes int) (copied bool, ok bool) {
	var surface unsafe.Pointer
	hr := wgcVtblCall(frame, 6, uintptr(unsafe.Pointer(&surface)))
	if wgcFailed(hr) || surface == nil {
		return false, false
	}
	defer wgcRelease(&surface)

	access := wgcQueryInterface(surface, &wgcIIDDirect3DDxgiInterfaceAccess)
	if access == nil {
		return false, false
	}
	defer wgcRelease(&access)

	var texture unsafe.Pointer
	hr = wgcVtblCall(access, 3,
		uintptr(unsafe.Pointer(&wgcIIDID3D11Texture2D)),
		uintptr(unsafe.Pointer(&texture)),
	)
	if wgcFailed(hr) || texture == nil {
		return false, false
	}
	defer wgcRelease(&texture)

	var desc d3d11Texture2DDesc
	wgcVtblCall(texture, 10, uintptr(unsafe.Pointer(&desc)))
	if int(desc.Width) != width || int(desc.Height) != height {
		return false, true
	}

	wgcVtblCall(context, 47, uintptr(staging), uintptr(texture)) // CopyResource

	var mapped d3d11MappedSubresource
	hr = wgcVtblCall(context, 14,
		uintptr(staging),
		0,
		wgcD3DMapRead,
		0,
		uintptr(unsafe.Pointer(&mapped)),
	)
	if wgcFailed(hr) || mapped.Data == nil {
		return false, false
	}
	defer wgcVtblCall(context, 15, uintptr(staging), 0) // Unmap

	rowPitch := int(mapped.RowPitch)
	if rowPitch < frameBytes || height <= 0 {
		return false, true
	}
	srcLen := rowPitch * height
	src := unsafe.Slice((*byte)(mapped.Data), srcLen)
	if rowPitch == frameBytes {
		// Без выравнивания строк — один непрерывный быстрый copy.
		copy(dst[:srcLen], src)
		return true, true
	}
	for y := 0; y < height; y++ {
		copy(dst[y*frameBytes:(y+1)*frameBytes], src[y*rowPitch:y*rowPitch+frameBytes])
	}
	return true, true
}

func wgcWriteAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
