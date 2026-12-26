package platform

import (
	"image"
	"math"
	"runtime"
	"sync"
)

type xTap struct {
	i0 int
	i1 int
	wx uint32
}

var xTapPool = sync.Pool{
	New: func() any {
		s := make([]xTap, 0, 1920)
		return &s
	},
}

func acquireXTaps(n int) (*[]xTap, []xTap) {
	p := xTapPool.Get().(*[]xTap)
	s := *p
	if cap(s) < n {
		s = make([]xTap, n)
	} else {
		s = s[:n]
	}
	*p = s
	return p, s
}

func releaseXTaps(p *[]xTap) {
	if cap(*p) <= 8192 {
		xTapPool.Put(p)
	}
}

func computeXTaps(taps []xTap, srcW, dstW int) {
	xRatio := float64(srcW-1) / float64(max(dstW-1, 1))
	for x := 0; x < dstW; x++ {
		sx := float64(x) * xRatio
		x0 := int(sx)
		x1 := min(x0+1, srcW-1)
		taps[x] = xTap{
			i0: x0 * 4,
			i1: x1 * 4,
			wx: uint32((sx - float64(x0)) * 256.0),
		}
	}
}

func parallelRows(totalRows, totalPixels int, fn func(yStart, yEnd int)) {
	workers := 1
	if totalPixels >= 64*1024 && totalRows >= 16 {
		workers = min(runtime.NumCPU(), 4)
		if workers > totalRows {
			workers = totalRows
		}
	}
	if workers <= 1 {
		fn(0, totalRows)
		return
	}
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		y0 := w * totalRows / workers
		y1 := (w + 1) * totalRows / workers
		go func(start, end int) {
			defer wg.Done()
			fn(start, end)
		}(y0, y1)
	}
	wg.Wait()
}

func resizeBilinear(src *image.RGBA, dstW, dstH int) *image.RGBA {
	if src == nil || dstW <= 0 || dstH <= 0 {
		return image.NewRGBA(image.Rectangle{})
	}
	srcB := src.Bounds()
	srcW, srcH := srcB.Dx(), srcB.Dy()
	if srcW <= 0 || srcH <= 0 {
		return image.NewRGBA(image.Rectangle{})
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	srcPix := src.Pix[src.PixOffset(srcB.Min.X, srcB.Min.Y):]
	resizeBilinearCore(srcPix, src.Stride, srcW, srcH, dst, dstW, dstH, false)
	return dst
}

// resizeBilinearBGRX downscales a tightly-packed 32-bit BGRX buffer directly into
// an opaque RGBA destination image, avoiding an intermediate full-frame RGBA copy.
// If dst is nil or has different dimensions, a new *image.RGBA is allocated.
func resizeBilinearBGRX(src []byte, srcW, srcH, dstW, dstH int, dst *image.RGBA) *image.RGBA {
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 || len(src) < srcW*srcH*4 {
		return image.NewRGBA(image.Rectangle{})
	}
	if dst == nil || dst.Bounds().Dx() != dstW || dst.Bounds().Dy() != dstH {
		dst = image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	}
	resizeBilinearCore(src, srcW*4, srcW, srcH, dst, dstW, dstH, true)
	return dst
}

func resizeBilinearCore(srcPix []byte, srcStride, srcW, srcH int, dst *image.RGBA, dstW, dstH int, swapBR bool) {
	tapPtr, taps := acquireXTaps(dstW)
	defer releaseXTaps(tapPtr)
	computeXTaps(taps, srcW, dstW)

	dstPix := dst.Pix
	dstStride := dst.Stride
	yRatio := float64(srcH-1) / float64(max(dstH-1, 1))
	srcRowLen := srcW * 4
	dstRowLen := dstW * 4

	parallelRows(dstH, dstW*dstH, func(yStart, yEnd int) {
		for y := yStart; y < yEnd; y++ {
			sy := float64(y) * yRatio
			y0 := int(sy)
			y1 := min(y0+1, srcH-1)
			wy := uint32((sy - float64(y0)) * 256.0)
			iwy := 256 - wy

			row0 := srcPix[y0*srcStride : y0*srcStride+srcRowLen]
			row1 := srcPix[y1*srcStride : y1*srcStride+srcRowLen]
			dRow := dstPix[y*dstStride : y*dstStride+dstRowLen]

			if swapBR {
				for x, t := range taps {
					wx := t.wx
					iwx := 256 - wx
					i0, i1 := t.i0, t.i1
					di := x * 4

					b0 := uint32(row0[i0])*iwx + uint32(row0[i1])*wx
					b1 := uint32(row1[i0])*iwx + uint32(row1[i1])*wx
					g0 := uint32(row0[i0+1])*iwx + uint32(row0[i1+1])*wx
					g1 := uint32(row1[i0+1])*iwx + uint32(row1[i1+1])*wx
					r0 := uint32(row0[i0+2])*iwx + uint32(row0[i1+2])*wx
					r1 := uint32(row1[i0+2])*iwx + uint32(row1[i1+2])*wx

					dRow[di] = uint8((r0*iwy + r1*wy + 32768) >> 16)
					dRow[di+1] = uint8((g0*iwy + g1*wy + 32768) >> 16)
					dRow[di+2] = uint8((b0*iwy + b1*wy + 32768) >> 16)
					dRow[di+3] = 255
				}
			} else {
				for x, t := range taps {
					wx := t.wx
					iwx := 256 - wx
					i0, i1 := t.i0, t.i1
					di := x * 4

					r0 := uint32(row0[i0])*iwx + uint32(row0[i1])*wx
					r1 := uint32(row1[i0])*iwx + uint32(row1[i1])*wx
					g0 := uint32(row0[i0+1])*iwx + uint32(row0[i1+1])*wx
					g1 := uint32(row1[i0+1])*iwx + uint32(row1[i1+1])*wx
					b0 := uint32(row0[i0+2])*iwx + uint32(row0[i1+2])*wx
					b1 := uint32(row1[i0+2])*iwx + uint32(row1[i1+2])*wx

					dRow[di] = uint8((r0*iwy + r1*wy + 32768) >> 16)
					dRow[di+1] = uint8((g0*iwy + g1*wy + 32768) >> 16)
					dRow[di+2] = uint8((b0*iwy + b1*wy + 32768) >> 16)
					dRow[di+3] = 255
				}
			}
		}
	})
}

// copyBGRXToRGBA converts a tightly-packed 32-bit BGRX buffer into an opaque RGBA image in parallel.
func copyBGRXToRGBA(src []byte, w, h int, dst *image.RGBA) *image.RGBA {
	if w <= 0 || h <= 0 || len(src) < w*h*4 {
		return image.NewRGBA(image.Rectangle{})
	}
	if dst == nil || dst.Bounds().Dx() != w || dst.Bounds().Dy() != h {
		dst = image.NewRGBA(image.Rect(0, 0, w, h))
	}
	rowBytes := w * 4
	dstPix := dst.Pix
	dstStride := dst.Stride

	parallelRows(h, w*h, func(yStart, yEnd int) {
		for y := yStart; y < yEnd; y++ {
			sRow := src[y*rowBytes : (y+1)*rowBytes]
			dRow := dstPix[y*dstStride : y*dstStride+rowBytes]
			i := 0
			for ; i+15 < rowBytes; i += 16 {
				dRow[i+0], dRow[i+1], dRow[i+2], dRow[i+3] = sRow[i+2], sRow[i+1], sRow[i+0], 255
				dRow[i+4], dRow[i+5], dRow[i+6], dRow[i+7] = sRow[i+6], sRow[i+5], sRow[i+4], 255
				dRow[i+8], dRow[i+9], dRow[i+10], dRow[i+11] = sRow[i+10], sRow[i+9], sRow[i+8], 255
				dRow[i+12], dRow[i+13], dRow[i+14], dRow[i+15] = sRow[i+14], sRow[i+13], sRow[i+12], 255
			}
			for ; i+3 < rowBytes; i += 4 {
				dRow[i+0] = sRow[i+2]
				dRow[i+1] = sRow[i+1]
				dRow[i+2] = sRow[i+0]
				dRow[i+3] = 255
			}
		}
	})
	return dst
}

func round1(value float64) float64 {
	return math.Round(value*10) / 10
}

// rgbToYCbCrFast converts RGB to full-range BT.601 YCbCr using the exact integer
// coefficients from Go's image/color.RGBToYCbCr.
func rgbToYCbCrFast(r, g, b uint8) (y, cb, cr uint8) {
	r1, g1, b1 := int32(r), int32(g), int32(b)
	yy := (19595*r1 + 38470*g1 + 7471*b1 + 1<<15) >> 16
	cbv := -11056*r1 - 21712*g1 + 32768*b1 + 257<<15
	if uint32(cbv)&0xff000000 == 0 {
		cbv >>= 16
	} else {
		cbv = ^(cbv >> 31)
	}
	crv := 32768*r1 - 27440*g1 - 5328*b1 + 257<<15
	if uint32(crv)&0xff000000 == 0 {
		crv >>= 16
	} else {
		crv = ^(crv >> 31)
	}
	return uint8(yy), uint8(cbv), uint8(crv)
}

func rgbToYFast(r, g, b uint8) uint8 {
	return uint8((19595*int32(r) + 38470*int32(g) + 7471*int32(b) + 1<<15) >> 16)
}

func rgbToCbCrFast(r, g, b int32) (cb, cr uint8) {
	cbv := -11056*r - 21712*g + 32768*b + 257<<15
	if uint32(cbv)&0xff000000 == 0 {
		cbv >>= 16
	} else {
		cbv = ^(cbv >> 31)
	}
	crv := 32768*r - 27440*g - 5328*b + 257<<15
	if uint32(crv)&0xff000000 == 0 {
		crv >>= 16
	} else {
		crv = ^(crv >> 31)
	}
	return uint8(cbv), uint8(crv)
}

// copyBGRXToYCbCr converts a tightly-packed 32-bit BGRX buffer directly into a 4:2:0 YCbCr image
// in parallel, letting image/jpeg skip its single-threaded RGBA->YCbCr conversion pass.
func copyBGRXToYCbCr(src []byte, w, h int, dst *image.YCbCr) *image.YCbCr {
	if w <= 0 || h <= 0 || len(src) < w*h*4 {
		return image.NewYCbCr(image.Rectangle{}, image.YCbCrSubsampleRatio420)
	}
	if dst == nil || dst.Bounds().Dx() != w || dst.Bounds().Dy() != h || dst.SubsampleRatio != image.YCbCrSubsampleRatio420 {
		dst = image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	}
	rowBytes := w * 4
	yStride := dst.YStride
	cStride := dst.CStride
	yPix := dst.Y
	cbPix := dst.Cb
	crPix := dst.Cr
	cRows := (h + 1) / 2

	parallelRows(cRows, w*h, func(cyStart, cyEnd int) {
		for cy := cyStart; cy < cyEnd; cy++ {
			y0 := cy * 2
			y1 := min(y0+1, h-1)
			s0 := src[y0*rowBytes : (y0+1)*rowBytes]
			s1 := src[y1*rowBytes : (y1+1)*rowBytes]
			dy0 := yPix[y0*yStride : y0*yStride+w]
			dy1 := yPix[y1*yStride : y1*yStride+w]
			dcb := cbPix[cy*cStride : cy*cStride+(w+1)/2]
			dcr := crPix[cy*cStride : cy*cStride+(w+1)/2]

			hasSecondRow := y0+1 < h
			cx := 0
			x := 0
			for ; x+1 < w; x += 2 {
				i0 := x * 4
				i1 := i0 + 4

				b00, g00, r00 := s0[i0], s0[i0+1], s0[i0+2]
				b01, g01, r01 := s0[i1], s0[i1+1], s0[i1+2]
				dy0[x] = rgbToYFast(r00, g00, b00)
				dy0[x+1] = rgbToYFast(r01, g01, b01)

				b10, g10, r10 := s1[i0], s1[i0+1], s1[i0+2]
				b11, g11, r11 := s1[i1], s1[i1+1], s1[i1+2]
				if hasSecondRow {
					dy1[x] = rgbToYFast(r10, g10, b10)
					dy1[x+1] = rgbToYFast(r11, g11, b11)
				}

				rAvg := (int32(r00) + int32(r01) + int32(r10) + int32(r11) + 2) >> 2
				gAvg := (int32(g00) + int32(g01) + int32(g10) + int32(g11) + 2) >> 2
				bAvg := (int32(b00) + int32(b01) + int32(b10) + int32(b11) + 2) >> 2
				dcb[cx], dcr[cx] = rgbToCbCrFast(rAvg, gAvg, bAvg)
				cx++
			}
			if x < w {
				i0 := x * 4
				b00, g00, r00 := s0[i0], s0[i0+1], s0[i0+2]
				dy0[x] = rgbToYFast(r00, g00, b00)
				b10, g10, r10 := s1[i0], s1[i0+1], s1[i0+2]
				if hasSecondRow {
					dy1[x] = rgbToYFast(r10, g10, b10)
				}
				rAvg := (int32(r00) + int32(r10) + 1) >> 1
				gAvg := (int32(g00) + int32(g10) + 1) >> 1
				bAvg := (int32(b00) + int32(b10) + 1) >> 1
				dcb[cx], dcr[cx] = rgbToCbCrFast(rAvg, gAvg, bAvg)
			}
		}
	})
	return dst
}

// resizeBilinearBGRXToYCbCr downscales a tightly-packed 32-bit BGRX buffer directly into
// a 4:2:0 YCbCr image in parallel, combining bilinear scaling and RGB->YCbCr conversion.
func resizeBilinearBGRXToYCbCr(src []byte, srcW, srcH, dstW, dstH int, dst *image.YCbCr) *image.YCbCr {
	if srcW <= 0 || srcH <= 0 || dstW <= 0 || dstH <= 0 || len(src) < srcW*srcH*4 {
		return image.NewYCbCr(image.Rectangle{}, image.YCbCrSubsampleRatio420)
	}
	if dst == nil || dst.Bounds().Dx() != dstW || dst.Bounds().Dy() != dstH || dst.SubsampleRatio != image.YCbCrSubsampleRatio420 {
		dst = image.NewYCbCr(image.Rect(0, 0, dstW, dstH), image.YCbCrSubsampleRatio420)
	}

	tapPtr, taps := acquireXTaps(dstW)
	defer releaseXTaps(tapPtr)
	computeXTaps(taps, srcW, dstW)

	srcStride := srcW * 4
	yRatio := float64(srcH-1) / float64(max(dstH-1, 1))
	yStride := dst.YStride
	cStride := dst.CStride
	yPix := dst.Y
	cbPix := dst.Cb
	crPix := dst.Cr
	cRows := (dstH + 1) / 2

	sampleRow := func(y int, row0, row1 []byte, wy, iwy uint32, t xTap) (r, g, b uint8) {
		wx := t.wx
		iwx := 256 - wx
		i0, i1 := t.i0, t.i1
		b0 := uint32(row0[i0])*iwx + uint32(row0[i1])*wx
		b1 := uint32(row1[i0])*iwx + uint32(row1[i1])*wx
		g0 := uint32(row0[i0+1])*iwx + uint32(row0[i1+1])*wx
		g1 := uint32(row1[i0+1])*iwx + uint32(row1[i1+1])*wx
		r0 := uint32(row0[i0+2])*iwx + uint32(row0[i1+2])*wx
		r1 := uint32(row1[i0+2])*iwx + uint32(row1[i1+2])*wx
		_ = y
		return uint8((r0*iwy + r1*wy + 32768) >> 16),
			uint8((g0*iwy + g1*wy + 32768) >> 16),
			uint8((b0*iwy + b1*wy + 32768) >> 16)
	}

	parallelRows(cRows, dstW*dstH, func(cyStart, cyEnd int) {
		for cy := cyStart; cy < cyEnd; cy++ {
			yTop := cy * 2
			yBot := min(yTop+1, dstH-1)
			hasBot := yTop+1 < dstH

			syTop := float64(yTop) * yRatio
			ty0 := int(syTop)
			ty1 := min(ty0+1, srcH-1)
			twy := uint32((syTop - float64(ty0)) * 256.0)
			tiwy := 256 - twy
			tRow0 := src[ty0*srcStride : ty0*srcStride+srcStride]
			tRow1 := src[ty1*srcStride : ty1*srcStride+srcStride]

			syBot := float64(yBot) * yRatio
			by0 := int(syBot)
			by1 := min(by0+1, srcH-1)
			bwy := uint32((syBot - float64(by0)) * 256.0)
			biwy := 256 - bwy
			bRow0 := src[by0*srcStride : by0*srcStride+srcStride]
			bRow1 := src[by1*srcStride : by1*srcStride+srcStride]

			dy0 := yPix[yTop*yStride : yTop*yStride+dstW]
			dy1 := yPix[yBot*yStride : yBot*yStride+dstW]
			dcb := cbPix[cy*cStride : cy*cStride+(dstW+1)/2]
			dcr := crPix[cy*cStride : cy*cStride+(dstW+1)/2]

			cx := 0
			x := 0
			for ; x+1 < dstW; x += 2 {
				r00, g00, b00 := sampleRow(yTop, tRow0, tRow1, twy, tiwy, taps[x])
				r01, g01, b01 := sampleRow(yTop, tRow0, tRow1, twy, tiwy, taps[x+1])
				dy0[x] = rgbToYFast(r00, g00, b00)
				dy0[x+1] = rgbToYFast(r01, g01, b01)

				var r10, g10, b10, r11, g11, b11 uint8
				if hasBot {
					r10, g10, b10 = sampleRow(yBot, bRow0, bRow1, bwy, biwy, taps[x])
					r11, g11, b11 = sampleRow(yBot, bRow0, bRow1, bwy, biwy, taps[x+1])
					dy1[x] = rgbToYFast(r10, g10, b10)
					dy1[x+1] = rgbToYFast(r11, g11, b11)
				} else {
					r10, g10, b10 = r00, g00, b00
					r11, g11, b11 = r01, g01, b01
				}

				rAvg := (int32(r00) + int32(r01) + int32(r10) + int32(r11) + 2) >> 2
				gAvg := (int32(g00) + int32(g01) + int32(g10) + int32(g11) + 2) >> 2
				bAvg := (int32(b00) + int32(b01) + int32(b10) + int32(b11) + 2) >> 2
				dcb[cx], dcr[cx] = rgbToCbCrFast(rAvg, gAvg, bAvg)
				cx++
			}
			if x < dstW {
				r00, g00, b00 := sampleRow(yTop, tRow0, tRow1, twy, tiwy, taps[x])
				dy0[x] = rgbToYFast(r00, g00, b00)
				var r10, g10, b10 uint8
				if hasBot {
					r10, g10, b10 = sampleRow(yBot, bRow0, bRow1, bwy, biwy, taps[x])
					dy1[x] = rgbToYFast(r10, g10, b10)
				} else {
					r10, g10, b10 = r00, g00, b00
				}
				rAvg := (int32(r00) + int32(r10) + 1) >> 1
				gAvg := (int32(g00) + int32(g10) + 1) >> 1
				bAvg := (int32(b00) + int32(b10) + 1) >> 1
				dcb[cx], dcr[cx] = rgbToCbCrFast(rAvg, gAvg, bAvg)
			}
		}
	})
	return dst
}
