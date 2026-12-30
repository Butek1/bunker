package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/png"
	"os"
	"testing"
)

func makeDIBHeader(width, height int32, bitCount uint16, compression uint32, clrUsed uint32) []byte {
	h := make([]byte, 40)
	binary.LittleEndian.PutUint32(h[0:4], 40)
	binary.LittleEndian.PutUint32(h[4:8], uint32(width))
	binary.LittleEndian.PutUint32(h[8:12], uint32(height))
	binary.LittleEndian.PutUint16(h[12:14], 1)
	binary.LittleEndian.PutUint16(h[14:16], bitCount)
	binary.LittleEndian.PutUint32(h[16:20], compression)
	binary.LittleEndian.PutUint32(h[32:36], clrUsed)
	return h
}

func assertNRGBA(t *testing.T, img image.Image, x, y int, want color.NRGBA) {
	t.Helper()
	got := color.NRGBAModel.Convert(img.At(x, y)).(color.NRGBA)
	if got != want {
		t.Fatalf("pixel (%d,%d) = %+v, want %+v", x, y, got, want)
	}
}

func TestDecodeClipboardDIB24BitBottomUp(t *testing.T) {
	// 2x2, 24bpp BI_RGB, bottom-up: каждая строка 6 байт + 2 байта padding.
	data := makeDIBHeader(2, 2, 24, 0, 0)
	data = append(data,
		0, 0, 255, 0, 255, 0, 0, 0, // нижняя строка: красный, зелёный
		255, 0, 0, 255, 255, 255, 0, 0, // верхняя строка: синий, белый
	)
	img, err := decodeClipboardDIB(data)
	if err != nil {
		t.Fatalf("decodeClipboardDIB: %v", err)
	}
	assertNRGBA(t, img, 0, 0, color.NRGBA{0, 0, 255, 255})
	assertNRGBA(t, img, 1, 0, color.NRGBA{255, 255, 255, 255})
	assertNRGBA(t, img, 0, 1, color.NRGBA{255, 0, 0, 255})
	assertNRGBA(t, img, 1, 1, color.NRGBA{0, 255, 0, 255})
}

func TestDecodeClipboardDIB32BitTopDownBitfields(t *testing.T) {
	// 2x1, 32bpp BI_BITFIELDS, top-down (отрицательная высота).
	// Маски следуют сразу за 40-байтным заголовком.
	data := makeDIBHeader(2, -1, 32, 3, 0)
	masks := make([]byte, 12)
	binary.LittleEndian.PutUint32(masks[0:4], 0x00FF0000) // R
	binary.LittleEndian.PutUint32(masks[4:8], 0x0000FF00) // G
	binary.LittleEndian.PutUint32(masks[8:12], 0x000000FF)
	data = append(data, masks...)
	pix := make([]byte, 8)
	binary.LittleEndian.PutUint32(pix[0:4], 0x00112233)
	binary.LittleEndian.PutUint32(pix[4:8], 0x00A0B0C0)
	data = append(data, pix...)
	img, err := decodeClipboardDIB(data)
	if err != nil {
		t.Fatalf("decodeClipboardDIB: %v", err)
	}
	assertNRGBA(t, img, 0, 0, color.NRGBA{0x11, 0x22, 0x33, 255})
	assertNRGBA(t, img, 1, 0, color.NRGBA{0xA0, 0xB0, 0xC0, 255})
}

func TestDecodeClipboardDIB32BitV5Alpha(t *testing.T) {
	// 1x1, BITMAPV5HEADER (124 байта), BI_BITFIELDS, маски в заголовке.
	h := make([]byte, 124)
	binary.LittleEndian.PutUint32(h[0:4], 124)
	binary.LittleEndian.PutUint32(h[4:8], 1)
	binary.LittleEndian.PutUint32(h[8:12], 1)
	binary.LittleEndian.PutUint16(h[12:14], 1)
	binary.LittleEndian.PutUint16(h[14:16], 32)
	binary.LittleEndian.PutUint32(h[16:20], 3)
	binary.LittleEndian.PutUint32(h[40:44], 0x00FF0000)
	binary.LittleEndian.PutUint32(h[44:48], 0x0000FF00)
	binary.LittleEndian.PutUint32(h[48:52], 0x000000FF)
	binary.LittleEndian.PutUint32(h[52:56], 0xFF000000)
	data := append(h, 0x40, 0x30, 0x20, 0x7F)
	img, err := decodeClipboardDIB(data)
	if err != nil {
		t.Fatalf("decodeClipboardDIB: %v", err)
	}
	assertNRGBA(t, img, 0, 0, color.NRGBA{0x20, 0x30, 0x40, 0x7F})
}

func TestDecodeClipboardDIB8BitPalette(t *testing.T) {
	// 1 строка, 2 пикселя, 8bpp, палитра из двух цветов.
	data := makeDIBHeader(2, 1, 8, 0, 2)
	palette := []byte{
		0x10, 0x20, 0x30, 0, // индекс 0: B=10 G=20 R=30
		0x50, 0x60, 0x70, 0, // индекс 1: B=50 G=60 R=70
	}
	data = append(data, palette...)
	data = append(data, 1, 0, 0, 0) // [1, 0] + padding до 4 байт
	img, err := decodeClipboardDIB(data)
	if err != nil {
		t.Fatalf("decodeClipboardDIB: %v", err)
	}
	assertNRGBA(t, img, 0, 0, color.NRGBA{0x70, 0x60, 0x50, 255})
	assertNRGBA(t, img, 1, 0, color.NRGBA{0x30, 0x20, 0x10, 255})
}

func TestSaveClipboardImageToTemp(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 2, 2))
	// Явные цвета, чтобы проверить запись PNG-потока.
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			src.SetRGBA(x, y, color.RGBA{R: 10, G: 20, B: 30, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, src); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	path, err := saveClipboardImageToTemp(pngBuf.Bytes(), true)
	if err != nil {
		t.Fatalf("saveClipboardImageToTemp(PNG): %v", err)
	}
	defer os.Remove(path)
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(got, pngBuf.Bytes()) {
		t.Fatal("PNG-данные изменились при сохранении")
	}

	// DIB-вариант: 1x1, 24bpp, должен сохраниться как валидный PNG.
	dib := makeDIBHeader(1, 1, 24, 0, 0)
	dib = append(dib, 255, 0, 0, 0) // синий пиксель + padding
	path2, err := saveClipboardImageToTemp(dib, false)
	if err != nil {
		t.Fatalf("saveClipboardImageToTemp(DIB): %v", err)
	}
	defer os.Remove(path2)
	f2, err := os.Open(path2)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f2.Close()
	cfg, err := png.DecodeConfig(f2)
	if err != nil {
		t.Fatalf("PNG из DIB не декодируется: %v", err)
	}
	if cfg.Width != 1 || cfg.Height != 1 {
		t.Fatalf("размер PNG = %dx%d, ожидался 1x1", cfg.Width, cfg.Height)
	}
}
