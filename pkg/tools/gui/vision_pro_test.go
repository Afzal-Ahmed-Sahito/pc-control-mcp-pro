package gui

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
)

func TestImageClickTemplateMatchingAndDiffOnlyCapture(t *testing.T) {
	ctx := t.Context()

	// Build a 320x200 synthetic screen with a distinctive 24x24 icon at (180, 90).
	screen1 := image.NewRGBA(image.Rect(0, 0, 320, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 320; x++ {
			screen1.SetRGBA(x, y, color.RGBA{R: 25, G: 30, B: 45, A: 255})
		}
	}
	icon := image.NewRGBA(image.Rect(0, 0, 24, 24))
	for y := 0; y < 24; y++ {
		for x := 0; x < 24; x++ {
			c := color.RGBA{R: 240, G: 180, B: 20, A: 255}
			if x >= 6 && x < 18 && y >= 6 && y < 18 {
				c = color.RGBA{R: 30, G: 120, B: 220, A: 255}
			}
			icon.SetRGBA(x, y, c)
			screen1.SetRGBA(180+x, 90+y, c)
		}
	}
	var jpg1 bytes.Buffer
	if err := jpeg.Encode(&jpg1, screen1, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	var iconPNG bytes.Buffer
	if err := png.Encode(&iconPNG, icon); err != nil {
		t.Fatal(err)
	}

	// Build thumbs for diff_only test: only top-right quadrant changes in frame 2.
	thumb1 := bytes.Repeat([]byte{30}, 64*36)
	thumb2 := make([]byte, 64*36)
	copy(thumb2, thumb1)
	for y := 2; y < 10; y++ {
		for x := 40; x < 56; x++ {
			thumb2[y*64+x] = 220
		}
	}

	plat := &proMockPlatform{
		capSeq: []*platform.ScreenCaptureResult{
			{
				JPEG: jpg1.Bytes(), GrayThumb: thumb1, MIMEType: "image/jpeg",
				ImageWidth: 320, ImageHeight: 200, SourceWidth: 320, SourceHeight: 200,
				ScaleX: 1, ScaleY: 1, FrameHash: 111, CaptureBackend: "dxgi",
			},
			{
				JPEG: jpg1.Bytes(), GrayThumb: thumb1, MIMEType: "image/jpeg",
				ImageWidth: 320, ImageHeight: 200, SourceWidth: 320, SourceHeight: 200,
				ScaleX: 1, ScaleY: 1, FrameHash: 111, CaptureBackend: "dxgi",
			},
			{
				JPEG: jpg1.Bytes(), GrayThumb: thumb2, MIMEType: "image/jpeg",
				ImageWidth: 320, ImageHeight: 200, SourceWidth: 320, SourceHeight: 200,
				ScaleX: 1, ScaleY: 1, FrameHash: 222, CaptureBackend: "dxgi",
			},
		},
	}

	sess := connectProGUIServer(t, plat)

	// 1. image_click finds the 24x24 icon at (180,90) -> center (192,102) and clicks it.
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "image_click",
		Arguments: map[string]any{
			"template_base64": base64.StdEncoding.EncodeToString(iconPNG.Bytes()),
			"min_confidence":  0.90,
		},
	})
	if err != nil || res.IsError {
		msg := ""
		if res != nil && len(res.Content) > 0 {
			if tc, ok := res.Content[0].(*mcp.TextContent); ok {
				msg = tc.Text
			}
		}
		t.Fatalf("image_click failed: err=%v msg=%q", err, msg)
	}
	if len(plat.mouseCalls) != 1 {
		t.Fatalf("expected 1 mouse call, got %d", len(plat.mouseCalls))
	}
	gotX, gotY := plat.mouseCalls[0].X, plat.mouseCalls[0].Y
	if gotX < 189 || gotX > 195 || gotY < 99 || gotY > 105 {
		t.Fatalf("expected click near (192,102), got (%d,%d)", gotX, gotY)
	}

	// 2. Establish baseline full frame via screen_capture, then request diff_only=true.
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{},
	}); err != nil {
		t.Fatalf("baseline screen_capture failed: %v", err)
	}
	diffRes, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "screen_capture",
		Arguments: map[string]any{"diff_only": true},
	})
	if err != nil || diffRes.IsError {
		t.Fatalf("diff_only screen_capture failed: err=%v res=%+v", err, diffRes)
	}
	var meta struct {
		DiffCropped    bool    `json:"diff_cropped"`
		ChangedPercent float64 `json:"changed_percent"`
		ImageWidth     int     `json:"image_width"`
		ImageHeight    int     `json:"image_height"`
		OriginX        int     `json:"origin_x"`
	}
	if err := json.Unmarshal([]byte(diffRes.Content[1].(*mcp.TextContent).Text), &meta); err != nil {
		t.Fatalf("unmarshal diff meta: %v", err)
	}
	if !meta.DiffCropped || meta.ImageWidth >= 320 || meta.OriginX <= 0 {
		t.Fatalf("expected cropped diff region in top-right, got %+v", meta)
	}

	// 3. Oversized base64 template payload must be rejected before decoding.
	huge := make([]byte, (maxTemplateImageBytes*4/3)+64)
	for i := range huge {
		huge[i] = 'A'
	}
	overRes, overErr := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "image_click",
		Arguments: map[string]any{"template_base64": string(huge)},
	})
	if overErr == nil && (overRes == nil || !overRes.IsError) {
		t.Fatalf("expected oversized template_base64 to be rejected")
	}
}
