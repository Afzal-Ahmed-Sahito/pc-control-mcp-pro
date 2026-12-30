//go:build windows

package platform

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procDragQueryFileW = shell32.NewProc("DragQueryFileW")

const (
	cfDIB   = 8
	cfHDROP = 15
	cfDIBV5 = 17
)

// ClipboardImageGet reads an image from the Windows clipboard (CF_DIB / CF_DIBV5)
// and returns it encoded as PNG bytes along with its pixel dimensions.
func (b *windowsBackend) ClipboardImageGet(ctx context.Context) ([]byte, int, int, error) {
	hasDIBV5, _, _ := procIsClipboardFormatAvailable.Call(cfDIBV5)
	hasDIB, _, _ := procIsClipboardFormatAvailable.Call(cfDIB)
	if hasDIBV5 == 0 && hasDIB == 0 {
		return nil, 0, 0, errors.New("clipboard does not contain an image")
	}

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := openClipboardWithRetry(ctx); err != nil {
		return nil, 0, 0, err
	}
	defer procCloseClipboard.Call()

	fmtID := uintptr(cfDIB)
	if hasDIB == 0 && hasDIBV5 != 0 {
		fmtID = cfDIBV5
	}
	h, _, err := procGetClipboardData.Call(fmtID)
	if h == 0 {
		return nil, 0, 0, fmt.Errorf("GetClipboardData(DIB) failed: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(h)
	if ptr == 0 {
		return nil, 0, 0, fmt.Errorf("GlobalLock(DIB) failed: %w", err)
	}
	defer procGlobalUnlock.Call(h)

	sizeBytes, _, _ := procGlobalSize.Call(h)
	if sizeBytes < 40 {
		return nil, 0, 0, errors.New("clipboard DIB payload is too small")
	}
	if sizeBytes > 128*1024*1024 {
		return nil, 0, 0, errors.New("clipboard image exceeds 128 MB safety limit")
	}

	raw := make([]byte, sizeBytes)
	_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&raw[0])), ptr, sizeBytes)

	img, err := decodeDIBToRGBA(raw)
	if err != nil {
		return nil, 0, 0, err
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, 0, 0, fmt.Errorf("encode clipboard image to PNG: %w", err)
	}
	return buf.Bytes(), img.Bounds().Dx(), img.Bounds().Dy(), nil
}

// ClipboardImageSet decodes PNG/JPEG/GIF bytes and places them onto the Windows
// clipboard as a standard 32-bit bottom-up CF_DIB bitmap so any Windows app can paste them.
func (b *windowsBackend) ClipboardImageSet(ctx context.Context, imgBytes []byte) error {
	if len(imgBytes) == 0 {
		return errors.New("image data is required")
	}
	src, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return fmt.Errorf("decode image: %w", err)
	}
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	if w <= 0 || h <= 0 || w > maxCapturePixels/h {
		return fmt.Errorf("invalid image dimensions %dx%d", w, h)
	}

	dib := encodeImageToDIB(src)
	byteLen := uintptr(len(dib))

	hMem, _, err := procGlobalAlloc.Call(gmemMoveable, byteLen)
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc(DIB) failed: %w", err)
	}
	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("GlobalLock(DIB) failed: %w", err)
	}
	_, _, _ = procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&dib[0])), byteLen)
	procGlobalUnlock.Call(hMem)

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := openClipboardWithRetry(ctx); err != nil {
		procGlobalFree.Call(hMem)
		return err
	}
	defer procCloseClipboard.Call()

	if r, _, err := procEmptyClipboard.Call(); r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("EmptyClipboard failed: %w", err)
	}
	if r, _, err := procSetClipboardData.Call(cfDIB, hMem); r == 0 {
		procGlobalFree.Call(hMem)
		return fmt.Errorf("SetClipboardData(CF_DIB) failed: %w", err)
	}
	return nil
}

// ClipboardFilesGet reads the list of file paths copied from Windows Explorer (CF_HDROP).
func (b *windowsBackend) ClipboardFilesGet(ctx context.Context) ([]string, error) {
	if r, _, _ := procIsClipboardFormatAvailable.Call(cfHDROP); r == 0 {
		return []string{}, nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := openClipboardWithRetry(ctx); err != nil {
		return nil, err
	}
	defer procCloseClipboard.Call()

	hDrop, _, err := procGetClipboardData.Call(cfHDROP)
	if hDrop == 0 {
		return nil, fmt.Errorf("GetClipboardData(CF_HDROP) failed: %w", err)
	}

	count, _, _ := procDragQueryFileW.Call(hDrop, 0xFFFFFFFF, 0, 0)
	if count == 0 {
		return []string{}, nil
	}
	if count > 500 {
		count = 500
	}
	files := make([]string, 0, count)
	for i := uintptr(0); i < count; i++ {
		n, _, _ := procDragQueryFileW.Call(hDrop, i, 0, 0)
		if n == 0 {
			continue
		}
		buf := make([]uint16, n+1)
		procDragQueryFileW.Call(hDrop, i, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		files = append(files, windows.UTF16ToString(buf))
	}
	return files, nil
}

func encodeImageToDIB(src image.Image) []byte {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	const headerSize = 40
	pixSize := w * h * 4
	out := make([]byte, headerSize+pixSize)

	// BITMAPINFOHEADER (40 bytes, bottom-up 32-bit BI_RGB)
	binary.LittleEndian.PutUint32(out[0:4], headerSize)
	binary.LittleEndian.PutUint32(out[4:8], uint32(int32(w)))
	binary.LittleEndian.PutUint32(out[8:12], uint32(int32(h))) // positive = bottom-up (universal Windows app compat)
	binary.LittleEndian.PutUint16(out[12:14], 1)               // planes
	binary.LittleEndian.PutUint16(out[14:16], 32)              // bitCount
	binary.LittleEndian.PutUint32(out[16:20], 0)               // BI_RGB
	binary.LittleEndian.PutUint32(out[20:24], uint32(pixSize))

	// Write bottom-up BGRA pixels.
	pix := out[headerSize:]
	for y := 0; y < h; y++ {
		dstY := h - 1 - y
		rowOff := dstY * w * 4
		for x := 0; x < w; x++ {
			r, g, b, a := src.At(bounds.Min.X+x, bounds.Min.Y+y).RGBA()
			off := rowOff + x*4
			pix[off+0] = uint8(b >> 8)
			pix[off+1] = uint8(g >> 8)
			pix[off+2] = uint8(r >> 8)
			pix[off+3] = uint8(a >> 8)
		}
	}
	return out
}

func decodeDIBToRGBA(raw []byte) (*image.RGBA, error) {
	if len(raw) < 40 {
		return nil, errors.New("DIB header truncated")
	}
	headerSize := int(binary.LittleEndian.Uint32(raw[0:4]))
	if headerSize < 40 || headerSize > len(raw) {
		return nil, fmt.Errorf("invalid DIB header size %d", headerSize)
	}
	w := int(int32(binary.LittleEndian.Uint32(raw[4:8])))
	hSigned := int(int32(binary.LittleEndian.Uint32(raw[8:12])))
	bitCount := int(binary.LittleEndian.Uint16(raw[14:16]))
	compression := binary.LittleEndian.Uint32(raw[16:20])
	clrUsed := int(binary.LittleEndian.Uint32(raw[32:36]))

	topDown := hSigned < 0
	h := hSigned
	if h < 0 {
		h = -h
	}
	if w <= 0 || h <= 0 || w > maxCapturePixels/h {
		return nil, fmt.Errorf("invalid DIB dimensions %dx%d", w, h)
	}
	if bitCount != 24 && bitCount != 32 {
		return nil, fmt.Errorf("unsupported clipboard DIB bit depth %d (only 24-bit and 32-bit supported)", bitCount)
	}

	pixOff := headerSize
	// For BI_BITFIELDS (3) with a 40-byte BITMAPINFOHEADER, 3 DWORD color masks immediately follow.
	if compression == 3 && headerSize == 40 {
		pixOff += 12
	}
	if clrUsed > 0 && bitCount <= 8 {
		pixOff += clrUsed * 4
	}
	if pixOff >= len(raw) {
		return nil, errors.New("DIB pixel data missing")
	}

	stride := ((w*bitCount + 31) / 32) * 4
	if pixOff+stride*h > len(raw) {
		return nil, errors.New("DIB pixel buffer truncated")
	}

	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	bpp := bitCount / 8
	for y := 0; y < h; y++ {
		srcY := y
		if !topDown {
			srcY = h - 1 - y
		}
		sRow := raw[pixOff+srcY*stride : pixOff+srcY*stride+w*bpp]
		dRow := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
		for x := 0; x < w; x++ {
			si := x * bpp
			di := x * 4
			dRow[di+0] = sRow[si+2]
			dRow[di+1] = sRow[si+1]
			dRow[di+2] = sRow[si+0]
			dRow[di+3] = 255
		}
	}
	return dst, nil
}
