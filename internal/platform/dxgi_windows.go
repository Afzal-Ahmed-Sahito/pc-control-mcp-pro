//go:build windows

package platform

import (
	"errors"
	"fmt"
	"image"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Pure-Go DXGI 1.2 Desktop Duplication backend for GPU-accelerated, DirectX/Electron-safe
// monitor capture on Windows 8/10/11. Automatically falls back to GDI BitBlt when unavailable
// (e.g. headless/RDP/UAC/access-lost or specific PrintWindow captures).

var (
	d3d11DLL = windows.NewLazySystemDLL("d3d11.dll")
	dxgiDLL  = windows.NewLazySystemDLL("dxgi.dll")

	procD3D11CreateDevice = d3d11DLL.NewProc("D3D11CreateDevice")
	procCreateDXGIFactory = dxgiDLL.NewProc("CreateDXGIFactory1")
)

var (
	iidIDXGIDevice       = windows.GUID{Data1: 0x54ec77fa, Data2: 0x1377, Data3: 0x44e6, Data4: [8]byte{0x8c, 0x32, 0x88, 0xfd, 0x5f, 0x44, 0xc8, 0x4c}}
	iidIDXGIOutput1      = windows.GUID{Data1: 0x00cddea8, Data2: 0x939b, Data3: 0x4b83, Data4: [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidID3D11Texture2D   = windows.GUID{Data1: 0x6f15aaf2, Data2: 0xd208, Data3: 0x4e89, Data4: [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
	iidIDXGIFactory1     = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
)

const (
	d3dDriverTypeHardware = 1
	d3dDriverTypeUnknown  = 0
	d3d11SDKVersion       = 7
	d3d11CreateBgra       = 0x20
	d3d11UsageStaging     = 3
	d3d11CPUAccessRead    = 0x20000
	d3d11MapRead          = 1

	dxgiFormatB8G8R8A8UNorm = 87
	dxgiErrorWaitTimeout    = 0x887A0027
	dxgiErrorAccessLost     = 0x887A0026

	// IUnknown
	vtblQueryInterface = 0

	// IDXGIDevice
	vtblDXGIDeviceGetAdapter = 7

	// IDXGIAdapter
	vtblDXGIAdapterEnumOutputs = 7

	// IDXGIOutput / IDXGIOutput1
	vtblDXGIOutputGetDesc          = 7
	vtblDXGIOutput1DuplicateOutput = 22

	// IDXGIOutputDuplication
	vtblDXGIDuplAcquireNextFrame = 8
	vtblDXGIDuplReleaseFrame     = 14

	// ID3D11Device
	vtblD3D11DeviceCreateTexture2D = 5

	// ID3D11DeviceContext
	vtblD3D11CtxMap          = 14
	vtblD3D11CtxUnmap        = 15
	vtblD3D11CtxCopyResource = 47

	// ID3D11Texture2D
	vtblD3D11Tex2DGetDesc = 10
)

type dxgiOutputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates winRect
	AttachedToDesktop  int32
	Rotation           uint32
	Monitor            uintptr
}

type dxgiOutduplFrameInfo struct {
	LastPresentTime           int64
	LastMouseUpdateTime       int64
	AccumulatedFrames         uint32
	RectsCoalesced            int32
	ProtectedContentMaskedOut int32
	PointerPosition           struct {
		X       int32
		Y       int32
		Visible int32
	}
	TotalMetadataBufferSize uint32
	PointerShapeBufferSize  uint32
}

type d3d11Texture2DDesc struct {
	Width          uint32
	Height         uint32
	MipLevels      uint32
	ArraySize      uint32
	Format         uint32
	SampleCount    uint32
	SampleQuality  uint32
	Usage          uint32
	BindFlags      uint32
	CPUAccessFlags uint32
	MiscFlags      uint32
}

type d3d11MappedSubresource struct {
	PData      unsafe.Pointer
	RowPitch   uint32
	DepthPitch uint32
}

type dxgiCapturer struct {
	mu           sync.Mutex
	device       *comObject
	ctx          *comObject
	dupl         *comObject
	staging      *comObject
	stagingW     uint32
	stagingH     uint32
	outputOrigin winRect
	deviceName   string
	lastFrame    []byte // last captured full-output BGRX buffer (for zero-change frames when AcquireNextFrame times out)
	lastW        int
	lastH        int
}

func (d *dxgiCapturer) resetLocked() {
	comRelease(d.staging)
	comRelease(d.dupl)
	comRelease(d.ctx)
	comRelease(d.device)
	d.staging = nil
	d.dupl = nil
	d.ctx = nil
	d.device = nil
	d.stagingW = 0
	d.stagingH = 0
	d.deviceName = ""
	d.lastFrame = nil
	d.lastW = 0
	d.lastH = 0
}

func (d *dxgiCapturer) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resetLocked()
}

func (d *dxgiCapturer) ensureOutputLocked(targetX, targetY, targetW, targetH int) error {
	if d.dupl != nil &&
		targetX >= int(d.outputOrigin.Left) &&
		targetY >= int(d.outputOrigin.Top) &&
		targetX+targetW <= int(d.outputOrigin.Right) &&
		targetY+targetH <= int(d.outputOrigin.Bottom) {
		return nil
	}
	d.resetLocked()

	if procD3D11CreateDevice.Find() != nil || procCreateDXGIFactory.Find() != nil {
		return errors.New("DXGI/D3D11 DLLs unavailable")
	}

	var device, devCtx *comObject
	featureLevels := []uint32{0xb100, 0xb000, 0xa100, 0xa000} // 11.1, 11.0, 10.1, 10.0
	var chosenLevel uint32
	hr, _, _ := procD3D11CreateDevice.Call(
		0,
		d3dDriverTypeHardware,
		0,
		d3d11CreateBgra,
		uintptr(unsafe.Pointer(&featureLevels[0])),
		uintptr(len(featureLevels)),
		d3d11SDKVersion,
		uintptr(unsafe.Pointer(&device)),
		uintptr(unsafe.Pointer(&chosenLevel)),
		uintptr(unsafe.Pointer(&devCtx)),
	)
	if hrFailed(hr) || device == nil || devCtx == nil {
		comRelease(device)
		comRelease(devCtx)
		return fmt.Errorf("D3D11CreateDevice failed: 0x%X", uint32(hr))
	}

	var dxgiDev *comObject
	hr, _, _ = syscall.SyscallN(
		device.vtbl[vtblQueryInterface],
		uintptr(unsafe.Pointer(device)),
		uintptr(unsafe.Pointer(&iidIDXGIDevice)),
		uintptr(unsafe.Pointer(&dxgiDev)),
	)
	if hrFailed(hr) || dxgiDev == nil {
		comRelease(devCtx)
		comRelease(device)
		return fmt.Errorf("QueryInterface(IDXGIDevice) failed: 0x%X", uint32(hr))
	}
	defer comRelease(dxgiDev)

	var adapter *comObject
	hr, _, _ = syscall.SyscallN(
		dxgiDev.vtbl[vtblDXGIDeviceGetAdapter],
		uintptr(unsafe.Pointer(dxgiDev)),
		uintptr(unsafe.Pointer(&adapter)),
	)
	if hrFailed(hr) || adapter == nil {
		comRelease(devCtx)
		comRelease(device)
		return fmt.Errorf("IDXGIDevice.GetAdapter failed: 0x%X", uint32(hr))
	}
	defer comRelease(adapter)

	// Find the DXGI output whose desktop rectangle contains the requested region.
	var matchedOut *comObject
	var matchedDesc dxgiOutputDesc
	for idx := uintptr(0); idx < 16; idx++ {
		var outObj *comObject
		hr, _, _ = syscall.SyscallN(
			adapter.vtbl[vtblDXGIAdapterEnumOutputs],
			uintptr(unsafe.Pointer(adapter)),
			idx,
			uintptr(unsafe.Pointer(&outObj)),
		)
		if hrFailed(hr) || outObj == nil {
			break
		}
		var desc dxgiOutputDesc
		hrDesc, _, _ := syscall.SyscallN(
			outObj.vtbl[vtblDXGIOutputGetDesc],
			uintptr(unsafe.Pointer(outObj)),
			uintptr(unsafe.Pointer(&desc)),
		)
		if !hrFailed(hrDesc) && desc.AttachedToDesktop != 0 {
			r := desc.DesktopCoordinates
			if targetX >= int(r.Left) && targetY >= int(r.Top) &&
				targetX+targetW <= int(r.Right) && targetY+targetH <= int(r.Bottom) {
				matchedOut = outObj
				matchedDesc = desc
				break
			}
		}
		comRelease(outObj)
	}
	if matchedOut == nil {
		comRelease(devCtx)
		comRelease(device)
		return errors.New("no single DXGI output covers requested desktop region")
	}
	defer comRelease(matchedOut)

	var out1 *comObject
	hr, _, _ = syscall.SyscallN(
		matchedOut.vtbl[vtblQueryInterface],
		uintptr(unsafe.Pointer(matchedOut)),
		uintptr(unsafe.Pointer(&iidIDXGIOutput1)),
		uintptr(unsafe.Pointer(&out1)),
	)
	if hrFailed(hr) || out1 == nil {
		comRelease(devCtx)
		comRelease(device)
		return fmt.Errorf("QueryInterface(IDXGIOutput1) failed: 0x%X", uint32(hr))
	}
	defer comRelease(out1)

	var dupl *comObject
	hr, _, _ = syscall.SyscallN(
		out1.vtbl[vtblDXGIOutput1DuplicateOutput],
		uintptr(unsafe.Pointer(out1)),
		uintptr(unsafe.Pointer(device)),
		uintptr(unsafe.Pointer(&dupl)),
	)
	if hrFailed(hr) || dupl == nil {
		comRelease(devCtx)
		comRelease(device)
		return fmt.Errorf("IDXGIOutput1.DuplicateOutput failed: 0x%X", uint32(hr))
	}

	d.device = device
	d.ctx = devCtx
	d.dupl = dupl
	d.outputOrigin = matchedDesc.DesktopCoordinates
	d.deviceName = windows.UTF16ToString(matchedDesc.DeviceName[:])
	return nil
}

// captureRegionScaledYCbCr captures [srcX, srcY, srcW, srcH] using DXGI Desktop Duplication
// and converts directly to a pooled 4:2:0 YCbCr image at (dstW x dstH).
func (d *dxgiCapturer) captureRegionScaledYCbCr(srcX, srcY, srcW, srcH, dstW, dstH int) (*image.YCbCr, error) {
	if srcW <= 0 || srcH <= 0 || srcW > maxCapturePixels/srcH {
		return nil, fmt.Errorf("invalid DXGI capture size %dx%d", srcW, srcH)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := d.ensureOutputLocked(srcX, srcY, srcW, srcH); err != nil {
		return nil, err
	}

	// Acquire next desktop frame. Wait up to 80ms on cold start, 15ms when we already have a cached frame.
	// Note: DXGI's initial frame after DuplicateOutput can return S_OK with LastPresentTime==0
	// (cursor-only metadata with an uninitialized black surface). Retry briefly once; if still no
	// present has occurred and we have no cached frame, return an error so the caller seamlessly
	// falls back to GDI BitBlt rather than returning a black frame.
	var frameInfo dxgiOutduplFrameInfo
	var desktopRes *comObject
	var hr uintptr
	maxAttempts := 1
	if len(d.lastFrame) == 0 {
		maxAttempts = 2
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		timeoutMs := uintptr(80)
		if len(d.lastFrame) > 0 {
			timeoutMs = 15
		}
		hr, _, _ = syscall.SyscallN(
			d.dupl.vtbl[vtblDXGIDuplAcquireNextFrame],
			uintptr(unsafe.Pointer(d.dupl)),
			timeoutMs,
			uintptr(unsafe.Pointer(&frameInfo)),
			uintptr(unsafe.Pointer(&desktopRes)),
		)

		if uint32(hr) == dxgiErrorWaitTimeout {
			if len(d.lastFrame) > 0 && d.lastW > 0 && d.lastH > 0 {
				return d.cropAndConvertLocked(srcX, srcY, srcW, srcH, dstW, dstH), nil
			}
			return nil, errors.New("DXGI frame wait timeout with no cached frame")
		}
		if uint32(hr) == dxgiErrorAccessLost {
			d.resetLocked()
			return nil, errors.New("DXGI_ERROR_ACCESS_LOST")
		}
		if hrFailed(hr) || desktopRes == nil {
			d.resetLocked()
			return nil, fmt.Errorf("DXGI AcquireNextFrame failed: 0x%X", uint32(hr))
		}
		if frameInfo.LastPresentTime == 0 && len(d.lastFrame) == 0 {
			comRelease(desktopRes)
			desktopRes = nil
			_, _, _ = syscall.SyscallN(d.dupl.vtbl[vtblDXGIDuplReleaseFrame], uintptr(unsafe.Pointer(d.dupl)))
			continue
		}
		break
	}
	if desktopRes == nil {
		if len(d.lastFrame) > 0 && d.lastW > 0 && d.lastH > 0 {
			return d.cropAndConvertLocked(srcX, srcY, srcW, srcH, dstW, dstH), nil
		}
		return nil, errors.New("DXGI initial frame has no desktop image yet")
	}

	defer func() {
		comRelease(desktopRes)
		if d.dupl != nil {
			_, _, _ = syscall.SyscallN(d.dupl.vtbl[vtblDXGIDuplReleaseFrame], uintptr(unsafe.Pointer(d.dupl)))
		}
	}()

	var tex *comObject
	hr, _, _ = syscall.SyscallN(
		desktopRes.vtbl[vtblQueryInterface],
		uintptr(unsafe.Pointer(desktopRes)),
		uintptr(unsafe.Pointer(&iidID3D11Texture2D)),
		uintptr(unsafe.Pointer(&tex)),
	)
	if hrFailed(hr) || tex == nil {
		return nil, fmt.Errorf("QueryInterface(ID3D11Texture2D) failed: 0x%X", uint32(hr))
	}
	defer comRelease(tex)

	var desc d3d11Texture2DDesc
	_, _, _ = syscall.SyscallN(tex.vtbl[vtblD3D11Tex2DGetDesc], uintptr(unsafe.Pointer(tex)), uintptr(unsafe.Pointer(&desc)))
	if desc.Width == 0 || desc.Height == 0 || desc.Format != dxgiFormatB8G8R8A8UNorm {
		return nil, fmt.Errorf("unsupported DXGI surface %dx%d format=%d", desc.Width, desc.Height, desc.Format)
	}

	if d.staging == nil || d.stagingW != desc.Width || d.stagingH != desc.Height {
		comRelease(d.staging)
		d.staging = nil
		stagingDesc := d3d11Texture2DDesc{
			Width:          desc.Width,
			Height:         desc.Height,
			MipLevels:      1,
			ArraySize:      1,
			Format:         desc.Format,
			SampleCount:    1,
			SampleQuality:  0,
			Usage:          d3d11UsageStaging,
			BindFlags:      0,
			CPUAccessFlags: d3d11CPUAccessRead,
			MiscFlags:      0,
		}
		var st *comObject
		hr, _, _ = syscall.SyscallN(
			d.device.vtbl[vtblD3D11DeviceCreateTexture2D],
			uintptr(unsafe.Pointer(d.device)),
			uintptr(unsafe.Pointer(&stagingDesc)),
			0,
			uintptr(unsafe.Pointer(&st)),
		)
		if hrFailed(hr) || st == nil {
			return nil, fmt.Errorf("CreateTexture2D(staging) failed: 0x%X", uint32(hr))
		}
		d.staging = st
		d.stagingW = desc.Width
		d.stagingH = desc.Height
	}

	_, _, _ = syscall.SyscallN(
		d.ctx.vtbl[vtblD3D11CtxCopyResource],
		uintptr(unsafe.Pointer(d.ctx)),
		uintptr(unsafe.Pointer(d.staging)),
		uintptr(unsafe.Pointer(tex)),
	)

	var mapped d3d11MappedSubresource
	hr, _, _ = syscall.SyscallN(
		d.ctx.vtbl[vtblD3D11CtxMap],
		uintptr(unsafe.Pointer(d.ctx)),
		uintptr(unsafe.Pointer(d.staging)),
		0,
		d3d11MapRead,
		0,
		uintptr(unsafe.Pointer(&mapped)),
	)
	if hrFailed(hr) || mapped.PData == nil {
		return nil, fmt.Errorf("ID3D11DeviceContext.Map failed: 0x%X", uint32(hr))
	}

	outW := int(desc.Width)
	outH := int(desc.Height)
	need := outW * outH * 4
	if cap(d.lastFrame) < need {
		d.lastFrame = make([]byte, need)
	} else {
		d.lastFrame = d.lastFrame[:need]
	}
	pitch := int(mapped.RowPitch)
	rowBytes := outW * 4
	srcSlice := unsafe.Slice((*byte)(mapped.PData), pitch*outH)
	if pitch == rowBytes {
		copy(d.lastFrame, srcSlice[:need])
	} else {
		for y := 0; y < outH; y++ {
			copy(d.lastFrame[y*rowBytes:(y+1)*rowBytes], srcSlice[y*pitch:y*pitch+rowBytes])
		}
	}
	d.lastW = outW
	d.lastH = outH

	_, _, _ = syscall.SyscallN(
		d.ctx.vtbl[vtblD3D11CtxUnmap],
		uintptr(unsafe.Pointer(d.ctx)),
		uintptr(unsafe.Pointer(d.staging)),
		0,
	)

	return d.cropAndConvertLocked(srcX, srcY, srcW, srcH, dstW, dstH), nil
}

func (d *dxgiCapturer) cropAndConvertLocked(srcX, srcY, srcW, srcH, dstW, dstH int) *image.YCbCr {
	relX := srcX - int(d.outputOrigin.Left)
	relY := srcY - int(d.outputOrigin.Top)
	var bgrx []byte
	if relX == 0 && relY == 0 && srcW == d.lastW && srcH == d.lastH {
		bgrx = d.lastFrame
	} else {
		bgrx = make([]byte, srcW*srcH*4)
		for y := 0; y < srcH; y++ {
			srcOff := ((relY+y)*d.lastW + relX) * 4
			dstOff := y * srcW * 4
			copy(bgrx[dstOff:dstOff+srcW*4], d.lastFrame[srcOff:srcOff+srcW*4])
		}
	}

	dst := acquireYCbCr(dstW, dstH)
	if dstW != srcW || dstH != srcH {
		resizeBilinearBGRXToYCbCr(bgrx, srcW, srcH, dstW, dstH, dst)
	} else {
		copyBGRXToYCbCr(bgrx, srcW, srcH, dst)
	}
	return dst
}
