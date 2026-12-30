//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	shell32 = windows.NewLazySystemDLL("shell32.dll")
	dwmapi  = windows.NewLazySystemDLL("dwmapi.dll")

	procEnumWindows              = user32.NewProc("EnumWindows")
	procIsWindow                 = user32.NewProc("IsWindow")
	procIsWindowVisible          = user32.NewProc("IsWindowVisible")
	procGetWindowTextW           = user32.NewProc("GetWindowTextW")
	procGetWindowTextLengthW     = user32.NewProc("GetWindowTextLengthW")
	procGetForegroundWindow      = user32.NewProc("GetForegroundWindow")
	procSetForegroundWindow      = user32.NewProc("SetForegroundWindow")
	procShowWindow               = user32.NewProc("ShowWindow")
	procIsIconic                 = user32.NewProc("IsIconic")
	procIsZoomed                 = user32.NewProc("IsZoomed")
	procSetWindowPos             = user32.NewProc("SetWindowPos")
	procGetWindowLongPtrW        = user32.NewProc("GetWindowLongPtrW")
	procSetWindowLongPtrW        = user32.NewProc("SetWindowLongPtrW")
	procSetLayeredWindowAttrs    = user32.NewProc("SetLayeredWindowAttributes")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procGetWindowThreadProcessId = user32.NewProc("GetWindowThreadProcessId")
	procBringWindowToTop         = user32.NewProc("BringWindowToTop")
	procAttachThreadInput        = user32.NewProc("AttachThreadInput")
	procAllowSetForegroundWindow = user32.NewProc("AllowSetForegroundWindow")
	procGetCurrentThreadId       = kernel32.NewProc("GetCurrentThreadId")

	procDwmGetWindowAttribute = dwmapi.NewProc("DwmGetWindowAttribute")
	procShellExecuteW         = shell32.NewProc("ShellExecuteW")
)

const (
	swMinimize = 6
	swMaximize = 3
	swRestore  = 9
	swShow     = 5

	swpNoSize     = 0x0001
	swpNoMove     = 0x0002
	swpShowWindow = 0x0040
	wmClose       = 0x0010
	dwmwaCloaked  = 14

	hwndTop       = uintptr(0)
	hwndTopMost   = ^uintptr(0) // (HWND)-1
	hwndNoTopMost = ^uintptr(1) // (HWND)-2
	asfwAny       = uintptr(0xFFFFFFFF)

	gwlExStyle      = ^uintptr(19) // GWL_EXSTYLE = -20
	wsExLayered     = uintptr(0x00080000)
	wsExTransparent = uintptr(0x00000020)
	lwaAlpha        = uintptr(0x00000002)
)

// Package-level EnumWindows callback avoids exhausting Go's 2000-slot callback table on Windows.
type enumWindowsState struct {
	fg          uintptr
	filterLower string
	hasDwm      bool
	pidNames    map[uint32]string
	list        []WindowInfo
}

var (
	enumWinOnce sync.Once
	enumWinCB   uintptr
	enumWinSeq  atomic.Uintptr
	enumWinMap  sync.Map
)

func getEnumWindowsCB() uintptr {
	enumWinOnce.Do(func() {
		enumWinCB = syscall.NewCallback(enumWindowsProc)
	})
	return enumWinCB
}

func enumWindowsProc(hwnd uintptr, lParam uintptr) uintptr {
	v, ok := enumWinMap.Load(lParam)
	if !ok {
		return 0
	}
	st := v.(*enumWindowsState)

	if r, _, _ := procIsWindowVisible.Call(hwnd); r == 0 {
		return 1
	}
	// Skip DWM-cloaked UWP windows that aren't actually visible on screen.
	if st.hasDwm {
		var cloaked uint32
		hr, _, _ := procDwmGetWindowAttribute.Call(hwnd, dwmwaCloaked, uintptr(unsafe.Pointer(&cloaked)), unsafe.Sizeof(cloaked))
		if hr == 0 && cloaked != 0 {
			return 1
		}
	}

	title := getWindowTitle(hwnd)
	if title == "" {
		return 1
	}

	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	procName, cached := st.pidNames[pid]
	if !cached {
		procName = queryProcessName(pid)
		st.pidNames[pid] = procName
	}

	if st.filterLower != "" {
		if !strings.Contains(strings.ToLower(title), st.filterLower) &&
			!strings.Contains(strings.ToLower(procName), st.filterLower) {
			return 1
		}
	}

	var rect winRect
	procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
	iconic, _, _ := procIsIconic.Call(hwnd)
	zoomed, _, _ := procIsZoomed.Call(hwnd)

	st.list = append(st.list, WindowInfo{
		Handle:    uint64(hwnd),
		Title:     title,
		Process:   procName,
		PID:       pid,
		X:         int(rect.Left),
		Y:         int(rect.Top),
		Width:     int(rect.Right - rect.Left),
		Height:    int(rect.Bottom - rect.Top),
		Active:    hwnd == st.fg,
		Minimized: iconic != 0,
		Maximized: zoomed != 0,
	})
	return 1
}

// ListWindows enumerates visible top-level desktop windows (skipping cloaked background UWP windows).
func (b *windowsBackend) ListWindows(_ context.Context, filter string) ([]WindowInfo, error) {
	fg, _, _ := procGetForegroundWindow.Call()
	st := &enumWindowsState{
		fg:          fg,
		filterLower: strings.ToLower(strings.TrimSpace(filter)),
		hasDwm:      procDwmGetWindowAttribute.Find() == nil,
		pidNames:    make(map[uint32]string, 32),
		list:        make([]WindowInfo, 0),
	}

	id := enumWinSeq.Add(1)
	enumWinMap.Store(id, st)
	defer enumWinMap.Delete(id)

	procEnumWindows.Call(getEnumWindowsCB(), id)
	return st.list, nil
}

// ManageWindow focuses, resizes, minimizes, maximizes, restores, or closes a window.
func (b *windowsBackend) ManageWindow(ctx context.Context, req WindowManageRequest) (*WindowInfo, error) {
	hwnd := uintptr(req.Handle)
	if hwnd == 0 && strings.TrimSpace(req.TitleContains) != "" {
		wins, err := b.ListWindows(ctx, req.TitleContains)
		if err != nil {
			return nil, err
		}
		if len(wins) == 0 {
			return nil, fmt.Errorf("no window found matching %q", req.TitleContains)
		}
		hwnd = uintptr(wins[0].Handle)
	}
	if hwnd == 0 {
		return nil, errors.New("either handle or title_contains is required")
	}
	if r, _, _ := procIsWindow.Call(hwnd); r == 0 {
		return nil, fmt.Errorf("invalid window handle %d", hwnd)
	}

	defer b.invalidateUIACache()

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "focus":
		forceFocusWindow(hwnd)
	case "minimize":
		procShowWindow.Call(hwnd, swMinimize)
	case "maximize":
		procShowWindow.Call(hwnd, swMaximize)
		forceFocusWindow(hwnd)
	case "restore":
		procShowWindow.Call(hwnd, swRestore)
	case "close":
		procPostMessageW.Call(hwnd, wmClose, 0, 0)
	case "topmost":
		procSetWindowPos.Call(hwnd, hwndTopMost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpShowWindow)
	case "untopmost":
		procSetWindowPos.Call(hwnd, hwndNoTopMost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpShowWindow)
	case "set_opacity":
		op := req.Opacity
		if op < 0.1 || op > 1.0 {
			return nil, errors.New("opacity must be between 0.1 and 1.0")
		}
		exStyle, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlExStyle)
		procSetWindowLongPtrW.Call(hwnd, gwlExStyle, exStyle|wsExLayered)
		alpha := byte(op * 255.0)
		procSetLayeredWindowAttrs.Call(hwnd, 0, uintptr(alpha), lwaAlpha)
	case "click_through":
		exStyle, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlExStyle)
		procSetWindowLongPtrW.Call(hwnd, gwlExStyle, exStyle|wsExLayered|wsExTransparent)
	case "no_click_through":
		exStyle, _, _ := procGetWindowLongPtrW.Call(hwnd, gwlExStyle)
		procSetWindowLongPtrW.Call(hwnd, gwlExStyle, exStyle&^wsExTransparent)
	case "move_resize":
		if req.Width <= 0 || req.Height <= 0 {
			return nil, errors.New("width and height must be > 0 for move_resize")
		}
		procShowWindow.Call(hwnd, swRestore)
		procSetWindowPos.Call(hwnd, hwndTop, uintptr(int32(req.X)), uintptr(int32(req.Y)), uintptr(int32(req.Width)), uintptr(int32(req.Height)), swpShowWindow)
		forceFocusWindow(hwnd)
	case "snap_left", "snap_right", "snap_top_left", "snap_top_right", "snap_bottom_left", "snap_bottom_right", "center", "move_to_display":
		work, err := resolveMonitorWorkRect(ctx, b, hwnd, req.DisplayIndex)
		if err != nil {
			return nil, err
		}
		wx := int(work.Left)
		wy := int(work.Top)
		ww := int(work.Right - work.Left)
		wh := int(work.Bottom - work.Top)
		var tx, ty, tw, th int
		switch action {
		case "snap_left":
			tx, ty, tw, th = wx, wy, ww/2, wh
		case "snap_right":
			tx, ty, tw, th = wx+ww/2, wy, ww-ww/2, wh
		case "snap_top_left":
			tx, ty, tw, th = wx, wy, ww/2, wh/2
		case "snap_top_right":
			tx, ty, tw, th = wx+ww/2, wy, ww-ww/2, wh/2
		case "snap_bottom_left":
			tx, ty, tw, th = wx, wy+wh/2, ww/2, wh-wh/2
		case "snap_bottom_right":
			tx, ty, tw, th = wx+ww/2, wy+wh/2, ww-ww/2, wh-wh/2
		case "center":
			var cur winRect
			procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&cur)))
			tw = int(cur.Right - cur.Left)
			th = int(cur.Bottom - cur.Top)
			if tw <= 0 || tw > ww {
				tw = ww * 3 / 4
			}
			if th <= 0 || th > wh {
				th = wh * 3 / 4
			}
			tx = wx + (ww-tw)/2
			ty = wy + (wh-th)/2
		case "move_to_display":
			var cur winRect
			procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&cur)))
			tw = int(cur.Right - cur.Left)
			th = int(cur.Bottom - cur.Top)
			if tw <= 0 {
				tw = ww * 3 / 4
			}
			if th <= 0 {
				th = wh * 3 / 4
			}
			if tw > ww {
				tw = ww
			}
			if th > wh {
				th = wh
			}
			tx = wx + (ww-tw)/2
			ty = wy + (wh-th)/2
		}
		procShowWindow.Call(hwnd, swRestore)
		procSetWindowPos.Call(hwnd, hwndTop, uintptr(int32(tx)), uintptr(int32(ty)), uintptr(int32(tw)), uintptr(int32(th)), swpShowWindow)
		forceFocusWindow(hwnd)
	default:
		return nil, fmt.Errorf("unsupported window action %q (use focus, minimize, maximize, restore, close, move_resize, snap_left, snap_right, snap_top_left, snap_top_right, snap_bottom_left, snap_bottom_right, center, topmost, untopmost, or move_to_display)", req.Action)
	}

	// Return updated snapshot if window still exists.
	var rect winRect
	procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect)))
	var pid uint32
	procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	fg, _, _ := procGetForegroundWindow.Call()
	iconic, _, _ := procIsIconic.Call(hwnd)
	zoomed, _, _ := procIsZoomed.Call(hwnd)
	return &WindowInfo{
		Handle:    uint64(hwnd),
		Title:     getWindowTitle(hwnd),
		Process:   queryProcessName(pid),
		PID:       pid,
		X:         int(rect.Left),
		Y:         int(rect.Top),
		Width:     int(rect.Right - rect.Left),
		Height:    int(rect.Bottom - rect.Top),
		Active:    hwnd == fg,
		Minimized: iconic != 0,
		Maximized: zoomed != 0,
	}, nil
}

// LaunchApp opens an application, executable, file, folder, or URL via ShellExecuteW.
func (b *windowsBackend) LaunchApp(_ context.Context, target, args, workingDir string) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("target is required")
	}
	verbPtr, _ := windows.UTF16PtrFromString("open")
	filePtr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return err
	}
	var argsPtr *uint16
	if args != "" {
		argsPtr, err = windows.UTF16PtrFromString(args)
		if err != nil {
			return err
		}
	}
	var dirPtr *uint16
	if workingDir != "" {
		dirPtr, err = windows.UTF16PtrFromString(workingDir)
		if err != nil {
			return err
		}
	}

	// ShellExecuteW expects STA COM initialization on the calling thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	hr, _, _ := procCoInitializeEx.Call(0, coinitApartmentThreaded|coinitDisableOLE1DDE)
	if hr == 0 || hr == 1 {
		defer procCoUninitialize.Call()
	}

	r, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verbPtr)),
		uintptr(unsafe.Pointer(filePtr)),
		uintptr(unsafe.Pointer(argsPtr)),
		uintptr(unsafe.Pointer(dirPtr)),
		swShow,
	)
	if r <= 32 {
		if callErr == nil || callErr == syscall.Errno(0) {
			return fmt.Errorf("ShellExecuteW(%q) failed (code %d)", target, r)
		}
		return fmt.Errorf("ShellExecuteW(%q) failed (code %d): %w", target, r, callErr)
	}
	return nil
}

func getWindowTitle(hwnd uintptr) string {
	n, _, _ := procGetWindowTextLengthW.Call(hwnd)
	if n == 0 {
		return ""
	}
	buf := make([]uint16, n+1)
	procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return strings.TrimSpace(windows.UTF16ToString(buf))
}

func resolveMonitorWorkRect(ctx context.Context, b *windowsBackend, hwnd uintptr, displayIndex int) (winRect, error) {
	if displayIndex >= 0 {
		displays, err := b.ListDisplays(ctx)
		if err != nil {
			return winRect{}, err
		}
		if displayIndex >= len(displays) {
			return winRect{}, fmt.Errorf("display_index %d out of range (found %d displays)", displayIndex, len(displays))
		}
		d := displays[displayIndex]
		// Query MonitorFromPoint at center of target monitor to get its true taskbar-excluded Work rect.
		cx := int32(d.X + d.Width/2)
		cy := int32(d.Y + d.Height/2)
		if hMon, _, _ := procMonitorFromPoint.Call(packWinPoint(int(cx), int(cy)), monitorDefaultToNearest); hMon != 0 {
			var mi monitorInfoExW
			mi.Size = uint32(unsafe.Sizeof(mi))
			if r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
				return mi.Work, nil
			}
		}
		return winRect{Left: int32(d.X), Top: int32(d.Y), Right: int32(d.X + d.Width), Bottom: int32(d.Y + d.Height)}, nil
	}
	if hMon, _, _ := procMonitorFromWindow.Call(hwnd, monitorDefaultToNearest); hMon != 0 {
		var mi monitorInfoExW
		mi.Size = uint32(unsafe.Sizeof(mi))
		if r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
			return mi.Work, nil
		}
	}
	displays, err := b.ListDisplays(ctx)
	if err != nil {
		return winRect{}, err
	}
	d := displays[0]
	return winRect{Left: int32(d.X), Top: int32(d.Y), Right: int32(d.X + d.Width), Bottom: int32(d.Y + d.Height)}, nil
}

func queryProcessName(pid uint32) string {
	if pid == 0 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return ""
	}
	return filepath.Base(windows.UTF16ToString(buf[:size]))
}

// forceFocusWindow reliably brings hwnd to the foreground even when called from a
// background process while another application holds the Windows foreground lock.
func forceFocusWindow(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if iconic, _, _ := procIsIconic.Call(hwnd); iconic != 0 {
		procShowWindow.Call(hwnd, swRestore)
	} else {
		procShowWindow.Call(hwnd, swShow)
	}

	procAllowSetForegroundWindow.Call(asfwAny)

	fg, _, _ := procGetForegroundWindow.Call()
	curTID, _, _ := procGetCurrentThreadId.Call()
	var fgPID, targetPID uint32
	var fgTID, targetTID uintptr
	if fg != 0 {
		fgTID, _, _ = procGetWindowThreadProcessId.Call(fg, uintptr(unsafe.Pointer(&fgPID)))
	}
	targetTID, _, _ = procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&targetPID)))

	attachedFg := false
	if fgTID != 0 && fgTID != curTID {
		r, _, _ := procAttachThreadInput.Call(curTID, fgTID, 1)
		attachedFg = r != 0
	}
	attachedTarget := false
	if targetTID != 0 && targetTID != curTID && targetTID != fgTID {
		r, _, _ := procAttachThreadInput.Call(curTID, targetTID, 1)
		attachedTarget = r != 0
	}

	// Briefly lift via TOPMOST -> NOTOPMOST so UWP/WinUI windows reliably jump above the current app.
	procSetWindowPos.Call(hwnd, hwndTopMost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpShowWindow)
	procSetWindowPos.Call(hwnd, hwndNoTopMost, 0, 0, 0, 0, swpNoMove|swpNoSize|swpShowWindow)
	procBringWindowToTop.Call(hwnd)
	procSetForegroundWindow.Call(hwnd)

	if attachedTarget {
		procAttachThreadInput.Call(curTID, targetTID, 0)
	}
	if attachedFg {
		procAttachThreadInput.Call(curTID, fgTID, 0)
	}

	// Fallback: if Windows foreground lock still blocked activation, send a quick Alt tap
	// to clear the lock timeout and retry SetForegroundWindow.
	if curFg, _, _ := procGetForegroundWindow.Call(); curFg != hwnd {
		_ = sendKeyTap(0x12, false) // VK_MENU (Alt)
		time.Sleep(25 * time.Millisecond)
		procBringWindowToTop.Call(hwnd)
		procSetForegroundWindow.Call(hwnd)
	}
}
