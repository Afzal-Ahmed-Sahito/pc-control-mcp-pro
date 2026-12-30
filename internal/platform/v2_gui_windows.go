//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procChildWindowFromPointEx = user32.NewProc("ChildWindowFromPointEx")
	procMapWindowPoints        = user32.NewProc("MapWindowPoints")
	procClientToScreenV2       = user32.NewProc("ClientToScreen")
	procScreenToClientV2       = user32.NewProc("ScreenToClient")
)

const (
	wmLButtonDown   = 0x0201
	wmLButtonUp     = 0x0202
	wmLButtonDblClk = 0x0203
	wmRButtonDown   = 0x0204
	wmRButtonUp     = 0x0205
	wmMouseWheel    = 0x020A
	wmKeyDownMsg    = 0x0100
	wmKeyUpMsg      = 0x0101
	wmCharMsg       = 0x0102

	mkLButton = 0x0001
	mkRButton = 0x0002

	cwpSkipInvisible = 0x0001
	cwpSkipDisabled  = 0x0002
)

func makeLParam(x, y int) uintptr {
	return uintptr(uint16(int16(x))) | (uintptr(uint16(int16(y))) << 16)
}

// resolveChildAtClient drills down into nested Win32 child windows at client point (x, y)
// so background clicks hit inner Edit/Button controls accurately without focusing the window.
func resolveChildAtClient(hwnd uintptr, x, y int) (uintptr, int, int) {
	cur := hwnd
	pt := cursorPoint{X: int32(x), Y: int32(y)}
	for depth := 0; depth < 12; depth++ {
		child, _, _ := procChildWindowFromPointEx.Call(
			cur,
			packWinPoint(int(pt.X), int(pt.Y)),
			cwpSkipInvisible|cwpSkipDisabled,
		)
		if child == 0 || child == cur {
			break
		}
		// Map client coords from cur -> child.
		_, _, _ = procMapWindowPoints.Call(cur, child, uintptr(unsafe.Pointer(&pt)), 1)
		cur = child
	}
	return cur, int(pt.X), int(pt.Y)
}

// SendToWindow posts Win32 mouse/keyboard messages directly to a background window handle
// without focusing it or moving the user's physical mouse cursor.
func (b *windowsBackend) SendToWindow(ctx context.Context, req WindowSendRequest) error {
	hwnd := uintptr(req.Handle)
	if hwnd == 0 && strings.TrimSpace(req.TitleContains) != "" {
		wins, err := b.ListWindows(ctx, req.TitleContains)
		if err != nil {
			return err
		}
		if len(wins) == 0 {
			return fmt.Errorf("no window found matching %q", req.TitleContains)
		}
		hwnd = uintptr(wins[0].Handle)
	}
	if hwnd == 0 {
		return errors.New("either handle or title_contains is required")
	}
	if r, _, _ := procIsWindow.Call(hwnd); r == 0 {
		return fmt.Errorf("invalid window handle %d", hwnd)
	}

	defer b.invalidateUIACache()

	// Optionally convert physical screen coordinates (from ui_inspect / desktop_snapshot)
	// into window client-area coordinates using Win32 ScreenToClient.
	inX, inY := req.X, req.Y
	cs := strings.ToLower(strings.TrimSpace(req.CoordSpace))
	switch cs {
	case "", "client":
	case "screen", "desktop", "physical":
		pt := cursorPoint{X: int32(inX), Y: int32(inY)}
		if r, _, _ := procScreenToClientV2.Call(hwnd, uintptr(unsafe.Pointer(&pt))); r == 0 {
			return fmt.Errorf("ScreenToClient failed for handle %d", hwnd)
		}
		inX, inY = int(pt.X), int(pt.Y)
	default:
		return fmt.Errorf("unsupported coord_space %q (use client or screen)", req.CoordSpace)
	}

	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "click":
		target, cx, cy := resolveChildAtClient(hwnd, inX, inY)
		lp := makeLParam(cx, cy)
		procPostMessageW.Call(target, wmLButtonDown, mkLButton, lp)
		if err := sleepCtx(ctx, 15*time.Millisecond); err != nil {
			return err
		}
		procPostMessageW.Call(target, wmLButtonUp, 0, lp)
		return nil

	case "double_click":
		target, cx, cy := resolveChildAtClient(hwnd, inX, inY)
		lp := makeLParam(cx, cy)
		procPostMessageW.Call(target, wmLButtonDown, mkLButton, lp)
		procPostMessageW.Call(target, wmLButtonUp, 0, lp)
		if err := sleepCtx(ctx, 25*time.Millisecond); err != nil {
			return err
		}
		procPostMessageW.Call(target, wmLButtonDblClk, mkLButton, lp)
		procPostMessageW.Call(target, wmLButtonUp, 0, lp)
		return nil

	case "right_click":
		target, cx, cy := resolveChildAtClient(hwnd, inX, inY)
		lp := makeLParam(cx, cy)
		procPostMessageW.Call(target, wmRButtonDown, mkRButton, lp)
		if err := sleepCtx(ctx, 15*time.Millisecond); err != nil {
			return err
		}
		procPostMessageW.Call(target, wmRButtonUp, 0, lp)
		return nil

	case "scroll":
		target, cx, cy := resolveChildAtClient(hwnd, inX, inY)
		delta := req.Delta
		if delta == 0 {
			delta = -3
		}
		// WM_MOUSEWHEEL expects screen coordinates in lParam and delta in high word of wParam.
		pt := cursorPoint{X: int32(cx), Y: int32(cy)}
		procClientToScreenV2.Call(target, uintptr(unsafe.Pointer(&pt)))
		wp := uintptr(uint32(int16(delta*wheelDelta)) << 16)
		lp := makeLParam(int(pt.X), int(pt.Y))
		procPostMessageW.Call(target, wmMouseWheel, wp, lp)
		return nil

	case "key_press":
		vk, _, err := parseVirtualKey(req.Key)
		if err != nil {
			return err
		}
		target := resolveWindowKeyboardTarget(hwnd)
		procPostMessageW.Call(target, wmKeyDownMsg, uintptr(vk), 0)
		if err := sleepCtx(ctx, 15*time.Millisecond); err != nil {
			return err
		}
		procPostMessageW.Call(target, wmKeyUpMsg, uintptr(vk), 0xC0000001)
		return nil

	case "type_text":
		target := resolveWindowKeyboardTarget(hwnd)
		for _, r := range req.Text {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch r {
			case '\r':
				continue
			case '\n':
				procPostMessageW.Call(target, wmKeyDownMsg, 0x0D, 0)
				procPostMessageW.Call(target, wmCharMsg, 0x0D, 0)
				procPostMessageW.Call(target, wmKeyUpMsg, 0x0D, 0xC0000001)
			default:
				for _, u16 := range utf16.Encode([]rune{r}) {
					procPostMessageW.Call(target, wmCharMsg, uintptr(u16), 0)
				}
			}
		}
		return nil

	default:
		return fmt.Errorf("unsupported window_send action %q (use click, double_click, right_click, scroll, key_press, or type_text)", req.Action)
	}
}

func resolveWindowKeyboardTarget(hwnd uintptr) uintptr {
	var pid uint32
	tid, _, _ := procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if tid != 0 {
		var gti guiThreadInfo
		gti.CBSize = uint32(unsafe.Sizeof(gti))
		if r, _, _ := procGetGUIThreadInfo.Call(tid, uintptr(unsafe.Pointer(&gti))); r != 0 && gti.HwndFocus != 0 {
			return gti.HwndFocus
		}
	}
	// Fallback: check if there's an inner child at center (e.g. classic Notepad Edit control).
	var rect winRect
	if r, _, _ := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect))); r != 0 {
		w := int(rect.Right - rect.Left)
		h := int(rect.Bottom - rect.Top)
		if w > 20 && h > 40 {
			child, _, _ := resolveChildAtClient(hwnd, w/2, h/2)
			if child != 0 {
				return child
			}
		}
	}
	return hwnd
}

// InspectPixel captures a single physical pixel or small region (up to 256x256) and returns
// its exact RGB, #RRGGBB hex color, and BT.709 relative luminance.
func (b *windowsBackend) InspectPixel(ctx context.Context, x, y, w, h int) (*PixelInspectResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if w <= 0 {
		w = 1
	}
	if h <= 0 {
		h = 1
	}
	if w > 256 {
		w = 256
	}
	if h > 256 {
		h = 256
	}
	vx, vy, vw, vh := getVirtualScreenBounds()
	if vw > 0 && vh > 0 {
		if x < vx || y < vy || x >= vx+vw || y >= vy+vh {
			return nil, fmt.Errorf("pixel coordinate (%d,%d) is outside virtual desktop bounds (%d,%d,%dx%d)", x, y, vx, vy, vw, vh)
		}
	}

	rgba, err := captureGDI(w, h, func(screenDC, memDC uintptr) error {
		if ok, _, callErr := procBitBlt.Call(
			memDC, 0, 0, uintptr(w), uintptr(h),
			screenDC, uintptr(int32(x)), uintptr(int32(y)),
			srcCopy|captureBlt,
		); ok == 0 {
			return captureError("BitBlt", callErr)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	var sumR, sumG, sumB uint64
	total := uint64(w * h)
	for py := 0; py < h; py++ {
		row := rgba.Pix[py*rgba.Stride : py*rgba.Stride+w*4]
		for px := 0; px < w; px++ {
			off := px * 4
			sumR += uint64(row[off])
			sumG += uint64(row[off+1])
			sumB += uint64(row[off+2])
		}
	}
	r := uint8((sumR + total/2) / total)
	g := uint8((sumG + total/2) / total)
	bl := uint8((sumB + total/2) / total)
	lum := (0.2126*float64(r) + 0.7152*float64(g) + 0.0722*float64(bl)) / 255.0

	return &PixelInspectResult{
		X:         x,
		Y:         y,
		Width:     w,
		Height:    h,
		R:         r,
		G:         g,
		B:         bl,
		Hex:       fmt.Sprintf("#%02X%02X%02X", r, g, bl),
		Luminance: math.Round(lum*1000) / 1000,
	}, nil
}

// --- Native UIA TextPattern + Exact Readable Text Tree Extraction ---

var iidUIATextPattern = windows.GUID{
	Data1: 0x32eba289,
	Data2: 0x3583,
	Data3: 0x42c9,
	Data4: [8]byte{0x9c, 0x59, 0x3b, 0x6d, 0x9a, 0x1e, 0x9b, 0x6a},
}

const (
	uiaPatternText             = 10014
	uiaPropIsTextPatternAvail  = 30040
	vtblTextPatGetSelection    = 5
	vtblTextPatDocumentRange   = 7
	vtblTextRangeGetText       = 12
	vtblTextRangeArrGetLength  = 3
	vtblTextRangeArrGetElement = 4
)

// ReadUIText extracts 100% exact text from the target or foreground window using native
// Windows UI Automation TextPattern (DocumentRange / GetSelection), falling back to
// top-to-bottom sorted readable UIA tree elements (Text, Edit, Document, ListItem).
func (b *windowsBackend) ReadUIText(ctx context.Context, opts UIReadTextOptions) (*UIReadTextResult, error) {
	maxChars := opts.MaxChars
	if maxChars <= 0 {
		maxChars = 16000
	}
	if maxChars > 100000 {
		maxChars = 100000
	}

	explicitTarget := opts.WindowHandle != 0
	hwnd := uintptr(opts.WindowHandle)
	if hwnd == 0 {
		hwnd, _, _ = procGetForegroundWindow.Call()
	}
	if hwnd == 0 {
		return nil, errors.New("no foreground window found")
	}
	if r, _, _ := procIsWindow.Call(hwnd); r == 0 {
		return nil, fmt.Errorf("invalid window handle %d", hwnd)
	}
	title := getWindowTitle(hwnd)

	text, method, err := b.comUIA.readText(ctx, hwnd, explicitTarget, opts.SelectionOnly, maxChars)
	if err != nil {
		return nil, err
	}
	truncated := false
	if len([]rune(text)) > maxChars {
		runes := []rune(text)
		text = string(runes[:maxChars])
		truncated = true
	}
	return &UIReadTextResult{
		WindowTitle: title,
		Text:        strings.TrimSpace(text),
		Method:      method,
		Truncated:   truncated,
	}, nil
}

func (s *comUIASession) readText(hwnd uintptr, explicitTarget, selectionOnly bool, maxChars int) (string, string, error) {
	// 1. Check the keyboard-focused element ONLY when no explicit background window_handle was
	// requested (or when reading current text selection), preventing cross-window text leaks.
	if !explicitTarget || selectionOnly {
		var focused *comObject
		hr, _, _ := syscall.SyscallN(
			s.uia.vtbl[vtblUIAGetFocusedElementBuildCache],
			uintptr(unsafe.Pointer(s.uia)),
			uintptr(unsafe.Pointer(s.cacheReqFull)),
			uintptr(unsafe.Pointer(&focused)),
		)
		if !hrFailed(hr) && focused != nil {
			if txt, ok := extractTextFromPattern(focused, selectionOnly, maxChars); ok && strings.TrimSpace(txt) != "" {
				comRelease(focused)
				method := "uia_text_pattern"
				if selectionOnly {
					method = "uia_selection"
				}
				return txt, method, nil
			}
			if !selectionOnly {
				if txt, ok := extractValueFromPattern(focused); ok && strings.TrimSpace(txt) != "" {
					comRelease(focused)
					return txt, "uia_value_pattern", nil
				}
			}
			comRelease(focused)
		}
	}
	if selectionOnly {
		return "", "uia_selection", nil
	}

	// 2. Search target window for elements exposing TextPattern (Notepad, Chrome, VS Code, terminals).
	var root *comObject
	hr, _, _ := syscall.SyscallN(
		s.uia.vtbl[vtblUIAElementFromHandle],
		uintptr(unsafe.Pointer(s.uia)),
		hwnd,
		uintptr(unsafe.Pointer(&root)),
	)
	if hrFailed(hr) || root == nil {
		return "", "uia_tree", nil
	}
	defer comRelease(root)

	vTrue := makeVariantBool(true)
	var textPatCond *comObject
	hr, _, _ = syscall.SyscallN(
		s.uia.vtbl[vtblUIACreatePropertyCondition],
		uintptr(unsafe.Pointer(s.uia)),
		uintptr(uiaPropIsTextPatternAvail),
		uintptr(unsafe.Pointer(&vTrue)),
		uintptr(unsafe.Pointer(&textPatCond)),
	)
	if !hrFailed(hr) && textPatCond != nil {
		defer comRelease(textPatCond)
		var arr *comObject
		hr, _, _ = syscall.SyscallN(
			root.vtbl[vtblElemFindAllBuildCache],
			uintptr(unsafe.Pointer(root)),
			uiaTreeScopeDescendants,
			uintptr(unsafe.Pointer(textPatCond)),
			uintptr(unsafe.Pointer(s.cacheReqFull)),
			uintptr(unsafe.Pointer(&arr)),
		)
		if !hrFailed(hr) && arr != nil {
			defer comRelease(arr)
			var length int32
			_, _, _ = syscall.SyscallN(arr.vtbl[vtblArrGetLength], uintptr(unsafe.Pointer(arr)), uintptr(unsafe.Pointer(&length)))
			var parts []string
			totalLen := 0
			for i := int32(0); i < length && i < 12 && totalLen < maxChars; i++ {
				var el *comObject
				if hrE, _, _ := syscall.SyscallN(arr.vtbl[vtblArrGetElement], uintptr(unsafe.Pointer(arr)), uintptr(i), uintptr(unsafe.Pointer(&el))); !hrFailed(hrE) && el != nil {
					if txt, ok := extractTextFromPattern(el, false, maxChars-totalLen); ok {
						trimmed := strings.TrimSpace(txt)
						if trimmed != "" {
							parts = append(parts, trimmed)
							totalLen += len(trimmed)
						}
					}
					comRelease(el)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n\n"), "uia_text_pattern", nil
			}
		}
	}

	// 2b. Search target window for elements exposing ValuePattern (WinForms TextBox, classic Win32 Edit,
	// ComboBox, address bars) and read full untruncated ValuePattern.CurrentValue!
	var valPatCond *comObject
	hr, _, _ = syscall.SyscallN(
		s.uia.vtbl[vtblUIACreatePropertyCondition],
		uintptr(unsafe.Pointer(s.uia)),
		uintptr(uiaPropIsValuePatternAvail),
		uintptr(unsafe.Pointer(&vTrue)),
		uintptr(unsafe.Pointer(&valPatCond)),
	)
	if !hrFailed(hr) && valPatCond != nil {
		defer comRelease(valPatCond)
		var arr *comObject
		hr, _, _ = syscall.SyscallN(
			root.vtbl[vtblElemFindAllBuildCache],
			uintptr(unsafe.Pointer(root)),
			uiaTreeScopeDescendants,
			uintptr(unsafe.Pointer(valPatCond)),
			uintptr(unsafe.Pointer(s.cacheReqFull)),
			uintptr(unsafe.Pointer(&arr)),
		)
		if !hrFailed(hr) && arr != nil {
			defer comRelease(arr)
			var length int32
			_, _, _ = syscall.SyscallN(arr.vtbl[vtblArrGetLength], uintptr(unsafe.Pointer(arr)), uintptr(unsafe.Pointer(&length)))
			var parts []string
			totalLen := 0
			for i := int32(0); i < length && i < 16 && totalLen < maxChars; i++ {
				var el *comObject
				if hrE, _, _ := syscall.SyscallN(arr.vtbl[vtblArrGetElement], uintptr(unsafe.Pointer(arr)), uintptr(i), uintptr(unsafe.Pointer(&el))); !hrFailed(hrE) && el != nil {
					if txt, ok := extractValueFromPattern(el); ok {
						trimmed := strings.TrimSpace(txt)
						if trimmed != "" {
							parts = append(parts, trimmed)
							totalLen += len(trimmed)
						}
					}
					comRelease(el)
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "\n\n"), "uia_value_pattern", nil
			}
		}
	}

	// 3. Fallback: collect all visible readable elements in the window sorted top-to-bottom, left-to-right.
	elems, err := s.inspect(comUIAReq{
		kind:            comUIAReqInspect,
		hwnd:            hwnd,
		maxElements:     350,
		interactiveOnly: false,
	})
	if err != nil {
		return "", "uia_tree", err
	}
	sort.SliceStable(elems, func(i, j int) bool {
		dy := elems[i].Y - elems[j].Y
		if dy < -10 || dy > 10 {
			return elems[i].Y < elems[j].Y
		}
		return elems[i].X < elems[j].X
	})
	var sb strings.Builder
	seen := make(map[string]struct{}, len(elems))
	for _, el := range elems {
		piece := strings.TrimSpace(el.Value)
		if piece == "" {
			piece = strings.TrimSpace(el.Name)
		}
		if piece == "" {
			continue
		}
		if _, dup := seen[piece]; dup {
			continue
		}
		seen[piece] = struct{}{}
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(piece)
		if sb.Len() >= maxChars {
			break
		}
	}
	return sb.String(), "uia_tree", nil
}

func extractTextFromPattern(el *comObject, selectionOnly bool, maxChars int) (string, bool) {
	pat, err := getCurrentPatternAs(el, uiaPatternText, &iidUIATextPattern)
	if err != nil || pat == nil {
		return "", false
	}
	defer comRelease(pat)

	if selectionOnly {
		var arr *comObject
		hr, _, _ := syscall.SyscallN(pat.vtbl[vtblTextPatGetSelection], uintptr(unsafe.Pointer(pat)), uintptr(unsafe.Pointer(&arr)))
		if hrFailed(hr) || arr == nil {
			return "", false
		}
		defer comRelease(arr)
		var count int32
		_, _, _ = syscall.SyscallN(arr.vtbl[vtblTextRangeArrGetLength], uintptr(unsafe.Pointer(arr)), uintptr(unsafe.Pointer(&count)))
		var parts []string
		for i := int32(0); i < count; i++ {
			var rng *comObject
			if hrR, _, _ := syscall.SyscallN(arr.vtbl[vtblTextRangeArrGetElement], uintptr(unsafe.Pointer(arr)), uintptr(i), uintptr(unsafe.Pointer(&rng))); !hrFailed(hrR) && rng != nil {
				var bstr *uint16
				if hrT, _, _ := syscall.SyscallN(rng.vtbl[vtblTextRangeGetText], uintptr(unsafe.Pointer(rng)), uintptr(int32(maxChars)), uintptr(unsafe.Pointer(&bstr))); !hrFailed(hrT) {
					if s := readAndFreeBSTR(bstr); s != "" {
						parts = append(parts, s)
					}
				}
				comRelease(rng)
			}
		}
		return strings.Join(parts, "\n"), len(parts) > 0
	}

	var docRange *comObject
	hr, _, _ := syscall.SyscallN(pat.vtbl[vtblTextPatDocumentRange], uintptr(unsafe.Pointer(pat)), uintptr(unsafe.Pointer(&docRange)))
	if hrFailed(hr) || docRange == nil {
		return "", false
	}
	defer comRelease(docRange)

	var bstr *uint16
	hr, _, _ = syscall.SyscallN(docRange.vtbl[vtblTextRangeGetText], uintptr(unsafe.Pointer(docRange)), uintptr(int32(maxChars)), uintptr(unsafe.Pointer(&bstr)))
	if hrFailed(hr) {
		return "", false
	}
	return readAndFreeBSTR(bstr), true
}

func extractValueFromPattern(el *comObject) (string, bool) {
	pat, err := getCurrentPatternAs(el, uiaPatternValue, &iidUIAValuePattern)
	if err != nil || pat == nil {
		return "", false
	}
	defer comRelease(pat)
	var bstr *uint16
	hr, _, _ := syscall.SyscallN(pat.vtbl[vtblValuePatternGetCurrentValue], uintptr(unsafe.Pointer(pat)), uintptr(unsafe.Pointer(&bstr)))
	if hrFailed(hr) {
		return "", false
	}
	return readAndFreeBSTR(bstr), true
}
