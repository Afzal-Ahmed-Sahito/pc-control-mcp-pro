package gui

import (
	"context"
	"encoding/json"
	"image/color"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
)

type v2MockPlatform struct {
	proMockPlatform
	clipText   string
	clipWrites []string
	keyCalls   []platform.KeyboardActionRequest
	readText   *platform.UIReadTextResult
	pixelRes   *platform.PixelInspectResult
	scrollHits int
}

func (m *v2MockPlatform) ClipboardGet(_ context.Context) (string, error) {
	return m.clipText, nil
}

func (m *v2MockPlatform) ClipboardSet(_ context.Context, text string) error {
	m.clipText = text
	m.clipWrites = append(m.clipWrites, text)
	return nil
}

func (m *v2MockPlatform) KeyboardAction(_ context.Context, req platform.KeyboardActionRequest) error {
	m.keyCalls = append(m.keyCalls, req)
	return nil
}

func (m *v2MockPlatform) ReadUIText(_ context.Context, _ platform.UIReadTextOptions) (*platform.UIReadTextResult, error) {
	return m.readText, nil
}

func (m *v2MockPlatform) InspectPixel(_ context.Context, x, y, w, h int) (*platform.PixelInspectResult, error) {
	if m.pixelRes != nil {
		return m.pixelRes, nil
	}
	return &platform.PixelInspectResult{X: x, Y: y, Width: max(w, 1), Height: max(h, 1), R: 16, G: 185, B: 129, Hex: "#10B981", Luminance: 0.562}, nil
}

func (m *v2MockPlatform) MouseAction(_ context.Context, req platform.MouseActionRequest) error {
	m.mouseCalls = append(m.mouseCalls, req)
	if req.Action == "scroll" {
		m.scrollHits++
	}
	return nil
}

func (m *v2MockPlatform) InspectUI(_ context.Context, opts platform.UIInspectOptions) ([]platform.UIElement, string, error) {
	if opts.FocusedOnly {
		return []platform.UIElement{{Name: "Editor", ControlType: "Edit", Focused: true, Enabled: true}}, "V2App", nil
	}
	// Simulate an offscreen element appearing after 1 scroll!
	out := append([]platform.UIElement(nil), m.uiElems...)
	if m.scrollHits > 0 {
		out = append(out, platform.UIElement{Name: "Deep Footer Button", ControlType: "Button", X: 100, Y: 500, Width: 120, Height: 32, CenterX: 160, CenterY: 516, Enabled: true})
	}
	if opts.HasPoint {
		for _, el := range out {
			if opts.PointX >= el.X && opts.PointX <= el.X+el.Width && opts.PointY >= el.Y && opts.PointY <= el.Y+el.Height {
				return []platform.UIElement{el}, "V2App", nil
			}
		}
		return nil, "V2App", nil
	}
	return out, "V2App", nil
}

func TestV2PasteTextDesktopSnapshotSmartFindAndReadText(t *testing.T) {
	ctx := t.Context()
	jpg := makeSampleJPEG(t, 320, 200, color.RGBA{R: 20, G: 25, B: 40, A: 255})

	plat := &v2MockPlatform{
		proMockPlatform: proMockPlatform{
			capSeq: []*platform.ScreenCaptureResult{
				{
					JPEG: jpg, MIMEType: "image/jpeg",
					ImageWidth: 320, ImageHeight: 200, SourceWidth: 320, SourceHeight: 200,
					ScaleX: 1, ScaleY: 1, FrameHash: 999, CaptureBackend: "dxgi",
				},
			},
			uiElems: []platform.UIElement{
				{Name: "Inbox", ControlType: "Text", X: 20, Y: 40, Width: 60, Height: 20, CenterX: 50, CenterY: 50, Enabled: true},
				{Name: "Delete", ControlType: "Button", X: 100, Y: 40, Width: 60, Height: 20, CenterX: 130, CenterY: 50, Enabled: true},
				{Name: "Drafts", ControlType: "Text", X: 20, Y: 140, Width: 60, Height: 20, CenterX: 50, CenterY: 150, Enabled: true},
				{Name: "Delete", ControlType: "Button", X: 100, Y: 140, Width: 60, Height: 20, CenterX: 130, CenterY: 150, Enabled: true},
				{Name: "Settings", ControlType: "Button", X: 220, Y: 20, Width: 80, Height: 24, CenterX: 260, CenterY: 32, Enabled: true},
			},
			windows: []platform.WindowInfo{{Handle: 101, Title: "V2App", Process: "v2.exe", Active: true}},
			cursor:  &platform.CursorInfo{X: 10, Y: 20},
		},
		clipText: "original user clipboard",
		readText: &platform.UIReadTextResult{WindowTitle: "V2App", Text: "Exact code line 1\nExact code line 2", Method: "uia_text_pattern"},
	}

	sess := connectProGUIServer(t, plat)

	// 1. paste_text writes text, sends Ctrl+V + Enter, and restores original clipboard!
	pRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "paste_text",
		Arguments: map[string]any{"text": "Hello instant paste 🚀", "press_enter": true},
	})
	if err != nil || pRes.IsError {
		t.Fatalf("paste_text failed: err=%v res=%+v", err, pRes)
	}
	if plat.clipText != "original user clipboard" {
		t.Fatalf("expected original clipboard restored, got %q", plat.clipText)
	}
	if len(plat.keyCalls) != 2 {
		t.Fatalf("expected Ctrl+V + Enter (2 key calls), got %+v", plat.keyCalls)
	}

	// 2. desktop_snapshot returns annotated screenshot + windows + marks + cursor + focused + clipboard preview in 1 call!
	snapRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "desktop_snapshot",
		Arguments: map[string]any{"annotate": true, "include_clipboard": true},
	})
	if err != nil || snapRes.IsError || len(snapRes.Content) != 2 {
		t.Fatalf("desktop_snapshot failed: err=%v len=%d", err, len(snapRes.Content))
	}
	var snapMeta struct {
		WindowsCount     int    `json:"windows_count"`
		MarksCount       int    `json:"marks_count"`
		ClipboardPreview string `json:"clipboard_preview"`
	}
	if err := json.Unmarshal([]byte(snapRes.Content[1].(*mcp.TextContent).Text), &snapMeta); err != nil {
		t.Fatalf("unmarshal snapshot: %v", err)
	}
	if snapMeta.WindowsCount != 1 || snapMeta.MarksCount == 0 || snapMeta.ClipboardPreview != "original user clipboard" {
		t.Fatalf("unexpected desktop_snapshot metadata: %+v", snapMeta)
	}

	// 3. Smart clicking: near_text="Drafts" picks the SECOND Delete button at (130, 150) instead of Inbox's (130, 50)!
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_click",
		Arguments: map[string]any{"name": "Delete", "near_text": "Drafts"},
	}); err != nil {
		t.Fatalf("ui_click(near_text) failed: %v", err)
	}
	last := plat.mouseCalls[len(plat.mouseCalls)-1]
	if last.X != 130 || last.Y != 150 {
		t.Fatalf("expected Delete near Drafts at (130,150), got (%d,%d)", last.X, last.Y)
	}

	// 4. Smart clicking: fuzzy typo "Setings" matches "Settings" at (260, 32)!
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_click",
		Arguments: map[string]any{"name": "Setings"},
	}); err != nil {
		t.Fatalf("ui_click fuzzy failed: %v", err)
	}
	last = plat.mouseCalls[len(plat.mouseCalls)-1]
	if last.X != 260 || last.Y != 32 {
		t.Fatalf("expected fuzzy match Settings at (260,32), got (%d,%d)", last.X, last.Y)
	}

	// 5. Smart clicking: scroll_to_find locates "Deep Footer Button" after scrolling!
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_click",
		Arguments: map[string]any{"name": "Deep Footer Button", "scroll_to_find": true, "max_scrolls": 3},
	}); err != nil {
		t.Fatalf("ui_click(scroll_to_find) failed: %v", err)
	}
	last = plat.mouseCalls[len(plat.mouseCalls)-1]
	if last.X != 160 || last.Y != 516 || plat.scrollHits == 0 {
		t.Fatalf("expected scroll_to_find click at (160,516) after scroll, got (%d,%d) scrolls=%d", last.X, last.Y, plat.scrollHits)
	}

	// 6. ui_read_text & pixel_inspect
	rtRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "ui_read_text", Arguments: map[string]any{}})
	if err != nil || rtRes.IsError {
		t.Fatalf("ui_read_text failed: %v", err)
	}
	pxRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "pixel_inspect", Arguments: map[string]any{"x": 50, "y": 50}})
	if err != nil || pxRes.IsError {
		t.Fatalf("pixel_inspect failed: %v", err)
	}

	// 7. paste_text rejects empty string
	emptyPaste, emptyErr := sess.CallTool(ctx, &mcp.CallToolParams{Name: "paste_text", Arguments: map[string]any{"text": ""}})
	if emptyErr == nil && (emptyPaste == nil || !emptyPaste.IsError) {
		t.Fatalf("expected empty paste_text to return an error")
	}

	// 8. gui_batch assert_ui passes when element exists and fails cleanly when missing
	okBatch, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "gui_batch",
		Arguments: map[string]any{
			"actions": []map[string]any{
				{"type": "assert_ui", "name": "Settings"},
			},
		},
	})
	if err != nil || okBatch.IsError {
		t.Fatalf("gui_batch assert_ui(Settings) failed: err=%v res=%+v", err, okBatch)
	}
	failBatch, failErr := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "gui_batch",
		Arguments: map[string]any{
			"actions": []map[string]any{
				{"type": "assert_ui", "name": "Nonexistent Dialog"},
			},
		},
	})
	if failErr == nil && (failBatch == nil || !failBatch.IsError) {
		t.Fatalf("expected gui_batch assert_ui(Nonexistent) to fail")
	}
}
