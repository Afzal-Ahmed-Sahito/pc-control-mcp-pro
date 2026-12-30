package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

type captureTestPlatform struct {
	platform.Platform
	result     *platform.ScreenCaptureResult
	captureErr error
}

func (p captureTestPlatform) CaptureScreen(context.Context, platform.ScreenCaptureOptions) (*platform.ScreenCaptureResult, error) {
	return p.result, p.captureErr
}

func (p captureTestPlatform) RecognizeOCR(context.Context, []byte, int, int, float64, float64) (*platform.OCRResult, error) {
	return nil, platform.ErrUnsupported
}

func testJPEG(t *testing.T) []byte {
	t.Helper()
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 2, 2)), nil); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func TestScreenCaptureContentPreservesMetadataAndOptionalFields(t *testing.T) {
	jpeg := testJPEG(t)
	imagePath := "/tmp/gemini-pc-screen-test.jpg"
	res := &platform.ScreenCaptureResult{
		JPEG:         jpeg,
		MIMEType:     "image/jpeg",
		ImageWidth:   640,
		ImageHeight:  480,
		OriginX:      10,
		OriginY:      20,
		SourceWidth:  1280,
		SourceHeight: 960,
		ScaleX:       2,
		ScaleY:       2,
	}
	content, err := screenCaptureContent(res, imagePath, "Settings\nNetwork", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(content) != 2 {
		t.Fatalf("got %d content blocks, want image and metadata", len(content))
	}
	imageContent, ok := content[0].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("first content block should be an image, got %#v", content[0])
	}
	if imageContent.MIMEType != "image/jpeg" || !bytes.Equal(imageContent.Data, jpeg) {
		t.Fatalf("image block did not preserve JPEG content: mime=%q data=%v", imageContent.MIMEType, imageContent.Data)
	}
	metadataContent, ok := content[1].(*mcp.TextContent)
	if !ok {
		t.Fatalf("second content block should be metadata text, got %#v", content[1])
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataContent.Text), &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	for key, want := range map[string]float64{
		"image_width": 640, "image_height": 480, "origin_x": 10, "origin_y": 20,
		"source_width": 1280, "source_height": 960, "scale_x": 2, "scale_y": 2,
	} {
		if got, ok := metadata[key].(float64); !ok || got != want {
			t.Errorf("metadata[%q] = %v, want %v", key, metadata[key], want)
		}
	}
	if metadata["screenshot_path"] != imagePath || metadata["ocr_text"] != "Settings\nNetwork" {
		t.Fatalf("optional metadata missing: %#v", metadata)
	}

	wire, err := json.Marshal(&mcp.CallToolResult{Content: content})
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Data     []byte `json:"data"`
			MIMEType string `json:"mimeType"`
		} `json:"content"`
	}
	if err := json.Unmarshal(wire, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Content) != 2 {
		t.Fatalf("wire result has %d content blocks, want image and metadata", len(result.Content))
	}
	if result.Content[0].Type != "image" || result.Content[0].MIMEType != "image/jpeg" || !bytes.Equal(result.Content[0].Data, jpeg) {
		t.Fatalf("wire result should preserve the image block, got %#v", result.Content[0])
	}
	if result.Content[1].Type != "text" || !strings.Contains(result.Content[1].Text, `"screenshot_path":"`+imagePath+`"`) ||
		!strings.Contains(result.Content[1].Text, `"ocr_text":"Settings\nNetwork"`) {
		t.Fatalf("wire result should include optional metadata, got %#v", result.Content[1])
	}
}

func TestScreenCaptureContentReportsOCRErrors(t *testing.T) {
	content, err := screenCaptureContent(&platform.ScreenCaptureResult{
		JPEG:     testJPEG(t),
		MIMEType: "image/jpeg",
	}, "/tmp/capture.jpg", "", errors.New("Tesseract OCR unavailable"))
	if err != nil {
		t.Fatal(err)
	}
	text, ok := content[1].(*mcp.TextContent)
	if !ok || !strings.Contains(text.Text, `"ocr_error":"Tesseract OCR unavailable"`) {
		t.Fatalf("OCR failure should be explicit in the tool response, got %#v", content[1])
	}
}

func TestRecognizeScreenTextReportsMissingTesseract(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := recognizeScreenText(t.Context(), testJPEG(t))
	if err == nil || !strings.Contains(err.Error(), "Tesseract OCR unavailable") {
		t.Fatalf("expected a clear missing-Tesseract error, got %v", err)
	}
}

func TestSaveScreenCaptureTempFileBlockedInReadOnlyProfile(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Policy.Profile = config.ProfileReadOnly
	cfg.Policy.AuditLogPath = ""
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	if _, err := saveScreenCaptureTempFile(tools.Dependencies{Policy: pol}, testJPEG(t)); !errors.Is(err, policy.ErrPathDenied) {
		t.Fatalf("readonly profile should reject screenshot writes, got %v", err)
	}
}

func TestScreenCaptureReturnsImageBlockOverMCP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	jpeg := testJPEG(t)
	srv := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	registerScreenCapture(srv, tools.Dependencies{
		Policy: pol,
		Platform: captureTestPlatform{result: &platform.ScreenCaptureResult{
			JPEG:     jpeg,
			MIMEType: "image/jpeg",
		}},
	}, &captureState{})

	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true},
	)
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpServer.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()

	result, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("screen_capture returned an error: %#v", result)
	}
	if len(result.Content) != 2 {
		t.Fatalf("MCP response has %d content blocks, want image and metadata", len(result.Content))
	}
	imageContent, ok := result.Content[0].(*mcp.ImageContent)
	if !ok {
		t.Fatalf("first MCP response block is %T, want *mcp.ImageContent", result.Content[0])
	}
	if imageContent.MIMEType != "image/jpeg" || !bytes.Equal(imageContent.Data, jpeg) {
		t.Fatalf("MCP image block changed in transit: mime=%q data=%v", imageContent.MIMEType, imageContent.Data)
	}
	metadataContent, ok := result.Content[1].(*mcp.TextContent)
	if !ok {
		t.Fatalf("second MCP response block is %T, want *mcp.TextContent", result.Content[1])
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataContent.Text), &metadata); err != nil {
		t.Fatalf("decode MCP screenshot metadata: %v", err)
	}
	if metadata["image_width"] != float64(0) || metadata["mime_type"] != "image/jpeg" {
		t.Fatalf("MCP metadata did not preserve screenshot metadata: %#v", metadata)
	}
	if _, ok := metadata["screenshot_path"]; ok {
		t.Fatalf("default screenshot unexpectedly wrote a temporary file: %#v", metadata)
	}

	t.Setenv("PATH", t.TempDir())
	result, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{"save_temp": true, "ocr": true},
	})
	if err != nil || result.IsError {
		t.Fatalf("opt-in screenshot save failed: err=%v result=%#v", err, result)
	}
	var savedMetadata map[string]any
	if err := json.Unmarshal([]byte(result.Content[1].(*mcp.TextContent).Text), &savedMetadata); err != nil {
		t.Fatal(err)
	}
	path, ok := savedMetadata["screenshot_path"].(string)
	if !ok || path == "" {
		t.Fatalf("save_temp did not return a path: %#v", savedMetadata)
	}
	defer os.Remove(path)
	if savedJPEG, err := os.ReadFile(path); err != nil || !bytes.Equal(savedJPEG, jpeg) {
		t.Fatalf("temporary screenshot file does not contain the captured JPEG: %v", err)
	}
	if savedMetadata["ocr_error"] == nil {
		t.Fatalf("ocr=true without Tesseract should report an explicit error: %#v", savedMetadata)
	}
}

func TestGUIBatchPreservesSummaryWhenCaptureFails(t *testing.T) {
	result := callGUIBatch(t, captureTestPlatform{captureErr: errors.New("capture failed")}, map[string]any{
		"actions":       []any{map[string]any{"type": "sleep", "ms": 1}},
		"capture_after": true,
	})
	if result.IsError {
		t.Fatalf("gui_batch should preserve a successful action summary when capture fails: %#v", result)
	}
	if len(result.Content) != 1 {
		t.Fatalf("got %d content blocks, want the summary", len(result.Content))
	}
	summaryContent, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("summary content is %T, want *mcp.TextContent", result.Content[0])
	}
	var summary map[string]any
	if err := json.Unmarshal([]byte(summaryContent.Text), &summary); err != nil {
		t.Fatal(err)
	}
	if summary["steps_executed"] != float64(1) || summary["capture_error"] != "capture failed" {
		t.Fatalf("batch summary did not retain action and capture status: %#v", summary)
	}
}

func TestGUIBatchIncludesCaptureMappingMetadata(t *testing.T) {
	jpeg := testJPEG(t)
	result := callGUIBatch(t, captureTestPlatform{result: &platform.ScreenCaptureResult{
		JPEG:         jpeg,
		MIMEType:     "image/jpeg",
		ImageWidth:   640,
		ImageHeight:  480,
		OriginX:      12,
		OriginY:      34,
		SourceWidth:  1280,
		SourceHeight: 960,
		ScaleX:       2,
		ScaleY:       2,
	}}, map[string]any{
		"actions":       []any{map[string]any{"type": "sleep", "ms": 1}},
		"capture_after": true,
	})
	if result.IsError || len(result.Content) != 2 {
		t.Fatalf("gui_batch capture response is invalid: %#v", result)
	}
	summaryContent, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("summary content is %T, want *mcp.TextContent", result.Content[0])
	}
	var summary struct {
		Capture *platform.ScreenCaptureResult `json:"capture"`
	}
	if err := json.Unmarshal([]byte(summaryContent.Text), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Capture == nil ||
		summary.Capture.ImageWidth != 640 ||
		summary.Capture.OriginX != 12 ||
		summary.Capture.OriginY != 34 ||
		summary.Capture.ScaleX != 2 ||
		summary.Capture.ScaleY != 2 {
		t.Fatalf("gui_batch summary lost capture mapping metadata: %#v", summary.Capture)
	}
	if _, ok := result.Content[1].(*mcp.ImageContent); !ok {
		t.Fatalf("capture content is %T, want *mcp.ImageContent", result.Content[1])
	}
}

func callGUIBatch(t *testing.T, capture captureTestPlatform, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := config.DefaultConfig()
	cfg.Policy.AuditLogPath = ""
	pol, err := policy.New(cfg.Policy)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	srv := mcp.NewServer(&mcp.Implementation{Name: "test-server", Version: "1.0.0"}, nil)
	registerGUIBatch(srv, tools.Dependencies{Policy: pol, Platform: capture}, &captureState{})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, serverTransport, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "gui_batch", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

type fullGUITestPlatform struct {
	captureTestPlatform
	displays     []platform.DisplayInfo
	mouseCalls   []platform.MouseActionRequest
	keyCalls     []platform.KeyboardActionRequest
	uiElems      []platform.UIElement
	inspectErr   error
	inspectCalls int
	onMouse      func(platform.MouseActionRequest)
	onInspect    func(int) ([]platform.UIElement, error)
}

func (p *fullGUITestPlatform) ListDisplays(context.Context) ([]platform.DisplayInfo, error) {
	return p.displays, nil
}

func (p *fullGUITestPlatform) MouseAction(_ context.Context, req platform.MouseActionRequest) error {
	p.mouseCalls = append(p.mouseCalls, req)
	if p.onMouse != nil {
		p.onMouse(req)
	}
	return nil
}

func (p *fullGUITestPlatform) KeyboardAction(_ context.Context, req platform.KeyboardActionRequest) error {
	p.keyCalls = append(p.keyCalls, req)
	return nil
}

func (p *fullGUITestPlatform) InspectUI(_ context.Context, _ platform.UIInspectOptions) ([]platform.UIElement, string, error) {
	p.inspectCalls++
	if p.onInspect != nil {
		elems, err := p.onInspect(p.inspectCalls)
		return elems, "TestWindow", err
	}
	return p.uiElems, "TestWindow", p.inspectErr
}

func TestGUIToolsCoordSpaceValidationPreValidationPauseAndBatchReadSaveTemp(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	plat := &fullGUITestPlatform{
		captureTestPlatform: captureTestPlatform{
			result: &platform.ScreenCaptureResult{
				JPEG: testJPEG(t), MIMEType: "image/jpeg",
				OriginX: 100, OriginY: 50, ScaleX: 2, ScaleY: 2,
			},
		},
		displays: []platform.DisplayInfo{{Index: 0, Width: 1920, Height: 1080, Primary: true}},
		uiElems: []platform.UIElement{
			{Name: "Save Draft", ControlType: "Button", CenterX: 10, CenterY: 20, Enabled: true},
			{Name: "Save", ControlType: "Button", CenterX: 30, CenterY: 40, Enabled: true},
		},
	}

	reg := tools.NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "gui-full-test", Version: "1.0.0"}, nil)
	deps := tools.Dependencies{Policy: pol, Platform: plat, Registry: reg, Transport: "stdio"}
	Register(srv, deps)
	tools.RegisterBatch(srv, deps)

	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// 1. screen_capture with save_temp=true inside batch_read must be rejected.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch_read",
		Arguments: map[string]any{
			"calls": []any{map[string]any{"tool": "screen_capture", "args": map[string]any{"save_temp": true}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "save_temp=true is not allowed inside batch_read") {
		t.Fatalf("expected batch_read save_temp rejection, got %s", res.Content[0].(*mcp.TextContent).Text)
	}

	// 2. screen_info works.
	if res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "screen_info", Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("screen_info failed: err=%v res=%+v", err, res)
	}

	// 3. Invalid coord_space in mouse_action must error instead of clicking wrong coordinates.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mouse_action",
		Arguments: map[string]any{"action": "click", "x": 10, "y": 20, "coord_space": "screen_shot"},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected invalid coord_space error, err=%v res=%+v", err, res)
	}
	if len(plat.mouseCalls) != 0 {
		t.Fatal("invalid coord_space should not invoke MouseAction")
	}

	// 4. gui_batch pre-validates all steps before mutating desktop!
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "gui_batch",
		Arguments: map[string]any{
			"actions": []any{
				map[string]any{"type": "click", "x": 5, "y": 5},
				map[string]any{"type": "bogus_step"},
			},
		},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected gui_batch pre-validation failure, err=%v res=%+v", err, res)
	}
	if len(plat.mouseCalls) != 0 {
		t.Fatalf("step 1 should not have executed when step 2 is invalid; calls=%+v", plat.mouseCalls)
	}

	// 5. Mid-batch Pause kill-switch aborts remaining gui_batch steps.
	plat.onMouse = func(platform.MouseActionRequest) {
		pol.SetPaused(true)
	}
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "gui_batch",
		Arguments: map[string]any{
			"step_delay_ms": 1,
			"actions": []any{
				map[string]any{"type": "click", "x": 1, "y": 1},
				map[string]any{"type": "click", "x": 2, "y": 2},
			},
		},
	})
	pol.SetPaused(false)
	plat.onMouse = nil
	if err != nil || !res.IsError {
		t.Fatalf("expected mid-batch Pause to abort gui_batch, err=%v res=%+v", err, res)
	}
	if len(plat.mouseCalls) != 1 {
		t.Fatalf("expected only 1 click before Pause aborted step 2, got %d", len(plat.mouseCalls))
	}

	// 6. ui_click scores exact match ("Save" at 30,40) over prefix match ("Save Draft" at 10,20).
	plat.mouseCalls = nil
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_click",
		Arguments: map[string]any{"name": "Save", "control_type": "Button"},
	})
	if err != nil || res.IsError {
		t.Fatalf("ui_click failed: err=%v res=%+v", err, res)
	}
	if len(plat.mouseCalls) != 1 || plat.mouseCalls[0].X != 30 || plat.mouseCalls[0].Y != 40 {
		t.Fatalf("expected ui_click to pick exact match (30,40), got %+v", plat.mouseCalls)
	}

	// 7. keyboard_action works and redacts typed text in audit logs.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "keyboard_action",
		Arguments: map[string]any{"action": "type_text", "text": "hunter2-secret"},
	})
	if err != nil || res.IsError || len(plat.keyCalls) != 1 {
		t.Fatalf("keyboard_action failed: err=%v res=%+v", err, res)
	}
	for _, ev := range pol.RecentAudit(20) {
		if strings.Contains(ev.Args, "hunter2-secret") {
			t.Fatalf("keyboard_action leaked typed text into audit log: %+v", ev)
		}
	}

	// 8. BUG-L3: screen_capture rejects partial/negative crop regions.
	for _, args := range []map[string]any{
		{"region_w": 200, "region_h": 0},
		{"region_w": 0, "region_h": 200},
		{"region_w": -10, "region_h": 50},
		{"region_w": 50, "region_h": -10},
	} {
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "screen_capture", Arguments: args})
		if err != nil || !res.IsError {
			t.Fatalf("expected partial crop %v to fail, err=%v res=%+v", args, err, res)
		}
	}

	// 9. BUG-L7: mouse_action rejects invalid button before calling platform.
	plat.mouseCalls = nil
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mouse_action",
		Arguments: map[string]any{"action": "down", "x": 1, "y": 2, "button": "bogus_btn"},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected invalid button error, err=%v res=%+v", err, res)
	}
	if len(plat.mouseCalls) != 0 {
		t.Fatal("invalid mouse button must fail before calling MouseAction")
	}

	// 10. BUG-L5: ui_click validates action BEFORE calling InspectUI.
	plat.inspectCalls = 0
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_click",
		Arguments: map[string]any{"name": "Save", "action": "triple_click"},
	})
	if err != nil || !res.IsError {
		t.Fatalf("expected invalid ui_click action to fail, err=%v res=%+v", err, res)
	}
	if plat.inspectCalls != 0 {
		t.Fatalf("ui_click called InspectUI %d times before validating action", plat.inspectCalls)
	}

	// 11. BUG-L6: gui_batch pre-validates keyboard key/keys before executing step 1.
	for _, badStep := range []map[string]any{
		{"type": "key_press", "key": ""},
		{"type": "key_press", "key": "not_a_key"},
		{"type": "key_down", "key": ""},
		{"type": "key_up", "key": "bogus_key"},
		{"type": "key_combo"},
		{"type": "key_combo", "keys": []any{}},
		{"type": "key_combo", "keys": []any{"ctrl", ""}},
		{"type": "key_combo", "keys": []any{"ctrl", "not_a_key"}},
	} {
		plat.mouseCalls = nil
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{
			Name: "gui_batch",
			Arguments: map[string]any{
				"actions": []any{
					map[string]any{"type": "click", "x": 10, "y": 10},
					badStep,
				},
			},
		})
		if err != nil || !res.IsError {
			t.Fatalf("expected gui_batch pre-validation failure for %v, err=%v res=%+v", badStep, err, res)
		}
		if len(plat.mouseCalls) != 0 {
			t.Fatalf("step 1 executed before invalid keyboard step %v failed", badStep)
		}
	}

	// Literal space key passes gui_batch pre-validation and executes.
	plat.keyCalls = nil
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "gui_batch",
		Arguments: map[string]any{
			"actions": []any{
				map[string]any{"type": "key_press", "key": " "},
				map[string]any{"type": "key_combo", "keys": []any{"ctrl", "a"}},
				map[string]any{"type": "type_text", "text": "hi"},
				map[string]any{"type": "ui_click", "name": "Save"},
				map[string]any{"type": "ui_wait", "name": "Save", "ms": 500},
				map[string]any{"type": "wait", "ms": 1},
			},
			"step_delay_ms": 1,
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("valid gui_batch failed: err=%v res=%+v", err, res)
	}
	if len(plat.keyCalls) != 3 {
		t.Fatalf("expected 3 keyboard calls, got %d", len(plat.keyCalls))
	}

	// 12. screen_capture followed by screenshot-space mouse_action drag maps both endpoints.
	if res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "screen_capture", Arguments: map[string]any{}}); err != nil || res.IsError {
		t.Fatalf("screen_capture failed: err=%v res=%+v", err, res)
	}
	plat.mouseCalls = nil
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mouse_action",
		Arguments: map[string]any{"action": "drag", "x": 10, "y": 20, "end_x": 30, "end_y": 40, "coord_space": "screenshot"},
	})
	if err != nil || res.IsError || len(plat.mouseCalls) != 1 {
		t.Fatalf("screenshot drag failed: err=%v res=%+v calls=%+v", err, res, plat.mouseCalls)
	}
	// Origin=(100,50), Scale=(2,2) => (10,20)->(120,90) and (30,40)->(160,130).
	gotDrag := plat.mouseCalls[0]
	if gotDrag.X != 120 || gotDrag.Y != 90 || gotDrag.EndX != 160 || gotDrag.EndY != 130 {
		t.Fatalf("mapped drag coords = %+v, want (120,90)->(160,130)", gotDrag)
	}

	// 13. ui_inspect works with default and explicit interactive_only.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "ui_inspect",
		Arguments: map[string]any{"query": "Save"},
	})
	if err != nil || res.IsError {
		t.Fatalf("ui_inspect failed: err=%v res=%+v", err, res)
	}

	// 14. BUG-L13: Registry.Close removes tracked temp screenshots on shutdown.
	res, err = sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{"save_temp": true},
	})
	if err != nil || res.IsError {
		t.Fatalf("screen_capture(save_temp) failed: err=%v res=%+v", err, res)
	}
	var savedMeta map[string]any
	if err := json.Unmarshal([]byte(res.Content[1].(*mcp.TextContent).Text), &savedMeta); err != nil {
		t.Fatal(err)
	}
	tempPath, _ := savedMeta["screenshot_path"].(string)
	if tempPath == "" {
		t.Fatalf("missing screenshot_path in %+v", savedMeta)
	}
	if _, err := os.Stat(tempPath); err != nil {
		t.Fatalf("expected temp screenshot %q to exist before Close: %v", tempPath, err)
	}
	reg.Close()
	if _, err := os.Stat(tempPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp screenshot %q to be deleted on Registry.Close(), stat err=%v", tempPath, err)
	}
}

func TestSweepStaleTempScreenshots(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "gemini-pc-screen-stale.jpg")
	fresh := filepath.Join(dir, "gemini-pc-screen-fresh.jpg")
	other := filepath.Join(dir, "unrelated-photo.jpg")

	for _, p := range []string{stale, fresh, other} {
		if err := os.WriteFile(p, []byte("jpg"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-45 * time.Minute)
	if err := os.Chtimes(stale, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(other, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	sweepStaleTempScreenshots(dir, 30*time.Minute)

	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected stale screenshot to be swept, stat err=%v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("expected fresh screenshot to remain, stat err=%v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("expected unrelated file to remain, stat err=%v", err)
	}
}

func TestCaptureStateWaitForUIElementAndLimitedBytesBuffer(t *testing.T) {
	var cs captureState
	if cs.hasLast() {
		t.Fatal("expected empty captureState.hasLast() == false")
	}
	if _, _, err := cs.mapScreenshotCoord(10, 20); err == nil || !strings.Contains(err.Error(), "coord_space=desktop") {
		t.Fatalf("expected desktop guidance error, got %v", err)
	}
	cs.set(&platform.ScreenCaptureResult{OriginX: 50, OriginY: -10, ScaleX: 1.5, ScaleY: 2.0})
	if !cs.hasLast() {
		t.Fatal("expected captureState.hasLast() == true after set")
	}
	x, y, err := cs.mapScreenshotCoord(10, 20)
	if err != nil || x != 65 || y != 30 {
		t.Fatalf("mapScreenshotCoord = (%d,%d,%v), want (65,30,nil)", x, y, err)
	}

	// limitedBytesBuffer caps stored bytes while reporting full write lengths.
	lb := &limitedBytesBuffer{limit: 5}
	n1, err := lb.Write([]byte("abc"))
	if err != nil || n1 != 3 {
		t.Fatalf("write 1: (%d, %v)", n1, err)
	}
	n2, err := lb.Write([]byte("defgh"))
	if err != nil || n2 != 5 {
		t.Fatalf("write 2: (%d, %v)", n2, err)
	}
	n3, err := lb.Write([]byte("ijk"))
	if err != nil || n3 != 3 || lb.buf.String() != "abcde" {
		t.Fatalf("write 3: (%d, %v, %q)", n3, err, lb.buf.String())
	}

	// waitForUIElement succeeds when element appears on second poll.
	plat := &fullGUITestPlatform{
		onInspect: func(call int) ([]platform.UIElement, error) {
			if call < 3 {
				return nil, nil
			}
			return []platform.UIElement{{Name: "Ready", ControlType: "Button", CenterX: 5, CenterY: 5, Enabled: true}}, nil
		},
	}
	if err := waitForUIElement(context.Background(), plat, batchStep{Name: "Ready"}, 2000); err != nil {
		t.Fatalf("waitForUIElement expected success on retry, got %v", err)
	}

	// waitForUIElement times out when element never appears.
	neverPlat := &fullGUITestPlatform{}
	if err := waitForUIElement(context.Background(), neverPlat, batchStep{Name: "Missing"}, 80); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected waitForUIElement timeout, got %v", err)
	}

	// waitForUIElement honors context cancellation.
	cCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := waitForUIElement(cCtx, neverPlat, batchStep{Name: "Missing"}, 2000); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
