package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

type proMockPlatform struct {
	platform.Platform
	capSeq        []*platform.ScreenCaptureResult
	capIdx        int
	uiElems       []platform.UIElement
	ocrRes        *platform.OCRResult
	ocrErr        error
	windows       []platform.WindowInfo
	cursor        *platform.CursorInfo
	mouseCalls    []platform.MouseActionRequest
	uiActionCalls []platform.UIActionRequest
	uiActionErr   error
}

func (m *proMockPlatform) CaptureScreen(_ context.Context, _ platform.ScreenCaptureOptions) (*platform.ScreenCaptureResult, error) {
	if len(m.capSeq) == 0 {
		return nil, errors.New("no capture configured")
	}
	i := m.capIdx
	if i >= len(m.capSeq) {
		i = len(m.capSeq) - 1
	}
	m.capIdx++
	cp := *m.capSeq[i]
	return &cp, nil
}

func (m *proMockPlatform) InspectUI(_ context.Context, _ platform.UIInspectOptions) ([]platform.UIElement, string, error) {
	return m.uiElems, "ProApp", nil
}

func (m *proMockPlatform) UIAction(_ context.Context, req platform.UIActionRequest) (*platform.UIActionResult, error) {
	m.uiActionCalls = append(m.uiActionCalls, req)
	if m.uiActionErr != nil {
		return nil, m.uiActionErr
	}
	return &platform.UIActionResult{
		Element: platform.UIElement{Name: req.Name, ControlType: "Button", CenterX: req.PointX, CenterY: req.PointY, Enabled: true},
		Action:  req.Action,
		Method:  "uia_pattern",
		Value:   req.Value,
	}, nil
}

func (m *proMockPlatform) RecognizeOCR(_ context.Context, _ []byte, _, _ int, _, _ float64) (*platform.OCRResult, error) {
	if m.ocrErr != nil {
		return nil, m.ocrErr
	}
	return m.ocrRes, nil
}

func (m *proMockPlatform) MouseAction(_ context.Context, req platform.MouseActionRequest) error {
	m.mouseCalls = append(m.mouseCalls, req)
	return nil
}

func (m *proMockPlatform) KeyboardAction(_ context.Context, _ platform.KeyboardActionRequest) error {
	return nil
}

func (m *proMockPlatform) ListWindows(_ context.Context, _ string) ([]platform.WindowInfo, error) {
	return m.windows, nil
}

func (m *proMockPlatform) CursorInfo(_ context.Context) (*platform.CursorInfo, error) {
	return m.cursor, nil
}

func makeSampleJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func connectProGUIServer(t *testing.T, plat platform.Platform) *mcp.ClientSession {
	t.Helper()
	ctx := t.Context()
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pol.Close() })

	reg := tools.NewRegistry()
	t.Cleanup(reg.Close)

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	Register(srv, tools.Dependencies{
		Policy:    pol,
		Platform:  plat,
		Transport: "stdio",
		Registry:  reg,
	})

	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	cli := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1.0.0"}, nil)
	sess, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func TestSetOfMarkAnnotationAndMarkClickAndSkipIfUnchanged(t *testing.T) {
	ctx := t.Context()
	jpg := makeSampleJPEG(t, 400, 300, color.RGBA{R: 30, G: 40, B: 60, A: 255})
	plat := &proMockPlatform{
		capSeq: []*platform.ScreenCaptureResult{
			{
				JPEG:           jpg,
				MIMEType:       "image/jpeg",
				ImageWidth:     400,
				ImageHeight:    300,
				OriginX:        0,
				OriginY:        0,
				SourceWidth:    800,
				SourceHeight:   600,
				ScaleX:         2.0,
				ScaleY:         2.0,
				FrameHash:      0xABCDEF123456,
				CaptureBackend: "dxgi",
			},
		},
		uiElems: []platform.UIElement{
			{Name: "Save", ControlType: "Button", X: 100, Y: 80, Width: 120, Height: 40, CenterX: 160, CenterY: 100, Enabled: true, Patterns: []string{"invoke"}},
		},
		ocrRes: &platform.OCRResult{
			Text:   "Save\nExport Now",
			Engine: "winrt",
			Words: []platform.OCRWord{
				{Text: "Save", Line: 0, X: 110, Y: 85, Width: 50, Height: 20, CenterX: 135, CenterY: 95},    // overlaps UIA Save -> deduplicated in hybrid
				{Text: "Export", Line: 1, X: 300, Y: 200, Width: 70, Height: 24, CenterX: 335, CenterY: 212},
				{Text: "Now", Line: 1, X: 376, Y: 200, Width: 44, Height: 24, CenterX: 398, CenterY: 212},
			},
		},
	}

	sess := connectProGUIServer(t, plat)

	// 1. Annotated hybrid capture should produce 3 marks (1 UIA + 2 non-overlapping OCR words) and valid JPEG.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "screen_capture",
		Arguments: map[string]any{
			"annotate":      true,
			"annotate_mode": "hybrid",
			"prefer_dxgi":   true,
		},
	})
	if err != nil {
		t.Fatalf("screen_capture(annotate) failed: %v", err)
	}
	if len(res.Content) != 2 {
		t.Fatalf("expected 2 content items (image+text), got %d", len(res.Content))
	}
	imgContent, ok := res.Content[0].(*mcp.ImageContent)
	if !ok || len(imgContent.Data) == 0 {
		t.Fatalf("expected annotated JPEG image content")
	}
	if _, err := jpeg.Decode(bytes.NewReader(imgContent.Data)); err != nil {
		t.Fatalf("annotated image is not valid JPEG: %v", err)
	}
	var meta struct {
		MarksCount     int         `json:"marks_count"`
		Marks          []SetOfMark `json:"marks"`
		CaptureBackend string      `json:"capture_backend"`
		FrameHash      uint64      `json:"frame_hash"`
	}
	if err := json.Unmarshal([]byte(res.Content[1].(*mcp.TextContent).Text), &meta); err != nil {
		t.Fatalf("unmarshal capture meta: %v", err)
	}
	if meta.MarksCount != 3 {
		t.Fatalf("expected 3 hybrid marks (1 UIA + 2 non-overlapping OCR), got %d: %+v", meta.MarksCount, meta.Marks)
	}
	if meta.CaptureBackend != "dxgi" || meta.FrameHash != 0xABCDEF123456 {
		t.Fatalf("unexpected capture metadata: %+v", meta)
	}

	// 2. Click mark_id=1 directly via ui_click -> should click (160, 100) without re-walking UIA.
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_click",
		Arguments: map[string]any{"mark_id": 1},
	}); err != nil {
		t.Fatalf("ui_click(mark_id=1) failed: %v", err)
	}
	if len(plat.mouseCalls) != 1 || plat.mouseCalls[0].X != 160 || plat.mouseCalls[0].Y != 100 {
		t.Fatalf("expected mouse click at (160,100), got %+v", plat.mouseCalls)
	}

	// 3. skip_if_unchanged should return unchanged=true with no ImageContent.
	skipRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{"skip_if_unchanged": true},
	})
	if err != nil {
		t.Fatalf("screen_capture(skip_if_unchanged) failed: %v", err)
	}
	if len(skipRes.Content) != 1 {
		t.Fatalf("expected 1 text-only content item when unchanged, got %d", len(skipRes.Content))
	}
}

func TestUIActionAndFallbackAndOCRClickAndWaitFor(t *testing.T) {
	ctx := t.Context()
	jpg := makeSampleJPEG(t, 200, 100, color.RGBA{R: 10, G: 10, B: 10, A: 255})
	thumbA := bytes.Repeat([]byte{20}, 64*36)
	thumbB := bytes.Repeat([]byte{200}, 64*36)

	plat := &proMockPlatform{
		capSeq: []*platform.ScreenCaptureResult{
			{JPEG: jpg, GrayThumb: thumbA, MIMEType: "image/jpeg", ImageWidth: 200, ImageHeight: 100, SourceWidth: 200, SourceHeight: 100, ScaleX: 1, ScaleY: 1},
			{JPEG: jpg, GrayThumb: thumbB, MIMEType: "image/jpeg", ImageWidth: 200, ImageHeight: 100, SourceWidth: 200, SourceHeight: 100, ScaleX: 1, ScaleY: 1},
		},
		uiElems: []platform.UIElement{
			{Name: "Submit", ControlType: "Button", CenterX: 50, CenterY: 50, Enabled: true},
		},
		ocrRes: &platform.OCRResult{
			Text:   "Click Export Now",
			Engine: "winrt",
			Words: []platform.OCRWord{
				{Text: "Click", Line: 0, X: 10, Y: 20, Width: 30, Height: 14, CenterX: 25, CenterY: 27},
				{Text: "Export", Line: 0, X: 46, Y: 20, Width: 40, Height: 14, CenterX: 66, CenterY: 27},
				{Text: "Now", Line: 0, X: 92, Y: 20, Width: 28, Height: 14, CenterX: 106, CenterY: 27},
			},
		},
		windows: []platform.WindowInfo{{Handle: 42, Title: "TargetApp"}},
		cursor:  &platform.CursorInfo{X: 320, Y: 240, CaretAvailable: true, CaretX: 100, CaretY: 120},
	}

	sess := connectProGUIServer(t, plat)

	// Native ui_action set_value
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_action",
		Arguments: map[string]any{"action": "set_value", "name": "Submit", "value": "Hello Pro"},
	}); err != nil {
		t.Fatalf("ui_action(set_value) failed: %v", err)
	}
	if len(plat.uiActionCalls) != 1 || plat.uiActionCalls[0].Value != "Hello Pro" {
		t.Fatalf("unexpected uiActionCalls: %+v", plat.uiActionCalls)
	}

	// ui_action with fallback_to_click when pattern unsupported
	plat.uiActionErr = errors.New("pattern not supported")
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_action",
		Arguments: map[string]any{"action": "invoke", "name": "Submit", "fallback_to_click": true},
	}); err != nil {
		t.Fatalf("ui_action fallback failed: %v", err)
	}
	if len(plat.mouseCalls) != 1 || plat.mouseCalls[0].X != 50 {
		t.Fatalf("expected mouse click fallback at x=50, got %+v", plat.mouseCalls)
	}

	// Multi-word ocr_click ("Export Now" spans x=46..120 -> center x=83)
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ocr_click",
		Arguments: map[string]any{"text": "Export Now"},
	}); err != nil {
		t.Fatalf("ocr_click failed: %v", err)
	}
	lastClick := plat.mouseCalls[len(plat.mouseCalls)-1]
	if lastClick.X != 83 || lastClick.Y != 27 {
		t.Fatalf("expected multi-word OCR center (83,27), got (%d,%d)", lastClick.X, lastClick.Y)
	}

	// wait_for screen_change
	plat.capIdx = 0
	waitRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "wait_for",
		Arguments: map[string]any{"condition": "screen_change", "poll_ms": 50, "timeout_ms": 2000},
	})
	if err != nil || waitRes.IsError {
		t.Fatalf("wait_for(screen_change) failed: err=%v res=%+v", err, waitRes)
	}

	// cursor_info
	curRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "cursor_info",
		Arguments: map[string]any{},
	})
	if err != nil || curRes.IsError {
		t.Fatalf("cursor_info failed: %v", err)
	}

	// Match multi-word cross-line negative check
	if _, ok := matchOCRPhrase([]platform.OCRWord{
		{Text: "Hello", Line: 0},
		{Text: "World", Line: 1},
	}, "Hello World", 1); ok {
		t.Fatal("expected cross-line phrase not to match")
	}

	_ = time.Second
}
