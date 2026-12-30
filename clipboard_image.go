package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/png"
	"math/bits"
	"os"
)

const (
	maxClipboardImageDim    = 16384
	maxClipboardImagePixels = 64_000_000
)

// clipboardPasteData — вложение, извлеченное из системного буфера обмена.
// Для файлов заполнен FilePaths, для изображения — ImageData (PNG или DIB).
type clipboardPasteData struct {
	FilePaths []string
	ImageData []byte
	ImagePNG  bool
}

// saveClipboardImageToTemp сохраняет изображение из буфера во временный PNG-файл.
// Для формата PNG данные записываются без перекодирования; DIB декодируется
// и перекодируется в PNG в фоновой горутине.
func saveClipboardImageToTemp(data []byte, isPNG bool) (string, error) {
	if len(data) == 0 {
		return "", errors.New("пустое изображение")
	}
	f, err := os.CreateTemp("", "clipboard-*.png")
	if err != nil {
		return "", err
	}
	path := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if isPNG {
		if _, err := f.Write(data); err != nil {
			return fail(err)
		}
	} else {
		img, err := decodeClipboardDIB(data)
		if err != nil {
			return fail(err)
		}
		if err := png.Encode(f, img); err != nil {
			return fail(err)
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// decodeClipboardDIB декодирует аппаратно-независимый растр Windows (CF_DIB)
// без промежуточного BMP-файла. Поддерживаются BI_RGB, BI_BITFIELDS и
// BI_ALPHABITFIELDS для 1/2/4/8/16/24/32 бит на пиксель.
func decodeClipboardDIB(data []byte) (image.Image, error) {
	if len(data) < 40 {
		return nil, errors.New("некорректное изображение в буфере обмена")
	}
	biSize := int(binary.LittleEndian.Uint32(data[0:4]))
	if biSize < 40 || biSize > len(data) {
		return nil, errors.New("некорректный заголовок изображения")
	}
	width := int(int32(binary.LittleEndian.Uint32(data[4:8])))
	heightRaw := int32(binary.LittleEndian.Uint32(data[8:12]))
	bitCount := int(binary.LittleEndian.Uint16(data[14:16]))
	compression := binary.LittleEndian.Uint32(data[16:20])
	clrUsed := int(binary.LittleEndian.Uint32(data[32:36]))

	if width <= 0 || heightRaw == 0 {
		return nil, errors.New("некорректный размер изображения")
	}
	topDown := heightRaw < 0
	height := int(heightRaw)
	if topDown {
		height = -height
	}
	if width > maxClipboardImageDim || height > maxClipboardImageDim ||
		width*height > maxClipboardImagePixels {
		return nil, errors.New("изображение в буфере обмена слишком большое")
	}

	switch bitCount {
	case 1, 2, 4, 8, 16, 24, 32:
	default:
		return nil, errors.New("неподдерживаемый формат изображения")
	}

	if compression == 5 { // BI_PNG: после заголовка сразу PNG-поток
		return png.Decode(bytes.NewReader(data[biSize:]))
	}
	if compression != 0 && compression != 3 && compression != 6 {
		return nil, errors.New("неподдерживаемое сжатие изображения")
	}

	var rMask, gMask, bMask, aMask uint32
	maskDataOffset := biSize
	if compression == 3 || compression == 6 {
		if biSize >= 52 && len(data) >= 56 {
			rMask = binary.LittleEndian.Uint32(data[40:44])
			gMask = binary.LittleEndian.Uint32(data[44:48])
			bMask = binary.LittleEndian.Uint32(data[48:52])
			if biSize >= 56 {
				aMask = binary.LittleEndian.Uint32(data[52:56])
			}
		} else {
			maskBytes := 12
			if compression == 6 {
				maskBytes = 16
			}
			if biSize+maskBytes > len(data) {
				return nil, errors.New("некорректные маски цветов")
			}
			rMask = binary.LittleEndian.Uint32(data[biSize : biSize+4])
			gMask = binary.LittleEndian.Uint32(data[biSize+4 : biSize+8])
			bMask = binary.LittleEndian.Uint32(data[biSize+8 : biSize+12])
			if compression == 6 {
				aMask = binary.LittleEndian.Uint32(data[biSize+12 : biSize+16])
			}
			maskDataOffset = biSize + maskBytes
		}
	} else if biSize >= 56 && len(data) >= 56 {
		// Некоторые приложения пишут маски в BITMAPV4/V5HEADER и при BI_RGB.
		r := binary.LittleEndian.Uint32(data[40:44])
		g := binary.LittleEndian.Uint32(data[44:48])
		b := binary.LittleEndian.Uint32(data[48:52])
		if r|g|b != 0 {
			rMask, gMask, bMask = r, g, b
			aMask = binary.LittleEndian.Uint32(data[52:56])
		}
	}

	pixelOffset := maskDataOffset
	var palette []byte
	paletteCount := 0
	if bitCount <= 8 {
		paletteCount = clrUsed
		maxColors := 1 << bitCount
		if paletteCount <= 0 || paletteCount > maxColors {
			paletteCount = maxColors
		}
		if pixelOffset+paletteCount*4 > len(data) {
			return nil, errors.New("некорректная палитра изображения")
		}
		palette = data[pixelOffset : pixelOffset+paletteCount*4]
		pixelOffset += paletteCount * 4
	}
	if pixelOffset > len(data) {
		return nil, errors.New("некорректные данные изображения")
	}

	rowBytes := (width*bitCount + 7) / 8
	rowStride := (rowBytes + 3) &^ 3
	if rowStride > 0 && height > 0 {
		need := pixelOffset + rowStride*(height-1) + rowBytes
		if need > len(data) {
			return nil, errors.New("недостаточно данных изображения")
		}
	}

	// NRGBA хранит непрефиксированную альфу как в DIB.
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	pix := img.Pix
	useMasks := rMask|gMask|bMask != 0
	for y := 0; y < height; y++ {
		srcY := y
		if !topDown {
			srcY = height - 1 - y
		}
		row := data[pixelOffset+srcY*rowStride : pixelOffset+srcY*rowStride+rowBytes]
		dst := pix[y*img.Stride : y*img.Stride+width*4]
		switch bitCount {
		case 32:
			for x := 0; x < width; x++ {
				p := binary.LittleEndian.Uint32(row[x*4 : x*4+4])
				var r, g, b uint8
				if useMasks {
					r = maskTo8(p, rMask)
					g = maskTo8(p, gMask)
					b = maskTo8(p, bMask)
				} else {
					b = row[x*4]
					g = row[x*4+1]
					r = row[x*4+2]
				}
				a := uint8(255)
				if aMask != 0 {
					a = maskTo8(p, aMask)
				}
				setRGBA(dst[x*4:], r, g, b, a)
			}
		case 24:
			for x := 0; x < width; x++ {
				setRGBA(dst[x*4:], row[x*3+2], row[x*3+1], row[x*3], 255)
			}
		case 16:
			for x := 0; x < width; x++ {
				v := uint32(binary.LittleEndian.Uint16(row[x*2 : x*2+2]))
				var r, g, b uint8
				if useMasks {
					r = maskTo8(v, rMask)
					g = maskTo8(v, gMask)
					b = maskTo8(v, bMask)
				} else {
					r = scale5(uint8((v >> 10) & 31))
					g = scale5(uint8((v >> 5) & 31))
					b = scale5(uint8(v & 31))
				}
				a := uint8(255)
				if aMask != 0 {
					a = maskTo8(v, aMask)
				}
				setRGBA(dst[x*4:], r, g, b, a)
			}
		default:
			for x := 0; x < width; x++ {
				idx := dibPaletteIndex(row, x, bitCount)
				if idx < 0 || idx >= paletteCount {
					idx = 0
				}
				off := idx * 4
				setRGBA(dst[x*4:], palette[off+2], palette[off+1], palette[off], 255)
			}
		}
	}
	return img, nil
}

func setRGBA(dst []byte, r, g, b, a uint8) {
	dst[0] = r
	dst[1] = g
	dst[2] = b
	dst[3] = a
}

func maskTo8(v, mask uint32) uint8 {
	if mask == 0 {
		return 0
	}
	shift := uint(bits.TrailingZeros32(mask))
	m := mask >> shift
	if m == 0 {
		return 0
	}
	val := (v & mask) >> shift
	return uint8((uint64(val)*255 + uint64(m)/2) / uint64(m))
}

func scale5(v uint8) uint8 {
	return uint8((uint16(v)*255 + 15) / 31)
}

func dibPaletteIndex(row []byte, x, bitCount int) int {
	switch bitCount {
	case 8:
		return int(row[x])
	case 4:
		b := row[x/2]
		if x%2 == 0 {
			return int(b >> 4)
		}
		return int(b & 0x0F)
	case 2:
		b := row[x/4]
		shift := uint(6 - 2*(x%4))
		return int((b >> shift) & 3)
	case 1:
		b := row[x/8]
		shift := uint(7 - (x % 8))
		return int((b >> shift) & 1)
	}
	return 0
}
