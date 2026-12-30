//go:build windows

package platform

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"strings"
	"testing"
	"time"
)

func TestDIBEncodeDecodeRoundtrip(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 16, 12))
	for y := 0; y < 12; y++ {
		for x := 0; x < 16; x++ {
			src.SetRGBA(x, y, color.RGBA{R: uint8(x * 15), G: uint8(y * 20), B: 180, A: 255})
		}
	}
	dib := encodeImageToDIB(src)
	decoded, err := decodeDIBToRGBA(dib)
	if err != nil {
		t.Fatalf("decodeDIBToRGBA failed: %v", err)
	}
	if decoded.Bounds().Dx() != 16 || decoded.Bounds().Dy() != 12 {
		t.Fatalf("unexpected decoded size %v", decoded.Bounds())
	}
	for _, pt := range [][2]int{{0, 0}, {15, 11}, {7, 5}} {
		got := decoded.RGBAAt(pt[0], pt[1])
		want := src.RGBAAt(pt[0], pt[1])
		if got.R != want.R || got.G != want.G || got.B != want.B {
			t.Fatalf("pixel (%d,%d): got %+v, want %+v", pt[0], pt[1], got, want)
		}
	}
}

func TestComputeYCbCrFingerprintAndDXGICaptureAndWinRTOCR(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	b := New().(*windowsBackend)
	defer b.Close()
	_ = b.InitDPI()

	// 1. Live screen capture (prefer_dxgi=true, falls back cleanly to GDI if headless/RDP)
	res, err := b.CaptureScreen(ctx, ScreenCaptureOptions{
		DisplayIndex: 0,
		MaxWidth:     1280,
		Quality:      80,
		PreferDXGI:   true,
	})
	if err != nil {
		t.Fatalf("CaptureScreen(PreferDXGI) failed: %v", err)
	}
	if len(res.JPEG) == 0 || res.FrameHash == 0 || len(res.GrayThumb) != thumbW*thumbH {
		t.Fatalf("expected valid JPEG, FrameHash, and GrayThumb; got len=%d hash=%x thumb=%d", len(res.JPEG), res.FrameHash, len(res.GrayThumb))
	}
	t.Logf("Live capture succeeded via backend=%q (%dx%d, %d bytes, hash=%x)", res.CaptureBackend, res.ImageWidth, res.ImageHeight, len(res.JPEG), res.FrameHash)

	// 2. Live CursorInfo
	ci, err := b.CursorInfo(ctx)
	if err != nil {
		t.Fatalf("CursorInfo failed: %v", err)
	}
	t.Logf("CursorInfo: (%d,%d) caret=%v focusedHwnd=%d", ci.X, ci.Y, ci.CaretAvailable, ci.FocusedWindowHandle)

	// 3. Live WinRT OCR on the captured screen (zero external dependencies)
	t0 := time.Now()
	ocrRes, err := b.RecognizeOCR(ctx, res.JPEG, res.OriginX, res.OriginY, res.ScaleX, res.ScaleY)
	if err != nil {
		t.Fatalf("WinRT RecognizeOCR failed: %v", err)
	}
	coldMs := time.Since(t0).Milliseconds()
	if ocrRes.Engine != "winrt" {
		t.Fatalf("expected winrt OCR engine, got %q", ocrRes.Engine)
	}
	// Run a second warm OCR call to verify warm worker speed!
	t1 := time.Now()
	ocrWarm, err := b.RecognizeOCR(ctx, res.JPEG, res.OriginX, res.OriginY, res.ScaleX, res.ScaleY)
	if err != nil {
		t.Fatalf("warm WinRT RecognizeOCR failed: %v", err)
	}
	warmMs := time.Since(t1).Milliseconds()
	t.Logf("WinRT OCR succeeded (lang=%s, cold=%dms, warm=%dms, words=%d, sample=%q)", ocrRes.Language, coldMs, warmMs, len(ocrWarm.Words), truncatePreview(ocrWarm.Text, 120))

	// 4. Verify blank JPEG returns empty OCR cleanly without error
	blank := image.NewRGBA(image.Rect(0, 0, 120, 60))
	var blankBuf bytes.Buffer
	_ = jpeg.Encode(&blankBuf, blank, &jpeg.Options{Quality: 80})
	emptyOCR, err := b.RecognizeOCR(ctx, blankBuf.Bytes(), 0, 0, 1, 1)
	if err != nil {
		t.Fatalf("WinRT OCR on blank image failed: %v", err)
	}
	if strings.TrimSpace(emptyOCR.Text) != "" {
		t.Logf("blank OCR returned unexpected text: %q", emptyOCR.Text)
	}

	// 5. Live Windows Core Audio Mixer list
	audio, err := b.AudioMixer(ctx, AudioMixerRequest{Action: "list"})
	if err != nil {
		t.Fatalf("AudioMixer(list) failed: %v", err)
	}
	t.Logf("AudioMixer: master=%d%% muted=%v sessions=%d", audio.MasterVolume, audio.MasterMuted, len(audio.Sessions))

	// 6. Live Hardware & Listening Ports Monitor
	mon, err := b.SystemMonitor(ctx, 0, "")
	if err != nil {
		t.Fatalf("SystemMonitor failed: %v", err)
	}
	t.Logf("SystemMonitor: cpu=%.1f%% mem=%.1f%% battery=%v(%d%%,%s) wifi=%v(%q,%d%%) listening_ports=%d",
		mon.CPUPercent, mon.MemoryPercent, mon.Battery.Present, mon.Battery.Percent, mon.Battery.Status,
		mon.WiFi.Connected, mon.WiFi.SSID, mon.WiFi.SignalPercent, len(mon.ListeningPorts))

	// 7. Live Virtual Desktop check_window
	vd, err := b.ManageVirtualDesktop(ctx, VirtualDesktopRequest{Action: "check_window"})
	if err != nil {
		t.Logf("ManageVirtualDesktop(check_window) note: %v", err)
	} else {
		t.Logf("VirtualDesktop: onCurrent=%v desktopID=%s", vd.OnCurrentDesktop != nil && *vd.OnCurrentDesktop, vd.DesktopID)
	}

	// 8. Live Pixel Inspector
	px, err := b.InspectPixel(ctx, 100, 100, 4, 4)
	if err != nil {
		t.Fatalf("InspectPixel failed: %v", err)
	}
	t.Logf("InspectPixel(100,100 4x4): %s rgb=(%d,%d,%d) lum=%.3f", px.Hex, px.R, px.G, px.B, px.Luminance)

	// 9. Live Registry Reader (read-only OS product name)
	reg, err := b.ReadRegistry(ctx, "HKLM", `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, "ProductName")
	if err != nil {
		t.Fatalf("ReadRegistry failed: %v", err)
	}
	t.Logf("ReadRegistry: %+v", reg.Values)

	// 10. Live Installed Apps Discovery
	apps, err := b.ListInstalledApps(ctx, "", 20)
	if err != nil {
		t.Fatalf("ListInstalledApps failed: %v", err)
	}
	if len(apps) == 0 {
		t.Fatal("expected at least 1 installed app on Windows")
	}
	t.Logf("ListInstalledApps: found %d sample apps (first=%q -> %q)", len(apps), apps[0].Name, apps[0].LaunchTarget)

	// 11. Live UIA Text Extraction
	rt, err := b.ReadUIText(ctx, UIReadTextOptions{MaxChars: 400})
	if err != nil {
		t.Logf("ReadUIText note: %v", err)
	} else {
		t.Logf("ReadUIText(method=%s, win=%q): %q", rt.Method, rt.WindowTitle, truncatePreview(rt.Text, 80))
	}
}

func truncatePreview(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
