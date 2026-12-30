//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

var (
	procSendInput           = user32.NewProc("SendInput")
	procGetCursorPos        = user32.NewProc("GetCursorPos")
	procSendMessageTimeoutW = user32.NewProc("SendMessageTimeoutW")
	procGetGUIThreadInfo    = user32.NewProc("GetGUIThreadInfo")
	procGetKeyboardLayout   = user32.NewProc("GetKeyboardLayout")
	procVkKeyScanExW        = user32.NewProc("VkKeyScanExW")
	procMapVirtualKeyExW    = user32.NewProc("MapVirtualKeyExW")
	procGetKeyState         = user32.NewProc("GetKeyState")
)

type cursorPoint struct {
	X int32
	Y int32
}

const (
	inputMouse    = 0
	inputKeyboard = 1

	mouseEventFMove        = 0x0001
	mouseEventFLeftDown    = 0x0002
	mouseEventFLeftUp      = 0x0004
	mouseEventFRightDown   = 0x0008
	mouseEventFRightUp     = 0x0010
	mouseEventFMiddleDown  = 0x0020
	mouseEventFMiddleUp    = 0x0040
	mouseEventFWheel       = 0x0800
	mouseEventFHWheel      = 0x1000
	mouseEventFVirtualDesk = 0x4000
	mouseEventFAbsolute    = 0x8000

	wheelDelta = 120

	keyEventFExtendedKey = 0x0001
	keyEventFKeyUp       = 0x0002
	keyEventFUnicode     = 0x0004

	wmNull          = 0x0000
	smtoAbortIfHung = 0x0002
	mapVKVKToVSC    = 0
	vkLShift        = 0xA0
	vkCapital       = 0x14
)

// Exact 64-bit Win32 GUITHREADINFO struct layout (72 bytes on amd64/arm64).
type guiThreadInfo struct {
	CBSize        uint32
	Flags         uint32
	HwndActive    uintptr
	HwndFocus     uintptr
	HwndCapture   uintptr
	HwndMenuOwner uintptr
	HwndMoveSize  uintptr
	HwndCaret     uintptr
	RCCaret       winRect
}

// Exact 64-bit Win32 INPUT struct layouts (40 bytes each on amd64/arm64).
type mouseInput struct {
	DX        int32
	DY        int32
	MouseData uint32
	Flags     uint32
	Time      uint32
	_         uint32
	ExtraInfo uintptr
}

type winMouseInput struct {
	Type uint32
	_    uint32
	MI   mouseInput
}

type keybdInput struct {
	VK        uint16
	Scan      uint16
	Flags     uint32
	Time      uint32
	_         uint32
	ExtraInfo uintptr
	_         [8]byte // pad union to 32 bytes (size of MOUSEINPUT)
}

type winKeybdInput struct {
	Type uint32
	_    uint32
	KI   keybdInput
}

// MouseAction executes mouse movement, clicks, drags, polyline drags, or vertical/horizontal
// wheel scrolling in physical desktop coordinates, with optional modifier keys and human auto-yield.
func (b *windowsBackend) MouseAction(ctx context.Context, req MouseActionRequest) error {
	if err := b.checkHumanAutoYield(); err != nil {
		return err
	}
	downFlag, upFlag, err := mouseButtonFlags(req.Button)
	if err != nil {
		return err
	}

	// Optional modifier keys held for the duration of the mouse action (e.g. Ctrl+scroll, Shift+drag).
	type modKV struct {
		vk  uint16
		ext bool
	}
	var mods []modKV
	for _, m := range req.Modifiers {
		vk, ext, mErr := parseVirtualKey(m)
		if mErr != nil {
			return fmt.Errorf("modifier %q: %w", m, mErr)
		}
		mods = append(mods, modKV{vk: vk, ext: ext})
	}
	if len(mods) > 0 {
		downs := make([]winKeybdInput, 0, len(mods))
		for _, m := range mods {
			downs = append(downs, makeKeyInput(m.vk, m.ext, false))
		}
		if err := sendKeybdInputs(downs); err != nil {
			return err
		}
		defer func() {
			ups := make([]winKeybdInput, 0, len(mods))
			for i := len(mods) - 1; i >= 0; i-- {
				ups = append(ups, makeKeyInput(mods[i].vk, mods[i].ext, true))
			}
			_ = sendKeybdInputs(ups)
		}()
	}

	smooth := b.smoothMouse.Load()
	if req.Smooth != nil {
		smooth = *req.Smooth
	}
	moveTo := func(x, y int) error {
		if err := b.checkHumanAutoYield(); err != nil {
			return err
		}
		var mErr error
		if smooth {
			mErr = smoothMouseMove(ctx, x, y)
		} else {
			mErr = sendMouseMove(x, y)
		}
		if mErr == nil {
			b.recordInjectedCursor(x, y)
		}
		return mErr
	}

	defer b.invalidateUIACache()

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "move":
		return moveTo(req.X, req.Y)
	case "click":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if smooth {
			if err := sleepCtx(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return sendMouseClick(mouseEventFLeftDown, mouseEventFLeftUp)
	case "double_click":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if smooth {
			if err := sleepCtx(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sendMouseClick(mouseEventFLeftDown, mouseEventFLeftUp); err != nil {
			return err
		}
		if err := sleepCtx(ctx, 30*time.Millisecond); err != nil {
			return err
		}
		return sendMouseClick(mouseEventFLeftDown, mouseEventFLeftUp)
	case "right_click":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if smooth {
			if err := sleepCtx(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return sendMouseClick(mouseEventFRightDown, mouseEventFRightUp)
	case "middle_click":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if smooth {
			if err := sleepCtx(ctx, 8*time.Millisecond); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return sendMouseClick(mouseEventFMiddleDown, mouseEventFMiddleUp)
	case "down":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return sendMouseFlags(downFlag, 0)
	case "up":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return sendMouseFlags(upFlag, 0)
	case "drag":
		if err := moveTo(req.X, req.Y); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sendMouseFlags(downFlag, 0); err != nil {
			return err
		}
		vx, vy, vw, vh := getVirtualScreenBounds()
		// Smoothly interpolate drag over 12 eased steps so apps recognize drag gestures reliably.
		const steps = 12
		for i := 1; i <= steps; i++ {
			if err := ctx.Err(); err != nil {
				_ = sendMouseFlags(upFlag, 0)
				return err
			}
			t := easeInOutCubic(float64(i) / float64(steps))
			ix := int(math.Round(float64(req.X) + float64(req.EndX-req.X)*t))
			iy := int(math.Round(float64(req.Y) + float64(req.EndY-req.Y)*t))
			if err := sendMouseMoveInBounds(ix, iy, vx, vy, vw, vh); err != nil {
				_ = sendMouseFlags(upFlag, 0)
				return err
			}
			b.recordInjectedCursor(ix, iy)
			if err := sleepCtx(ctx, 7*time.Millisecond); err != nil {
				_ = sendMouseFlags(upFlag, 0)
				return err
			}
		}
		return sendMouseFlags(upFlag, 0)
	case "drag_path":
		if len(req.Path) < 2 {
			return errors.New("drag_path requires at least 2 points in path")
		}
		if err := moveTo(req.Path[0].X, req.Path[0].Y); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := sendMouseFlags(downFlag, 0); err != nil {
			return err
		}
		vx, vy, vw, vh := getVirtualScreenBounds()
		for seg := 1; seg < len(req.Path); seg++ {
			p0 := req.Path[seg-1]
			p1 := req.Path[seg]
			dist := math.Hypot(float64(p1.X-p0.X), float64(p1.Y-p0.Y))
			segSteps := int(math.Round(dist / 16.0))
			if segSteps < 2 {
				segSteps = 2
			}
			if segSteps > 20 {
				segSteps = 20
			}
			for i := 1; i <= segSteps; i++ {
				if err := ctx.Err(); err != nil {
					_ = sendMouseFlags(upFlag, 0)
					return err
				}
				t := float64(i) / float64(segSteps)
				ix := int(math.Round(float64(p0.X) + float64(p1.X-p0.X)*t))
				iy := int(math.Round(float64(p0.Y) + float64(p1.Y-p0.Y)*t))
				if err := sendMouseMoveInBounds(ix, iy, vx, vy, vw, vh); err != nil {
					_ = sendMouseFlags(upFlag, 0)
					return err
				}
				b.recordInjectedCursor(ix, iy)
				if err := sleepCtx(ctx, 4*time.Millisecond); err != nil {
					_ = sendMouseFlags(upFlag, 0)
					return err
				}
			}
		}
		return sendMouseFlags(upFlag, 0)
	case "scroll":
		if req.X != 0 || req.Y != 0 {
			if err := moveTo(req.X, req.Y); err != nil {
				return err
			}
		}
		delta := req.Delta
		if delta == 0 {
			delta = -3
		}
		return sendMouseFlags(mouseEventFWheel, uint32(int32(delta*wheelDelta)))
	case "hscroll":
		if req.X != 0 || req.Y != 0 {
			if err := moveTo(req.X, req.Y); err != nil {
				return err
			}
		}
		delta := req.Delta
		if delta == 0 {
			delta = 3
		}
		return sendMouseFlags(mouseEventFHWheel, uint32(int32(delta*wheelDelta)))
	default:
		return fmt.Errorf("unsupported mouse action %q (use move, click, double_click, right_click, middle_click, down, up, drag, drag_path, scroll, or hscroll)", req.Action)
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func smoothMouseMove(ctx context.Context, targetX, targetY int) error {
	var cur cursorPoint
	if r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&cur))); r == 0 {
		return sendMouseMove(targetX, targetY)
	}
	startX, startY := int(cur.X), int(cur.Y)
	dist := math.Hypot(float64(targetX-startX), float64(targetY-startY))
	if dist < 8 {
		return sendMouseMove(targetX, targetY)
	}
	steps := int(math.Round(dist / 95.0))
	if steps < 8 {
		steps = 8
	}
	if steps > 12 {
		steps = 12
	}
	vx, vy, vw, vh := getVirtualScreenBounds()
	for i := 1; i <= steps; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		t := easeInOutCubic(float64(i) / float64(steps))
		ix := int(math.Round(float64(startX) + float64(targetX-startX)*t))
		iy := int(math.Round(float64(startY) + float64(targetY-startY)*t))
		if err := sendMouseMoveInBounds(ix, iy, vx, vy, vw, vh); err != nil {
			return err
		}
		if err := sleepCtx(ctx, 5*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func easeInOutCubic(t float64) float64 {
	if t < 0.5 {
		return 4 * t * t * t
	}
	return 1 - math.Pow(-2*t+2, 3)/2
}

func mouseButtonFlags(button string) (down, up uint32, err error) {
	switch strings.ToLower(strings.TrimSpace(button)) {
	case "", "left":
		return mouseEventFLeftDown, mouseEventFLeftUp, nil
	case "right":
		return mouseEventFRightDown, mouseEventFRightUp, nil
	case "middle":
		return mouseEventFMiddleDown, mouseEventFMiddleUp, nil
	default:
		return 0, 0, fmt.Errorf("unsupported mouse button %q (use left, right, or middle)", button)
	}
}

func getVirtualScreenBounds() (vx, vy, vw, vh int) {
	vx = getSystemMetric(smXVirtualScreen)
	vy = getSystemMetric(smYVirtualScreen)
	vw = getSystemMetric(smCXVirtualScreen)
	vh = getSystemMetric(smCYVirtualScreen)
	if vw <= 1 {
		vw = 1920
	}
	if vh <= 1 {
		vh = 1080
	}
	return vx, vy, vw, vh
}

// normalizeMouseCoord maps a physical desktop pixel coordinate to Win32's [0, 65535]
// MOUSEEVENTF_ABSOLUTE|MOUSEEVENTF_VIRTUALDESK space using pixel-center rounding so
// Windows' floor(dx * span / 65536) lands on the exact target pixel with zero off-by-one.
func normalizeMouseCoord(pos, origin, span int) int32 {
	if span <= 1 {
		return 0
	}
	n := int64(math.Floor((float64(pos-origin) + 0.5) * 65536.0 / float64(span)))
	if n < 0 {
		return 0
	}
	if n > 65535 {
		return 65535
	}
	return int32(n)
}

func sendMouseMove(x, y int) error {
	vx, vy, vw, vh := getVirtualScreenBounds()
	return sendMouseMoveInBounds(x, y, vx, vy, vw, vh)
}

func sendMouseMoveInBounds(x, y, vx, vy, vw, vh int) error {
	var in [1]winMouseInput
	in[0] = winMouseInput{
		Type: inputMouse,
		MI: mouseInput{
			DX:    normalizeMouseCoord(x, vx, vw),
			DY:    normalizeMouseCoord(y, vy, vh),
			Flags: mouseEventFMove | mouseEventFAbsolute | mouseEventFVirtualDesk,
		},
	}
	return sendMouseInputs(in[:])
}

func sendMouseClick(downFlag, upFlag uint32) error {
	var in [2]winMouseInput
	in[0] = winMouseInput{Type: inputMouse, MI: mouseInput{Flags: downFlag}}
	in[1] = winMouseInput{Type: inputMouse, MI: mouseInput{Flags: upFlag}}
	return sendMouseInputs(in[:])
}

func sendMouseFlags(flags, data uint32) error {
	var in [1]winMouseInput
	in[0] = winMouseInput{Type: inputMouse, MI: mouseInput{Flags: flags, MouseData: data}}
	return sendMouseInputs(in[:])
}

func sendMouseInputs(inputs []winMouseInput) error {
	if len(inputs) == 0 {
		return nil
	}
	n, _, err := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(inputs[0]),
	)
	if int(n) != len(inputs) {
		return formatSendInputError("mouse", int(n), len(inputs), err)
	}
	return nil
}

func formatSendInputError(kind string, sent, want int, err error) error {
	if err == nil || err == syscall.Errno(0) {
		return fmt.Errorf("SendInput(%s) sent %d/%d (blocked by UIPI/elevated target window or secure desktop)", kind, sent, want)
	}
	return fmt.Errorf("SendInput(%s) sent %d/%d: %w", kind, sent, want, err)
}

// KeyboardAction sends Unicode text, single key presses, or multi-key combos via Win32 SendInput.
func (b *windowsBackend) KeyboardAction(ctx context.Context, req KeyboardActionRequest) error {
	if err := b.checkHumanAutoYield(); err != nil {
		return err
	}
	defer b.invalidateUIACache()
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "type_text":
		return sendUnicodeText(ctx, req.Text)
	case "key_press":
		vk, ext, err := parseVirtualKey(req.Key)
		if err != nil {
			return err
		}
		return sendKeyTap(vk, ext)
	case "key_down":
		vk, ext, err := parseVirtualKey(req.Key)
		if err != nil {
			return err
		}
		var in [1]winKeybdInput
		in[0] = makeKeyInput(vk, ext, false)
		return sendKeybdInputs(in[:])
	case "key_up":
		vk, ext, err := parseVirtualKey(req.Key)
		if err != nil {
			return err
		}
		var in [1]winKeybdInput
		in[0] = makeKeyInput(vk, ext, true)
		return sendKeybdInputs(in[:])
	case "key_combo":
		if len(req.Keys) == 0 {
			return errors.New("keys list is required for key_combo")
		}
		type kv struct {
			vk  uint16
			ext bool
		}
		parsed := make([]kv, 0, len(req.Keys))
		for _, k := range req.Keys {
			vk, ext, err := parseVirtualKey(k)
			if err != nil {
				return err
			}
			parsed = append(parsed, kv{vk: vk, ext: ext})
		}
		// Press all keys down in order, then release in reverse order.
		inputs := make([]winKeybdInput, 0, len(parsed)*2)
		for _, k := range parsed {
			inputs = append(inputs, makeKeyInput(k.vk, k.ext, false))
		}
		for i := len(parsed) - 1; i >= 0; i-- {
			inputs = append(inputs, makeKeyInput(parsed[i].vk, parsed[i].ext, true))
		}
		return sendKeybdInputs(inputs)
	default:
		return fmt.Errorf("unsupported keyboard action %q (use type_text, key_press, key_combo, key_down, or key_up)", req.Action)
	}
}

const (
	asciiVKCharDelay    = 16 * time.Millisecond
	shiftTransitionWait = 16 * time.Millisecond
	unicodeCharDelay    = 28 * time.Millisecond
	unicodeNewlineDelay = 80 * time.Millisecond
	unicodeTabDelay     = 24 * time.Millisecond
)

// unicodeRuneStep encodes a single Unicode rune into one or two Win32 SendInput
// keystroke pairs (2 events each) and its safe inter-unit pacing delay.
// Sending each UTF-16 code unit (including each half of a non-BMP surrogate pair)
// in its own SendInput call with foreground focus-window synchronization and safe pacing
// prevents Windows 11 WinUI 3 / TSF (e.g. Notepad) from overwriting pending VK_PACKET scan codes.
func unicodeRuneStep(r rune) (buf [4]winKeybdInput, count int, delay time.Duration) {
	switch r {
	case '\r':
		return buf, 0, 0
	case '\n':
		buf[0] = makeKeyInput(0x0D, false, false)
		buf[1] = makeKeyInput(0x0D, false, true)
		return buf, 2, unicodeNewlineDelay
	case '\t':
		buf[0] = makeKeyInput(0x09, false, false)
		buf[1] = makeKeyInput(0x09, false, true)
		return buf, 2, unicodeTabDelay
	default:
		if r <= 0xFFFF {
			u16 := uint16(r)
			buf[0] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u16, Flags: keyEventFUnicode}}
			buf[1] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u16, Flags: keyEventFUnicode | keyEventFKeyUp}}
			return buf, 2, unicodeCharDelay
		}
		// Non-BMP character (e.g., emoji): encode both UTF-16 surrogate halves;
		// sendUnicodeText sends buf[0:2] and buf[2:4] as paced separate SendInput calls
		// so the low surrogate cannot overwrite the high surrogate in VK_PACKET state.
		r1, r2 := utf16.EncodeRune(r)
		u1, u2 := uint16(r1), uint16(r2)
		buf[0] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u1, Flags: keyEventFUnicode}}
		buf[1] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u1, Flags: keyEventFUnicode | keyEventFKeyUp}}
		buf[2] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u2, Flags: keyEventFUnicode}}
		buf[3] = winKeybdInput{Type: inputKeyboard, KI: keybdInput{Scan: u2, Flags: keyEventFUnicode | keyEventFKeyUp}}
		return buf, 4, unicodeCharDelay
	}
}

// foregroundFocusTarget resolves the foreground window's active keyboard focus HWND
// (via GetGUIThreadInfo, falling back to the top-level foreground HWND) and its active HKL.
func foregroundFocusTarget() (focusHwnd, hkl uintptr) {
	fgHwnd, _, _ := procGetForegroundWindow.Call()
	if fgHwnd == 0 {
		return 0, 0
	}
	var pid uint32
	tid, _, _ := procGetWindowThreadProcessId.Call(fgHwnd, uintptr(unsafe.Pointer(&pid)))
	if tid == 0 {
		return fgHwnd, 0
	}
	focusHwnd = fgHwnd
	var gti guiThreadInfo
	gti.CBSize = uint32(unsafe.Sizeof(gti))
	if r, _, _ := procGetGUIThreadInfo.Call(tid, uintptr(unsafe.Pointer(&gti))); r != 0 && gti.HwndFocus != 0 {
		focusHwnd = gti.HwndFocus
	}
	hkl, _, _ = procGetKeyboardLayout.Call(tid)
	return focusHwnd, hkl
}

// waitForegroundIdle sends a bounded WM_NULL ping to the active focus window so we don't
// outpace a WinUI 3 / TSF thread while it is busy with layout, spellcheck, or font fallback.
func waitForegroundIdle(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	var res uintptr
	procSendMessageTimeoutW.Call(hwnd, wmNull, 0, 0, smtoAbortIfHung, 100, uintptr(unsafe.Pointer(&res)))
}

// isSafeASCIIVKChar restricts the virtual-key fast path to alphanumeric + space characters
// (which are never dead keys on international layouts) so ASCII text carries exact VK codes
// inside each WM_KEYDOWN and never touches Win32's single-slot VK_PACKET register.
func isSafeASCIIVKChar(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == ' '
}

func resolveASCIIVirtualKey(r rune, hkl uintptr, capsLock bool) (vk, scan uint16, needShift, ok bool) {
	if hkl == 0 || !isSafeASCIIVKChar(r) {
		return 0, 0, false, false
	}
	v, _, _ := procVkKeyScanExW.Call(uintptr(uint16(r)), hkl)
	res := int16(v)
	if res == -1 {
		return 0, 0, false, false
	}
	vk = uint16(uint8(res & 0xFF))
	shiftState := uint8((uint16(res) >> 8) & 0xFF)
	// Only accept unshifted or Shift-only mappings; fall back to KEYEVENTF_UNICODE for Ctrl/Alt/AltGr.
	if shiftState&^uint8(1) != 0 {
		return 0, 0, false, false
	}
	needShift = (shiftState & 1) != 0
	if capsLock && ((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')) {
		needShift = !needShift
	}
	sc, _, _ := procMapVirtualKeyExW.Call(uintptr(vk), mapVKVKToVSC, hkl)
	return vk, uint16(sc), needShift, true
}

func sendUnicodeText(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	focusHwnd, hkl := foregroundFocusTarget()
	capsState, _, _ := procGetKeyState.Call(uintptr(vkCapital))
	capsLock := (capsState & 1) != 0
	shiftScanRaw, _, _ := procMapVirtualKeyExW.Call(uintptr(vkLShift), mapVKVKToVSC, hkl)
	shiftScan := uint16(shiftScanRaw)

	shiftHeld := false
	setShift := func(down bool) error {
		if shiftHeld == down {
			return nil
		}
		var flags uint32
		if !down {
			flags = keyEventFKeyUp
		}
		in := [1]winKeybdInput{{
			Type: inputKeyboard,
			KI:   keybdInput{VK: vkLShift, Scan: shiftScan, Flags: flags},
		}}
		if err := sendKeybdInputs(in[:]); err != nil {
			return err
		}
		shiftHeld = down
		if err := sleepCtx(ctx, shiftTransitionWait); err != nil {
			return err
		}
		waitForegroundIdle(focusHwnd)
		return nil
	}
	defer func() {
		if shiftHeld {
			in := [1]winKeybdInput{{
				Type: inputKeyboard,
				KI:   keybdInput{VK: vkLShift, Scan: shiftScan, Flags: keyEventFKeyUp},
			}}
			_ = sendKeybdInputs(in[:])
		}
	}()

	for _, r := range text {
		if err := ctx.Err(); err != nil {
			return err
		}
		if r == '\r' {
			continue
		}
		if vk, scan, needShift, ok := resolveASCIIVirtualKey(r, hkl, capsLock); ok {
			if err := setShift(needShift); err != nil {
				return err
			}
			tap := [2]winKeybdInput{
				{Type: inputKeyboard, KI: keybdInput{VK: vk, Scan: scan}},
				{Type: inputKeyboard, KI: keybdInput{VK: vk, Scan: scan, Flags: keyEventFKeyUp}},
			}
			if err := sendKeybdInputs(tap[:]); err != nil {
				return err
			}
			if err := sleepCtx(ctx, asciiVKCharDelay); err != nil {
				return err
			}
			waitForegroundIdle(focusHwnd)
			continue
		}

		// Ensure Shift is released before sending KEYEVENTF_UNICODE, Enter, or Tab.
		if err := setShift(false); err != nil {
			return err
		}

		buf, n, delay := unicodeRuneStep(r)
		if n == 0 {
			continue
		}
		// Send each 2-event (down+up) UTF-16 code unit individually with focus-window sync
		// so Windows 11 WinUI 3 / TSF drains every VK_PACKET before the next arrives.
		for off := 0; off < n; off += 2 {
			if err := ctx.Err(); err != nil {
				return err
			}
			waitForegroundIdle(focusHwnd)
			if err := sendKeybdInputs(buf[off : off+2]); err != nil {
				return err
			}
			if err := sleepCtx(ctx, delay); err != nil {
				return err
			}
			waitForegroundIdle(focusHwnd)
		}
	}
	return setShift(false)
}

func sendKeyTap(vk uint16, ext bool) error {
	var in [2]winKeybdInput
	in[0] = makeKeyInput(vk, ext, false)
	in[1] = makeKeyInput(vk, ext, true)
	return sendKeybdInputs(in[:])
}

func makeKeyInput(vk uint16, ext, up bool) winKeybdInput {
	var flags uint32
	if ext {
		flags |= keyEventFExtendedKey
	}
	if up {
		flags |= keyEventFKeyUp
	}
	return winKeybdInput{
		Type: inputKeyboard,
		KI:   keybdInput{VK: vk, Flags: flags},
	}
}

func sendKeybdInputs(inputs []winKeybdInput) error {
	if len(inputs) == 0 {
		return nil
	}
	n, _, err := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(inputs[0]),
	)
	if int(n) != len(inputs) {
		return formatSendInputError("keyboard", int(n), len(inputs), err)
	}
	return nil
}

func parseVirtualKey(raw string) (vk uint16, extended bool, err error) {
	if raw == " " {
		return 0x20, false, nil
	}
	k := strings.ToLower(strings.TrimSpace(raw))
	if len(k) == 1 {
		c := k[0]
		if c >= 'a' && c <= 'z' {
			return uint16(c - 'a' + 'A'), false, nil
		}
		if c >= '0' && c <= '9' {
			return uint16(c), false, nil
		}
	}
	switch k {
	case "ctrl", "control", "lctrl":
		return 0x11, false, nil
	case "rctrl":
		return 0xA3, true, nil
	case "shift", "lshift":
		return 0x10, false, nil
	case "rshift":
		return 0xA1, true, nil
	case "alt", "lalt", "option":
		return 0x12, false, nil
	case "ralt":
		return 0xA5, true, nil
	case "win", "lwin", "meta", "super", "cmd", "command":
		return 0x5B, true, nil
	case "rwin":
		return 0x5C, true, nil
	case "enter", "return":
		return 0x0D, false, nil
	case "tab":
		return 0x09, false, nil
	case "esc", "escape":
		return 0x1B, false, nil
	case "space", "spacebar", " ":
		return 0x20, false, nil
	case "backspace", "bksp", "bs":
		return 0x08, false, nil
	case "delete", "del":
		return 0x2E, true, nil
	case "insert", "ins":
		return 0x2D, true, nil
	case "home":
		return 0x24, true, nil
	case "end":
		return 0x23, true, nil
	case "pageup", "pgup":
		return 0x21, true, nil
	case "pagedown", "pgdn":
		return 0x22, true, nil
	case "up":
		return 0x26, true, nil
	case "down":
		return 0x28, true, nil
	case "left":
		return 0x25, true, nil
	case "right":
		return 0x27, true, nil
	case "printscreen", "prtsc", "prtscn", "print":
		return 0x2C, true, nil
	case "menu", "apps":
		return 0x5D, true, nil
	case "capslock":
		return 0x14, false, nil
	case "f1":
		return 0x70, false, nil
	case "f2":
		return 0x71, false, nil
	case "f3":
		return 0x72, false, nil
	case "f4":
		return 0x73, false, nil
	case "f5":
		return 0x74, false, nil
	case "f6":
		return 0x75, false, nil
	case "f7":
		return 0x76, false, nil
	case "f8":
		return 0x77, false, nil
	case "f9":
		return 0x78, false, nil
	case "f10":
		return 0x79, false, nil
	case "f11":
		return 0x7A, false, nil
	case "f12":
		return 0x7B, false, nil
	case "f13":
		return 0x7C, false, nil
	case "f14":
		return 0x7D, false, nil
	case "f15":
		return 0x7E, false, nil
	case "f16":
		return 0x7F, false, nil
	case "f17":
		return 0x80, false, nil
	case "f18":
		return 0x81, false, nil
	case "f19":
		return 0x82, false, nil
	case "f20":
		return 0x83, false, nil
	case "f21":
		return 0x84, false, nil
	case "f22":
		return 0x85, false, nil
	case "f23":
		return 0x86, false, nil
	case "f24":
		return 0x87, false, nil
	case "volume_mute", "mute":
		return 0xAD, true, nil
	case "volume_down":
		return 0xAE, true, nil
	case "volume_up":
		return 0xAF, true, nil
	case "media_next", "next":
		return 0xB0, true, nil
	case "media_prev", "prev":
		return 0xB1, true, nil
	case "media_stop", "stop":
		return 0xB2, true, nil
	case "media_play_pause", "play_pause":
		return 0xB3, true, nil
	case "-", "minus", "subtract", "dash", "underscore":
		return 0xBD, false, nil
	case "=", "+", "plus", "add", "equal", "equals":
		return 0xBB, false, nil
	case "*", "multiply", "numpad_multiply":
		return 0x6A, false, nil
	case "divide", "numpad_divide":
		return 0x6F, false, nil
	case "numpad_add":
		return 0x6B, false, nil
	case "numpad_subtract":
		return 0x6D, false, nil
	case "decimal", "numpad_decimal":
		return 0x6E, false, nil
	case "numpad0":
		return 0x60, false, nil
	case "numpad1":
		return 0x61, false, nil
	case "numpad2":
		return 0x62, false, nil
	case "numpad3":
		return 0x63, false, nil
	case "numpad4":
		return 0x64, false, nil
	case "numpad5":
		return 0x65, false, nil
	case "numpad6":
		return 0x66, false, nil
	case "numpad7":
		return 0x67, false, nil
	case "numpad8":
		return 0x68, false, nil
	case "numpad9":
		return 0x69, false, nil
	case "[", "lbracket":
		return 0xDB, false, nil
	case "]", "rbracket":
		return 0xDD, false, nil
	case "\\", "backslash":
		return 0xDC, false, nil
	case ";", "semicolon":
		return 0xBA, false, nil
	case "'", "quote":
		return 0xDE, false, nil
	case ",", "comma":
		return 0xBC, false, nil
	case ".", "period":
		return 0xBE, false, nil
	case "/", "slash":
		return 0xBF, false, nil
	case "`", "backtick":
		return 0xC0, false, nil
	default:
		return 0, false, fmt.Errorf("unknown key %q", raw)
	}
}
