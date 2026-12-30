//go:build windows

package platform

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	clsidVirtualDesktopManager = windows.GUID{
		Data1: 0xaa509086,
		Data2: 0x5ca9,
		Data3: 0x4c25,
		Data4: [8]byte{0x8f, 0x95, 0x58, 0x9d, 0x3c, 0x07, 0xb4, 0x8a},
	}
	iidIVirtualDesktopManager = windows.GUID{
		Data1: 0xa5cd92ff,
		Data2: 0x29be,
		Data3: 0x454c,
		Data4: [8]byte{0x8d, 0x04, 0xd8, 0x28, 0x79, 0xfb, 0x3f, 0x1b},
	}
)

const (
	vtblVDMIsWindowOnCurrent = 3
	vtblVDMGetWindowDesktop  = 4
)

// ManageVirtualDesktop switches Windows 10/11 Virtual Desktops (next, prev, new, close)
// or inspects whether a window belongs to the active virtual desktop via IVirtualDesktopManager.
func (b *windowsBackend) ManageVirtualDesktop(ctx context.Context, req VirtualDesktopRequest) (*VirtualDesktopResult, error) {
	act := strings.ToLower(strings.TrimSpace(req.Action))
	switch act {
	case "next":
		if err := b.KeyboardAction(ctx, KeyboardActionRequest{Action: "key_combo", Keys: []string{"win", "ctrl", "right"}}); err != nil {
			return nil, err
		}
		return &VirtualDesktopResult{Action: act, Status: "switched"}, nil

	case "prev", "previous":
		if err := b.KeyboardAction(ctx, KeyboardActionRequest{Action: "key_combo", Keys: []string{"win", "ctrl", "left"}}); err != nil {
			return nil, err
		}
		return &VirtualDesktopResult{Action: "prev", Status: "switched"}, nil

	case "new", "create":
		if err := b.KeyboardAction(ctx, KeyboardActionRequest{Action: "key_combo", Keys: []string{"win", "ctrl", "d"}}); err != nil {
			return nil, err
		}
		return &VirtualDesktopResult{Action: "new", Status: "created"}, nil

	case "close":
		if err := b.KeyboardAction(ctx, KeyboardActionRequest{Action: "key_combo", Keys: []string{"win", "ctrl", "f4"}}); err != nil {
			return nil, err
		}
		return &VirtualDesktopResult{Action: "close", Status: "closed"}, nil

	case "check_window":
		hwnd := uintptr(req.WindowHandle)
		if hwnd == 0 {
			hwnd, _, _ = procGetForegroundWindow.Call()
		}
		if hwnd == 0 {
			return nil, fmt.Errorf("no target or foreground window found")
		}
		onCur, desktopID, err := checkWindowVirtualDesktop(hwnd)
		if err != nil {
			return nil, err
		}
		return &VirtualDesktopResult{
			Action:           act,
			OnCurrentDesktop: &onCur,
			DesktopID:        desktopID,
			Status:           "ok",
		}, nil

	default:
		return nil, fmt.Errorf("unsupported desktop_manage action %q (use next, prev, new, close, or check_window)", req.Action)
	}
}

func checkWindowVirtualDesktop(hwnd uintptr) (bool, string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	hrInit, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded)
	if hrInit == 0 || hrInit == 1 {
		defer procCoUninitialize.Call()
	}

	var vdm *comObject
	hr, _, _ := procCoCreateInstance.Call(
		uintptr(unsafe.Pointer(&clsidVirtualDesktopManager)),
		0,
		clsctxInprocServer,
		uintptr(unsafe.Pointer(&iidIVirtualDesktopManager)),
		uintptr(unsafe.Pointer(&vdm)),
	)
	if hrFailed(hr) || vdm == nil {
		return false, "", fmt.Errorf("CoCreateInstance(VirtualDesktopManager) failed: 0x%X", uint32(hr))
	}
	defer comRelease(vdm)

	var onCur int32
	hr, _, _ = syscall.SyscallN(
		vdm.vtbl[vtblVDMIsWindowOnCurrent],
		uintptr(unsafe.Pointer(vdm)),
		hwnd,
		uintptr(unsafe.Pointer(&onCur)),
	)
	if hrFailed(hr) {
		return false, "", fmt.Errorf("IsWindowOnCurrentVirtualDesktop failed: 0x%X", uint32(hr))
	}

	var deskGUID windows.GUID
	deskID := ""
	hr2, _, _ := syscall.SyscallN(
		vdm.vtbl[vtblVDMGetWindowDesktop],
		uintptr(unsafe.Pointer(vdm)),
		hwnd,
		uintptr(unsafe.Pointer(&deskGUID)),
	)
	if !hrFailed(hr2) {
		deskID = formatGUID(deskGUID)
	}
	return onCur != 0, deskID, nil
}
