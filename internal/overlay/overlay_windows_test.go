//go:build windows

package overlay

import (
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSplitOverlayLabel(t *testing.T) {
	cases := []struct {
		in         string
		wantClient string
		wantAction string
	}{
		{"", "AI", "Active"},
		{"   ", "AI", "Active"},
		{"Clicking Save", "AI", "Clicking Save"},
		{"Gemini · Clicking Save", "Gemini", "Clicking Save"},
		{"  Claude  ·  Typing text  ", "Claude", "Typing text"},
	}
	for _, tc := range cases {
		c, a := splitOverlayLabel(tc.in)
		if c != tc.wantClient || a != tc.wantAction {
			t.Errorf("splitOverlayLabel(%q) = (%q, %q), want (%q, %q)", tc.in, c, a, tc.wantClient, tc.wantAction)
		}
	}
}

func TestParseHexColor(t *testing.T) {
	r, g, b := parseHexColor("#1D6BF3")
	if r != 0x1D || g != 0x6B || b != 0xF3 {
		t.Fatalf("parseHexColor(#1D6BF3) = (%d,%d,%d), want (29,107,243)", r, g, b)
	}
	r, g, b = parseHexColor("invalid")
	if r != 66 || g != 133 || b != 244 {
		t.Fatalf("fallback parseHexColor(invalid) = (%d,%d,%d), want (66,133,244)", r, g, b)
	}
}

func TestOverlayLifecycleAndGDIHandles(t *testing.T) {
	// Disabled overlay returns noop.
	disabled := New(Options{Enabled: false})
	if _, ok := disabled.(noopOverlay); !ok {
		t.Fatalf("expected noopOverlay when disabled, got %T", disabled)
	}

	getResources := user32.NewProc("GetGuiResources")
	gdiHandles := func() uintptr {
		n, _, _ := getResources.Call(uintptr(windows.CurrentProcess()), 0) // GR_GDIOBJECTS
		return n
	}

	// Warm up one cycle so any one-time Win32 font/GDI caches settle.
	warm := New(Options{
		Enabled:         true,
		HideInCapture:   true,
		BorderColorHex:  "#1D6BF3",
		BorderThickness: 8,
		IdleHideAfter:   5 * time.Second,
	})
	warm.Pulse("Test · Warmup")
	time.Sleep(40 * time.Millisecond)
	warm.Hide()
	_ = warm.Close()

	before := gdiHandles()

	ov := New(Options{
		Enabled:         true,
		HideInCapture:   true,
		BorderColorHex:  "#1D6BF3",
		BorderThickness: 8,
		IdleHideAfter:   5 * time.Second,
	})
	for i := 0; i < 20; i++ {
		if i%2 == 0 {
			ov.Pulse("Gemini · Click button")
		} else {
			ov.Pulse("Gemini · Very long action label to test truncation cleanly without overflowing")
		}
		ov.Extend("Gemini · Extending")
	}
	time.Sleep(80 * time.Millisecond)
	ov.Hide()
	time.Sleep(30 * time.Millisecond)
	if err := ov.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	activeOverlayMu.RLock()
	stillActive := activeOverlay
	activeOverlayMu.RUnlock()
	if stillActive != nil {
		t.Error("expected activeOverlay global to be cleared after Close()")
	}

	after := gdiHandles()
	if after > before+2 {
		t.Errorf("GDI handle count grew from %d to %d after overlay Close()", before, after)
	}
}

func TestOverlayMultiMonitorAndNoop(t *testing.T) {
	var noop noopOverlay
	noop.Pulse("x")
	noop.Extend("x")
	noop.Hide()
	if err := noop.Close(); err != nil {
		t.Fatalf("noop Close: %v", err)
	}

	// Verify package-level cached EnumDisplayMonitors callback never exhausts Windows' 2000-slot table.
	for i := 0; i < 2050; i++ {
		mons := enumerateOverlayMonitors()
		if len(mons) == 0 {
			t.Fatalf("enumerateOverlayMonitors call %d returned 0 monitors", i)
		}
	}

	monitors := enumerateOverlayMonitors()
	if len(monitors) == 0 || !monitors[0].Primary {
		t.Fatalf("expected primary monitor at index 0, got %+v", monitors)
	}

	ov := New(Options{
		Enabled:         true,
		HideInCapture:   true,
		BorderColorHex:  "#1D6BF3",
		BorderThickness: 8,
		IdleHideAfter:   5 * time.Second,
	})
	defer ov.Close()

	wo, ok := ov.(*winOverlay)
	if !ok {
		t.Fatalf("expected *winOverlay, got %T", ov)
	}
	if len(wo.borders) != len(monitors) {
		t.Fatalf("got %d border windows, want %d (one per monitor)", len(wo.borders), len(monitors))
	}

	getWindowRect := user32.NewProc("GetWindowRect")
	isWindowVisible := user32.NewProc("IsWindowVisible")

	ov.Pulse("Gemini · Multi-monitor check")
	time.Sleep(100 * time.Millisecond)

	for i, mb := range wo.borders {
		if mb.hwnd == 0 {
			t.Fatalf("monitor %d border hwnd is 0", i)
		}
		var rc winRect
		if r, _, _ := getWindowRect.Call(mb.hwnd, uintptr(unsafe.Pointer(&rc))); r == 0 {
			t.Fatalf("GetWindowRect failed for monitor %d border", i)
		}
		if int(rc.Left) != monitors[i].X || int(rc.Top) != monitors[i].Y ||
			int(rc.Right-rc.Left) != monitors[i].W || int(rc.Bottom-rc.Top) != monitors[i].H {
			t.Errorf("monitor %d border rect = (%d,%d,%dx%d), want (%d,%d,%dx%d)",
				i, rc.Left, rc.Top, rc.Right-rc.Left, rc.Bottom-rc.Top,
				monitors[i].X, monitors[i].Y, monitors[i].W, monitors[i].H)
		}
		if vis, _, _ := isWindowVisible.Call(mb.hwnd); vis == 0 {
			t.Errorf("monitor %d border expected visible after Pulse", i)
		}
	}

	// Status pill must be centered on the primary monitor's top edge.
	if wo.pillHwnd != 0 {
		var pr winRect
		if r, _, _ := getWindowRect.Call(wo.pillHwnd, uintptr(unsafe.Pointer(&pr))); r != 0 {
			if int(pr.Top) != monitors[0].Y {
				t.Errorf("pill Top = %d, want primary Y %d", pr.Top, monitors[0].Y)
			}
			centerX := int(pr.Left+pr.Right) / 2
			wantCenterX := monitors[0].X + monitors[0].W/2
			if centerX < wantCenterX-2 || centerX > wantCenterX+2 {
				t.Errorf("pill center X = %d, want primary center ~%d", centerX, wantCenterX)
			}
		}
	}

	ov.Hide()
	time.Sleep(60 * time.Millisecond)
	for i, mb := range wo.borders {
		if vis, _, _ := isWindowVisible.Call(mb.hwnd); vis != 0 {
			t.Errorf("monitor %d border still visible after Hide", i)
		}
	}
}
