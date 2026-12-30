package gui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

const (
	maxTempScreenshots = 20
	tempScreenshotTTL  = 30 * time.Minute
	maxOCROutputBytes  = 1 * 1024 * 1024
)

type captureState struct {
	mu           sync.RWMutex
	last         *platform.ScreenCaptureResult
	lastFull     *platform.ScreenCaptureResult // full uncropped bounds + GrayThumb for diff_only comparison
	marks        map[int]SetOfMark
}

func (c *captureState) set(r *platform.ScreenCaptureResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := *r
	cp.JPEG = nil
	cp.GrayThumb = nil
	c.last = &cp
}

func (c *captureState) setFullFrame(r *platform.ScreenCaptureResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := *r
	cp.JPEG = nil
	if len(r.GrayThumb) > 0 {
		cp.GrayThumb = make([]byte, len(r.GrayThumb))
		copy(cp.GrayThumb, r.GrayThumb)
	}
	c.lastFull = &cp
}

func (c *captureState) getFullFrame() *platform.ScreenCaptureResult {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.lastFull
}

func (c *captureState) setMarks(marks []SetOfMark) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(marks) == 0 {
		c.marks = nil
		return
	}
	m := make(map[int]SetOfMark, len(marks))
	for _, mk := range marks {
		m[mk.MarkID] = mk
	}
	c.marks = m
}

func (c *captureState) getMark(id int) (SetOfMark, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.marks == nil {
		return SetOfMark{}, false
	}
	mk, ok := c.marks[id]
	return mk, ok
}

func (c *captureState) lastFrameHash() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.last == nil {
		return 0
	}
	return c.last.FrameHash
}

func (c *captureState) hasLast() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.last != nil
}

func (c *captureState) mapScreenshotCoord(x, y int) (int, int, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.last == nil {
		return 0, 0, errors.New("no previous screen_capture available for coord_space=screenshot; call screen_capture first or use coord_space=desktop")
	}
	px := c.last.OriginX + int(math.Round(float64(x)*c.last.ScaleX))
	py := c.last.OriginY + int(math.Round(float64(y)*c.last.ScaleY))
	return px, py, nil
}

type tempScreenshotEntry struct {
	path  string
	timer *time.Timer
}

var tempScreenshotTracker = struct {
	mu      sync.Mutex
	entries []tempScreenshotEntry
}{}

func trackTempScreenshot(path string) {
	var timer *time.Timer
	timer = time.AfterFunc(tempScreenshotTTL, func() {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("remove expired screenshot temporary file %q: %v", path, err)
		}
		tempScreenshotTracker.mu.Lock()
		for i, e := range tempScreenshotTracker.entries {
			if e.path == path {
				tempScreenshotTracker.entries = append(tempScreenshotTracker.entries[:i], tempScreenshotTracker.entries[i+1:]...)
				break
			}
		}
		tempScreenshotTracker.mu.Unlock()
	})

	tempScreenshotTracker.mu.Lock()
	tempScreenshotTracker.entries = append(tempScreenshotTracker.entries, tempScreenshotEntry{path: path, timer: timer})
	for len(tempScreenshotTracker.entries) > maxTempScreenshots {
		oldest := tempScreenshotTracker.entries[0]
		tempScreenshotTracker.entries = tempScreenshotTracker.entries[1:]
		oldest.timer.Stop()
		if err := os.Remove(oldest.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("evict oldest screenshot temporary file %q: %v", oldest.path, err)
		}
	}
	tempScreenshotTracker.mu.Unlock()
}

func cleanupTempScreenshots() {
	tempScreenshotTracker.mu.Lock()
	entries := tempScreenshotTracker.entries
	tempScreenshotTracker.entries = nil
	tempScreenshotTracker.mu.Unlock()

	for _, e := range entries {
		if e.timer != nil {
			e.timer.Stop()
		}
		if err := os.Remove(e.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("remove tracked screenshot temporary file %q: %v", e.path, err)
		}
	}
}

func sweepStaleTempScreenshots(dir string, maxAge time.Duration) {
	if dir == "" || maxAge <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "gemini-pc-screen-") || !strings.HasSuffix(name, ".jpg") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// Register adds all screen vision, mouse, keyboard, batch automation, and UI automation tools.
func Register(srv *mcp.Server, deps tools.Dependencies) {
	sweepStaleTempScreenshots(os.TempDir(), tempScreenshotTTL)
	deps.Registry.RegisterCleanup(cleanupTempScreenshots)

	state := &captureState{}
	registerScreenInfo(srv, deps)
	registerScreenCapture(srv, deps, state)
	registerMouseAction(srv, deps, state)
	registerKeyboardAction(srv, deps)
	registerGUIBatch(srv, deps, state)
	registerUIInspect(srv, deps)
	registerUIClick(srv, deps, state)
	registerProTools(srv, deps, state)
}

type emptyInput struct{}

type screenInfoOutput struct {
	Displays []platform.DisplayInfo `json:"displays"`
}

func registerScreenInfo(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "screen_info",
		Title:       "Get Screen & Monitor Info",
		Description: "List connected monitors with their desktop-coordinate bounds, scale factor where available, and primary flag.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, _ emptyInput) (screenInfoOutput, error) {
		displays, err := deps.Platform.ListDisplays(ctx)
		if err != nil {
			return screenInfoOutput{}, err
		}
		return screenInfoOutput{Displays: displays}, nil
	})
}

type screenCaptureInput struct {
	DisplayIndex    *int   `json:"display_index,omitempty" jsonschema:"Monitor index (0 = primary monitor default; -1 = full virtual desktop across all monitors; -2 = monitor containing the active foreground window)"`
	WindowHandle    uint64 `json:"window_handle,omitempty" jsonschema:"Optional specific window handle (from window_list) to capture"`
	RegionX         int    `json:"region_x,omitempty" jsonschema:"Optional crop region X in physical pixels"`
	RegionY         int    `json:"region_y,omitempty" jsonschema:"Optional crop region Y in physical pixels"`
	RegionW         int    `json:"region_w,omitempty" jsonschema:"Optional crop region width in physical pixels"`
	RegionH         int    `json:"region_h,omitempty" jsonschema:"Optional crop region height in physical pixels"`
	MaxWidth        int    `json:"max_width,omitempty" jsonschema:"Max image width in pixels (default 1280, max 3840)"`
	Quality         int    `json:"quality,omitempty" jsonschema:"JPEG quality 1-95 (default 75)"`
	OCR             bool   `json:"ocr,omitempty" jsonschema:"Run native Windows WinRT OCR (or Tesseract fallback) and include recognized text + word bounding boxes"`
	Annotate        bool   `json:"annotate,omitempty" jsonschema:"Overlay numbered Set-of-Mark (SoM) bounding boxes onto the screenshot and return marks table for direct mark_id clicking"`
	AnnotateMode    string `json:"annotate_mode,omitempty" jsonschema:"Set-of-Mark source when annotate=true: uia (default), ocr, or hybrid (UIA + non-overlapping OCR words)"`
	MaxMarks        int    `json:"max_marks,omitempty" jsonschema:"Maximum Set-of-Mark overlays when annotate=true (default 60, max 150)"`
	PreferDXGI      bool   `json:"prefer_dxgi,omitempty" jsonschema:"Prefer GPU-accelerated DXGI Desktop Duplication capture on Windows (auto-falls back to GDI)"`
	SkipIfUnchanged bool   `json:"skip_if_unchanged,omitempty" jsonschema:"If true and frame_hash matches the previous capture, skip returning the image payload to save tokens and latency"`
	DiffOnly        bool   `json:"diff_only,omitempty" jsonschema:"If true, compare against the previous capture and crop the returned image to ONLY the region that changed (or return unchanged=true if nothing changed)"`
	SaveTemp        bool   `json:"save_temp,omitempty" jsonschema:"Save a temporary JPEG and include its path in the response (disabled by default)"`
}

func registerScreenCapture(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.RegisterRaw(srv, deps, &mcp.Tool{
		Name:        "screen_capture",
		Title:       "Capture Screen Screenshot",
		Description: "Capture a JPEG screenshot of a monitor, the full virtual desktop, a specific window, or a crop region. Supports Set-of-Mark visual grounding (annotate=true + annotate_mode=uia|ocr|hybrid -> click by mark_id), zero-dependency native Windows WinRT OCR (ocr=true), GPU-safe DXGI capture (prefer_dxgi=true), and frame-diff skipping (skip_if_unchanged=true).",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in screenCaptureInput) (*mcp.CallToolResult, error) {
		if in.SaveTemp && tools.IsReadOnlyBatch(ctx) {
			return nil, errors.New("save_temp=true is not allowed inside batch_read; call screen_capture directly or via batch")
		}
		if (in.RegionW != 0 || in.RegionH != 0) && (in.RegionW <= 0 || in.RegionH <= 0) {
			return nil, fmt.Errorf("invalid crop region %dx%d: both region_w and region_h must be > 0", in.RegionW, in.RegionH)
		}
		displayIdx := 0
		if in.DisplayIndex != nil {
			displayIdx = *in.DisplayIndex
		}
		res, err := deps.Platform.CaptureScreen(ctx, platform.ScreenCaptureOptions{
			DisplayIndex: displayIdx,
			WindowHandle: in.WindowHandle,
			RegionX:      in.RegionX,
			RegionY:      in.RegionY,
			RegionW:      in.RegionW,
			RegionH:      in.RegionH,
			MaxWidth:     in.MaxWidth,
			Quality:      in.Quality,
			PreferDXGI:   in.PreferDXGI,
		})
		if err != nil {
			return nil, err
		}

		if in.SkipIfUnchanged && !in.Annotate && res.FrameHash != 0 && res.FrameHash == state.lastFrameHash() {
			meta, mErr := json.Marshal(map[string]any{
				"unchanged":       true,
				"frame_hash":      res.FrameHash,
				"capture_backend": res.CaptureBackend,
			})
			if mErr != nil {
				return nil, mErr
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(meta)}}}, nil
		}

		prevFull := state.getFullFrame()
		state.setFullFrame(res)

		diffCropped := false
		var changedPct float64
		if in.DiffOnly && !in.Annotate && prevFull != nil &&
			prevFull.OriginX == res.OriginX && prevFull.OriginY == res.OriginY &&
			prevFull.SourceWidth == res.SourceWidth && prevFull.SourceHeight == res.SourceHeight {
			if diffRect, frac, ok := computeDiffCrop(prevFull.GrayThumb, res.GrayThumb, res.ImageWidth, res.ImageHeight); ok {
				if frac == 0 {
					meta, mErr := json.Marshal(map[string]any{
						"unchanged":       true,
						"frame_hash":      res.FrameHash,
						"capture_backend": res.CaptureBackend,
					})
					if mErr != nil {
						return nil, mErr
					}
					return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(meta)}}}, nil
				}
				changedPct = math.Round(frac*1000) / 10
				if frac < 0.65 {
					if cErr := cropJPEGSubRegion(res, diffRect, in.Quality); cErr == nil {
						diffCropped = true
					}
				}
			}
		}

		// Run OCR if explicitly requested or needed for OCR/hybrid Set-of-Mark annotation.
		annMode := strings.ToLower(strings.TrimSpace(in.AnnotateMode))
		if annMode == "" {
			annMode = "uia"
		}
		needOCR := in.OCR || (in.Annotate && (annMode == "ocr" || annMode == "hybrid"))
		var ocrRes *platform.OCRResult
		var ocrText string
		var ocrErr error
		if needOCR {
			ocrRes, ocrText, ocrErr = recognizeScreenTextWithPlatform(ctx, deps.Platform, res)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}

		var marks []SetOfMark
		if in.Annotate {
			var uiaElems []platform.UIElement
			if annMode == "uia" || annMode == "hybrid" {
				maxEl := in.MaxMarks
				if maxEl <= 0 {
					maxEl = 80
				}
				uiaElems, _, _ = deps.Platform.InspectUI(ctx, platform.UIInspectOptions{
					WindowHandle:    in.WindowHandle,
					MaxElements:     maxEl,
					InteractiveOnly: true,
				})
			}
			var ocrWords []platform.OCRWord
			if ocrRes != nil {
				ocrWords = ocrRes.Words
			}
			marks = buildSetOfMarks(res, uiaElems, ocrWords, annMode, in.MaxMarks)
			if len(marks) > 0 {
				if annotated, aErr := annotateScreenshotJPEG(res, marks, in.Quality); aErr == nil {
					res.JPEG = annotated
				}
			}
			state.setMarks(marks)
		}

		var imagePath string
		if in.SaveTemp {
			imagePath, err = saveScreenCaptureTempFile(deps, res.JPEG)
			if err != nil {
				return nil, err
			}
		}
		state.set(res)

		content, err := screenCaptureContentFull(res, imagePath, ocrText, ocrRes, ocrErr, marks, diffCropped, changedPct)
		if err != nil {
			return nil, err
		}
		return &mcp.CallToolResult{Content: content}, nil
	})
}

func recognizeScreenTextWithPlatform(ctx context.Context, plat platform.Platform, res *platform.ScreenCaptureResult) (*platform.OCRResult, string, error) {
	if plat != nil {
		ocrRes, err := plat.RecognizeOCR(ctx, res.JPEG, res.OriginX, res.OriginY, res.ScaleX, res.ScaleY)
		if err == nil && ocrRes != nil {
			return ocrRes, ocrRes.Text, nil
		}
		if err != nil && !errors.Is(err, platform.ErrUnsupported) {
			// Fall back to external Tesseract if WinRT OCR failed for any reason.
			if text, tErr := recognizeScreenText(ctx, res.JPEG); tErr == nil {
				return &platform.OCRResult{Text: text, Engine: "tesseract"}, text, nil
			}
			return nil, "", err
		}
	}
	text, err := recognizeScreenText(ctx, res.JPEG)
	if err != nil {
		return nil, "", err
	}
	return &platform.OCRResult{Text: text, Engine: "tesseract"}, text, nil
}

func screenCaptureContent(res *platform.ScreenCaptureResult, imagePath, ocrText string, ocrErr error) ([]mcp.Content, error) {
	return screenCaptureContentFull(res, imagePath, ocrText, nil, ocrErr, nil, false, 0)
}

func screenCaptureContentFull(res *platform.ScreenCaptureResult, imagePath, ocrText string, ocrRes *platform.OCRResult, ocrErr error, marks []SetOfMark, diffCropped bool, changedPct float64) ([]mcp.Content, error) {
	metadata := struct {
		*platform.ScreenCaptureResult
		ScreenshotPath string             `json:"screenshot_path,omitempty"`
		OCRText        string             `json:"ocr_text,omitempty"`
		OCREngine      string             `json:"ocr_engine,omitempty"`
		OCRWords       []platform.OCRWord `json:"ocr_words,omitempty"`
		OCRError       string             `json:"ocr_error,omitempty"`
		MarksCount     int                `json:"marks_count,omitempty"`
		Marks          []SetOfMark        `json:"marks,omitempty"`
		DiffCropped    bool               `json:"diff_cropped,omitempty"`
		ChangedPercent float64            `json:"changed_percent,omitempty"`
	}{
		ScreenCaptureResult: res,
		ScreenshotPath:      imagePath,
		OCRText:             strings.TrimSpace(ocrText),
		MarksCount:          len(marks),
		Marks:               marks,
		DiffCropped:         diffCropped,
		ChangedPercent:      changedPct,
	}
	if ocrRes != nil {
		metadata.OCREngine = ocrRes.Engine
		if len(marks) == 0 && len(ocrRes.Words) > 0 {
			// Include word boxes when OCR was requested directly without SoM duplication.
			if len(ocrRes.Words) <= 200 {
				metadata.OCRWords = ocrRes.Words
			} else {
				metadata.OCRWords = ocrRes.Words[:200]
			}
		}
	}
	if ocrErr != nil {
		metadata.OCRError = ocrErr.Error()
	}
	encodedMetadata, err := json.Marshal(metadata)
	if err != nil {
		return nil, fmt.Errorf("encode screen capture metadata: %w", err)
	}
	return []mcp.Content{
		&mcp.ImageContent{
			Data:     res.JPEG,
			MIMEType: res.MIMEType,
		},
		&mcp.TextContent{Text: string(encodedMetadata)},
	}, nil
}

func saveScreenCaptureTempFile(deps tools.Dependencies, jpeg []byte) (string, error) {
	if len(jpeg) == 0 {
		return "", errors.New("screen capture returned empty JPEG data")
	}
	if err := deps.Policy.CheckPath(os.TempDir(), true); err != nil {
		return "", fmt.Errorf("save screenshot temporary file: %w", err)
	}
	file, err := os.CreateTemp("", "gemini-pc-screen-*.jpg")
	if err != nil {
		return "", fmt.Errorf("create screenshot temporary file: %w", err)
	}
	path := file.Name()
	if _, err := file.Write(jpeg); err != nil {
		closeErr := file.Close()
		removeErr := os.Remove(path)
		return "", errors.Join(fmt.Errorf("write screenshot temporary file: %w", err), closeErr, removeErr)
	}
	if err := file.Close(); err != nil {
		removeErr := os.Remove(path)
		return "", errors.Join(fmt.Errorf("close screenshot temporary file: %w", err), removeErr)
	}
	trackTempScreenshot(path)
	return path, nil
}

type limitedBytesBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBytesBuffer) Write(p []byte) (int, error) {
	orig := len(p)
	if l.limit > 0 {
		rem := l.limit - l.buf.Len()
		if rem <= 0 {
			return orig, nil
		}
		if len(p) > rem {
			p = p[:rem]
		}
	}
	_, _ = l.buf.Write(p)
	return orig, nil
}

func recognizeScreenText(ctx context.Context, jpeg []byte) (string, error) {
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		return "", fmt.Errorf("Tesseract OCR unavailable; install Tesseract and English language data: %w", err)
	}
	ocrCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ocrCtx, bin, "stdin", "stdout", "-l", "eng", "--psm", "11")
	hideWindow(cmd)
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = bytes.NewReader(jpeg)
	stdout := &limitedBytesBuffer{limit: maxOCROutputBytes}
	stderr := &limitedBytesBuffer{limit: 64 * 1024}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ocrCtx.Err(); ctxErr != nil {
			return "", fmt.Errorf("Tesseract OCR interrupted: %w", ctxErr)
		}
		detail := strings.TrimSpace(stderr.buf.String())
		if detail != "" {
			return "", fmt.Errorf("Tesseract OCR failed: %s", detail)
		}
		return "", fmt.Errorf("run Tesseract OCR: %w", err)
	}
	return strings.TrimSpace(stdout.buf.String()), nil
}

func parseCoordSpace(raw string) (useScreenshot bool, err error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "desktop", "physical":
		return false, nil
	case "screenshot":
		return true, nil
	default:
		return false, fmt.Errorf("unsupported coord_space %q (use desktop, physical, or screenshot)", raw)
	}
}

func validateMouseButton(raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "left", "right", "middle":
		return nil
	default:
		return fmt.Errorf("unsupported mouse button %q (use left, right, or middle)", raw)
	}
}

type mouseActionInput struct {
	Action     string           `json:"action" jsonschema:"Mouse action: move, click, double_click, right_click, middle_click, down, up, drag, drag_path, scroll, or hscroll"`
	X          int              `json:"x,omitempty" jsonschema:"Target X coordinate"`
	Y          int              `json:"y,omitempty" jsonschema:"Target Y coordinate"`
	EndX       int              `json:"end_x,omitempty" jsonschema:"End X coordinate (for drag)"`
	EndY       int              `json:"end_y,omitempty" jsonschema:"End Y coordinate (for drag)"`
	Path       []platform.Point `json:"path,omitempty" jsonschema:"Ordered waypoints [{x,y}, ...] for drag_path smooth multi-segment dragging"`
	Button     string           `json:"button,omitempty" jsonschema:"Mouse button for down/up/drag/drag_path: left (default), right, or middle"`
	Delta      int              `json:"delta,omitempty" jsonschema:"Wheel scroll notches for scroll/hscroll (positive = up/right, negative = down/left)"`
	Modifiers  []string         `json:"modifiers,omitempty" jsonschema:"Optional modifier keys held during the mouse action (e.g. [\"ctrl\"] for zoom scroll, [\"shift\"] for range click)"`
	Smooth     *bool            `json:"smooth,omitempty" jsonschema:"Optional per-call override for smooth eased cursor animation (false = instant teleport)"`
	CoordSpace string           `json:"coord_space,omitempty" jsonschema:"Coordinate space: desktop (default; physical accepted as alias) or screenshot (auto-mapped from last screen_capture)"`
}

type mouseActionOutput struct {
	Action    string `json:"action"`
	PhysicalX int    `json:"physical_x"`
	PhysicalY int    `json:"physical_y"`
	Status    string `json:"status"`
}

func registerMouseAction(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "mouse_action",
		Title:       "Perform Mouse Action",
		Description: "Move the mouse, click, double-click, right-click, middle-click, drag, polyline drag_path, or vertical/horizontal scroll on the host desktop, with optional modifier keys (e.g. Ctrl+scroll, Shift+click) and per-call smooth override.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in mouseActionInput) (mouseActionOutput, error) {
		if err := validateMouseButton(in.Button); err != nil {
			return mouseActionOutput{}, err
		}
		for _, m := range in.Modifiers {
			if err := platform.ValidateKeyName(m); err != nil {
				return mouseActionOutput{}, fmt.Errorf("modifier %q: %w", m, err)
			}
		}
		useScreenshot, err := parseCoordSpace(in.CoordSpace)
		if err != nil {
			return mouseActionOutput{}, err
		}
		px, py := in.X, in.Y
		endX, endY := in.EndX, in.EndY
		var mappedPath []platform.Point
		if len(in.Path) > 0 {
			mappedPath = make([]platform.Point, len(in.Path))
			for i, pt := range in.Path {
				if useScreenshot {
					mx, my, mErr := state.mapScreenshotCoord(pt.X, pt.Y)
					if mErr != nil {
						return mouseActionOutput{}, mErr
					}
					mappedPath[i] = platform.Point{X: mx, Y: my}
				} else {
					mappedPath[i] = pt
				}
			}
			px, py = mappedPath[0].X, mappedPath[0].Y
		} else if useScreenshot {
			px, py, err = state.mapScreenshotCoord(in.X, in.Y)
			if err != nil {
				return mouseActionOutput{}, err
			}
			if strings.EqualFold(in.Action, "drag") {
				endX, endY, err = state.mapScreenshotCoord(in.EndX, in.EndY)
				if err != nil {
					return mouseActionOutput{}, err
				}
			}
		}

		err = deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
			Action:    in.Action,
			X:         px,
			Y:         py,
			EndX:      endX,
			EndY:      endY,
			Path:      mappedPath,
			Button:    in.Button,
			Delta:     in.Delta,
			Modifiers: in.Modifiers,
			Smooth:    in.Smooth,
		})
		if err != nil {
			return mouseActionOutput{}, err
		}
		return mouseActionOutput{
			Action:    in.Action,
			PhysicalX: px,
			PhysicalY: py,
			Status:    "ok",
		}, nil
	})
}

type keyboardActionInput struct {
	Action string   `json:"action" jsonschema:"Keyboard action: type_text, key_press, key_combo, key_down, or key_up"`
	Text   string   `json:"text,omitempty" jsonschema:"Unicode text to type (for type_text)"`
	Key    string   `json:"key,omitempty" jsonschema:"Single key name (for key_press/key_down/key_up, e.g. enter, tab, esc, f5, a)"`
	Keys   []string `json:"keys,omitempty" jsonschema:"Simultaneous key combo (for key_combo, e.g. [\"ctrl\", \"c\"] or [\"win\", \"r\"])"`
}

type keyboardActionOutput struct {
	Action string `json:"action"`
	Status string `json:"status"`
}

func registerKeyboardAction(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "keyboard_action",
		Title:       "Perform Keyboard Action",
		Description: "Type Unicode text (supports English, Arabic, symbols, emoji) or send key presses and keyboard shortcuts (e.g. Ctrl+C, Alt+Tab, Win+R).",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in keyboardActionInput) (keyboardActionOutput, error) {
		err := deps.Platform.KeyboardAction(ctx, platform.KeyboardActionRequest{
			Action: in.Action,
			Text:   in.Text,
			Key:    in.Key,
			Keys:   in.Keys,
		})
		if err != nil {
			return keyboardActionOutput{}, err
		}
		return keyboardActionOutput{Action: in.Action, Status: "ok"}, nil
	})
}

type batchStep struct {
	Type          string           `json:"type" jsonschema:"Step type: move, click, double_click, right_click, middle_click, drag, drag_path, scroll, hscroll, mark_click, ui_click, ui_action, ui_wait, assert_ui, ocr_click, ocr_wait, assert_ocr, image_click, paste_text, wait_window, wait_settle, window_focus, type_text, key_press, key_combo, key_down, key_up, sleep, or wait"`
	X             int              `json:"x,omitempty" jsonschema:"X coordinate (for mouse steps)"`
	Y             int              `json:"y,omitempty" jsonschema:"Y coordinate (for mouse steps)"`
	EndX          int              `json:"end_x,omitempty" jsonschema:"End X coordinate (for drag)"`
	EndY          int              `json:"end_y,omitempty" jsonschema:"End Y coordinate (for drag)"`
	Path          []platform.Point `json:"path,omitempty" jsonschema:"Waypoints [{x,y},...] for drag_path"`
	Button        string           `json:"button,omitempty" jsonschema:"Mouse button (for drag/drag_path)"`
	Modifiers     []string         `json:"modifiers,omitempty" jsonschema:"Modifier keys held during mouse step"`
	Delta         int              `json:"delta,omitempty" jsonschema:"Scroll wheel delta (for scroll/hscroll)"`
	CoordSpace    string           `json:"coord_space,omitempty" jsonschema:"desktop coordinates (default; physical accepted as alias) or screenshot coordinates"`
	MarkID        int              `json:"mark_id,omitempty" jsonschema:"Set-of-Mark ID (for mark_click or ui_action)"`
	Action        string           `json:"action,omitempty" jsonschema:"Sub-action for mark_click/ocr_click/image_click (click, double_click, right_click) or ui_action (invoke, set_value, toggle, select, expand, collapse, focus, scroll_into_view)"`
	Value         string           `json:"value,omitempty" jsonschema:"Text value for ui_action=set_value"`
	Name          string           `json:"name,omitempty" jsonschema:"Element name or automation_id to find (for ui_click, ui_action, and ui_wait)"`
	ControlType   string           `json:"control_type,omitempty" jsonschema:"Optional control type filter for ui_click/ui_action/ui_wait"`
	NearText      string           `json:"near_text,omitempty" jsonschema:"Optional nearby anchor label to disambiguate duplicate elements in ui_click"`
	ScrollToFind  bool             `json:"scroll_to_find,omitempty" jsonschema:"Auto-scroll down to locate offscreen elements in ui_click"`
	TitleContains string           `json:"title_contains,omitempty" jsonschema:"Window title/process substring (for wait_window or window_focus)"`
	TemplatePath  string           `json:"template_path,omitempty" jsonschema:"Reference icon path (for image_click)"`
	MinConfidence float64          `json:"min_confidence,omitempty" jsonschema:"Match confidence 0.5-1.0 (for image_click, default 0.80)"`
	WindowHandle  uint64           `json:"window_handle,omitempty" jsonschema:"Optional target window handle for ui_click/ui_action/ui_wait/ocr_click/window_focus"`
	Text          string           `json:"text,omitempty" jsonschema:"Text to type/paste (for type_text/paste_text) or OCR phrase (for ocr_click/ocr_wait)"`
	PlainPaste    bool             `json:"plain_paste,omitempty" jsonschema:"Use Ctrl+Shift+V (for paste_text)"`
	PressEnter    bool             `json:"press_enter,omitempty" jsonschema:"Press Enter after pasting (for paste_text)"`
	Occurrence    int              `json:"occurrence,omitempty" jsonschema:"1-based occurrence index for ui_click/ocr_click (default 1)"`
	Key           string           `json:"key,omitempty" jsonschema:"Key name (for key_press, key_down, key_up)"`
	Keys          []string         `json:"keys,omitempty" jsonschema:"Key combination (for key_combo)"`
	Ms            int              `json:"ms,omitempty" jsonschema:"Milliseconds to wait (for sleep/wait max 10000; for ui_wait/ocr_wait/wait_window/wait_settle timeout default 5000 max 15000)"`
}

type guiBatchInput struct {
	Actions      []batchStep `json:"actions" jsonschema:"Ordered list of GUI actions to execute in one roundtrip (max 50 steps)"`
	StepDelayMs  int         `json:"step_delay_ms,omitempty" jsonschema:"Optional pause in milliseconds between steps (default 80, max 2000)"`
	CaptureAfter bool        `json:"capture_after,omitempty" jsonschema:"If true, capture and return a screenshot after the batch finishes (defaults to the active window's monitor)"`
	Annotate     bool        `json:"annotate,omitempty" jsonschema:"If true with capture_after=true, overlay Set-of-Mark numbered badges onto the returned screenshot"`
	AnnotateMode string      `json:"annotate_mode,omitempty" jsonschema:"Set-of-Mark source when annotate=true: uia (default), ocr, or hybrid"`
	PreferDXGI   bool        `json:"prefer_dxgi,omitempty" jsonschema:"Prefer GPU-accelerated DXGI capture when capture_after=true"`
	WindowHandle uint64      `json:"window_handle,omitempty" jsonschema:"Optional window handle to capture when capture_after=true"`
	DisplayIndex *int        `json:"display_index,omitempty" jsonschema:"Optional monitor index when capture_after=true (0=primary, -1=all monitors, -2=active window's monitor; omit to default to -2)"`
	MaxWidth     int         `json:"max_width,omitempty" jsonschema:"Optional screenshot width cap when capture_after=true (default 1280)"`
	OCR          bool        `json:"ocr,omitempty" jsonschema:"Run native Windows WinRT OCR (or Tesseract fallback) on the capture_after screenshot"`
	SaveTemp     bool        `json:"save_temp,omitempty" jsonschema:"Save the capture_after JPEG to a temporary file and return its path (disabled by default)"`
}

const validGUIBatchStepTypes = "move, click, double_click, right_click, middle_click, drag, drag_path, scroll, hscroll, mark_click, ui_click, ui_action, ui_wait, assert_ui, ocr_click, ocr_wait, assert_ocr, image_click, paste_text, wait_window, wait_settle, window_focus, type_text, key_press, key_combo, key_down, key_up, sleep, or wait"

func validateGUIBatchSteps(actions []batchStep, state *captureState) error {
	for idx, step := range actions {
		kind := strings.ToLower(strings.TrimSpace(step.Type))
		switch kind {
		case "sleep", "wait", "wait_settle":
		case "move", "click", "double_click", "right_click", "middle_click", "drag", "drag_path", "scroll", "hscroll":
			if err := validateMouseButton(step.Button); err != nil {
				return fmt.Errorf("step %d: %w", idx+1, err)
			}
			for _, m := range step.Modifiers {
				if err := platform.ValidateKeyName(m); err != nil {
					return fmt.Errorf("step %d (modifier): %w", idx+1, err)
				}
			}
			if kind == "drag_path" && len(step.Path) < 2 {
				return fmt.Errorf("step %d (drag_path): path with at least 2 points is required", idx+1)
			}
			useScreenshot, err := parseCoordSpace(step.CoordSpace)
			if err != nil {
				return fmt.Errorf("step %d: %w", idx+1, err)
			}
			if useScreenshot && !state.hasLast() {
				return fmt.Errorf("step %d: no previous screen_capture available for coord_space=screenshot; call screen_capture first or use coord_space=desktop", idx+1)
			}
		case "mark_click":
			if step.MarkID <= 0 {
				return fmt.Errorf("step %d (mark_click): positive mark_id is required", idx+1)
			}
		case "ui_click":
			if step.MarkID <= 0 && strings.TrimSpace(step.Name) == "" {
				return fmt.Errorf("step %d (ui_click): element name or mark_id is required", idx+1)
			}
		case "ui_action":
			if step.MarkID <= 0 && strings.TrimSpace(step.Name) == "" {
				return fmt.Errorf("step %d (ui_action): element name or mark_id is required", idx+1)
			}
		case "ui_wait", "assert_ui":
			if strings.TrimSpace(step.Name) == "" {
				return fmt.Errorf("step %d (%s): element name is required", idx+1, kind)
			}
		case "ocr_click", "ocr_wait", "assert_ocr":
			if strings.TrimSpace(step.Text) == "" {
				return fmt.Errorf("step %d (%s): text is required", idx+1, kind)
			}
		case "image_click":
			if strings.TrimSpace(step.TemplatePath) == "" {
				return fmt.Errorf("step %d (image_click): template_path is required", idx+1)
			}
		case "wait_window":
			if strings.TrimSpace(step.TitleContains) == "" {
				return fmt.Errorf("step %d (wait_window): title_contains is required", idx+1)
			}
		case "window_focus":
			if step.WindowHandle == 0 && strings.TrimSpace(step.TitleContains) == "" {
				return fmt.Errorf("step %d (window_focus): window_handle or title_contains is required", idx+1)
			}
		case "type_text", "paste_text":
		case "key_press", "key_down", "key_up":
			if err := platform.ValidateKeyName(step.Key); err != nil {
				return fmt.Errorf("step %d (%s): %w", idx+1, kind, err)
			}
		case "key_combo":
			if len(step.Keys) == 0 {
				return fmt.Errorf("step %d (key_combo): keys list is required", idx+1)
			}
			for _, k := range step.Keys {
				if err := platform.ValidateKeyName(k); err != nil {
					return fmt.Errorf("step %d (key_combo): %w", idx+1, err)
				}
			}
		default:
			return fmt.Errorf("step %d: unsupported action type %q (use %s)", idx+1, step.Type, validGUIBatchStepTypes)
		}
	}
	return nil
}

func waitForUIElement(ctx context.Context, plat platform.Platform, step batchStep, timeoutMs int) error {
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := findUIElement(waitCtx, plat, step.WindowHandle, step.Name, step.ControlType); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if waitCtx.Err() != nil {
			return fmt.Errorf("timed out after %dms waiting for element", timeoutMs)
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-timer.C:
		case <-waitCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("timed out after %dms waiting for element", timeoutMs)
		}
	}
}

func registerGUIBatch(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.RegisterRaw(srv, deps, &mcp.Tool{
		Name:        "gui_batch",
		Title:       "Execute Multi-Step GUI Batch",
		Description: "Execute a sequence of mouse clicks, ui_click (live semantic lookup by element name), typing, key combos, and short sleeps in one fast tool call. With capture_after=true, returns the batch summary, screenshot, and coordinate metadata. Set ocr=true or save_temp=true to enable those optional behaviors. Only batch fixed-coordinate clicks when layout won't shift; use ui_click or capture_after=true whenever an action opens a new dialog, menu, or page.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in guiBatchInput) (*mcp.CallToolResult, error) {
		if len(in.Actions) == 0 {
			return nil, errors.New("actions list must not be empty")
		}
		if len(in.Actions) > 50 {
			return nil, errors.New("actions list exceeds maximum of 50 steps")
		}
		// Pre-validate every step before mutating desktop state so a malformed trailing step
		// never leaves earlier clicks or keystrokes partially applied.
		if err := validateGUIBatchSteps(in.Actions, state); err != nil {
			return nil, err
		}

		stepDelay := in.StepDelayMs
		if stepDelay <= 0 {
			stepDelay = 80
		}
		if stepDelay > 2000 {
			stepDelay = 2000
		}

		clientLabel := tools.ClientLabelFromContext(ctx)

		for idx, step := range in.Actions {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if deps.Policy != nil && deps.Policy.Paused() {
				return nil, policy.ErrPaused
			}

			kind := strings.ToLower(strings.TrimSpace(step.Type))
			switch kind {
			case "sleep", "wait":
				ms := step.Ms
				if ms <= 0 {
					ms = 250
				}
				if ms > 10000 {
					ms = 10000
				}
				timer := time.NewTimer(time.Duration(ms) * time.Millisecond)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			case "move", "click", "double_click", "right_click", "middle_click", "drag", "drag_path", "scroll", "hscroll":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (%s)", clientLabel, idx+1, len(in.Actions), kind))
				}
				useScreenshot, _ := parseCoordSpace(step.CoordSpace)
				px, py := step.X, step.Y
				endX, endY := step.EndX, step.EndY
				var mappedPath []platform.Point
				if len(step.Path) > 0 {
					mappedPath = make([]platform.Point, len(step.Path))
					for pi, pt := range step.Path {
						if useScreenshot {
							mx, my, err := state.mapScreenshotCoord(pt.X, pt.Y)
							if err != nil {
								return nil, fmt.Errorf("step %d: %w", idx+1, err)
							}
							mappedPath[pi] = platform.Point{X: mx, Y: my}
						} else {
							mappedPath[pi] = pt
						}
					}
				} else if useScreenshot {
					var err error
					px, py, err = state.mapScreenshotCoord(step.X, step.Y)
					if err != nil {
						return nil, fmt.Errorf("step %d: %w", idx+1, err)
					}
					if kind == "drag" {
						endX, endY, err = state.mapScreenshotCoord(step.EndX, step.EndY)
						if err != nil {
							return nil, fmt.Errorf("step %d: %w", idx+1, err)
						}
					}
				}
				if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
					Action:    kind,
					X:         px,
					Y:         py,
					EndX:      endX,
					EndY:      endY,
					Path:      mappedPath,
					Button:    step.Button,
					Delta:     step.Delta,
					Modifiers: step.Modifiers,
				}); err != nil {
					return nil, fmt.Errorf("step %d (%s): %w", idx+1, kind, err)
				}
			case "mark_click":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (mark #%d)", clientLabel, idx+1, len(in.Actions), step.MarkID))
				}
				mk, ok := state.getMark(step.MarkID)
				if !ok {
					return nil, fmt.Errorf("step %d (mark_click #%d): mark not found in last annotated capture", idx+1, step.MarkID)
				}
				mAct := strings.ToLower(strings.TrimSpace(step.Action))
				if mAct == "" {
					mAct = "click"
				}
				if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
					Action: mAct,
					X:      mk.CenterX,
					Y:      mk.CenterY,
				}); err != nil {
					return nil, fmt.Errorf("step %d (mark_click #%d): %w", idx+1, step.MarkID, err)
				}
			case "ui_click":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (click %s)", clientLabel, idx+1, len(in.Actions), step.Name))
				}
				var cx, cy int
				if step.MarkID > 0 {
					mk, ok := state.getMark(step.MarkID)
					if !ok {
						return nil, fmt.Errorf("step %d (ui_click mark #%d): mark not found", idx+1, step.MarkID)
					}
					cx, cy = mk.CenterX, mk.CenterY
				} else {
					el, err := findUIElementSmart(ctx, deps.Platform, smartFindOptions{
						WindowHandle: step.WindowHandle,
						Name:         step.Name,
						ControlType:  step.ControlType,
						NearText:     step.NearText,
						Occurrence:   step.Occurrence,
						ScrollToFind: step.ScrollToFind,
					})
					if err != nil {
						return nil, fmt.Errorf("step %d (ui_click %q): %w", idx+1, step.Name, err)
					}
					cx, cy = el.CenterX, el.CenterY
				}
				if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
					Action: "click",
					X:      cx,
					Y:      cy,
				}); err != nil {
					return nil, fmt.Errorf("step %d (ui_click %q): %w", idx+1, step.Name, err)
				}
			case "ui_action":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (ui_action %s)", clientLabel, idx+1, len(in.Actions), step.Action))
				}
				req := platform.UIActionRequest{
					WindowHandle: step.WindowHandle,
					Name:         step.Name,
					ControlType:  step.ControlType,
					Action:       step.Action,
					Value:        step.Value,
				}
				if step.MarkID > 0 {
					mk, ok := state.getMark(step.MarkID)
					if !ok {
						return nil, fmt.Errorf("step %d (ui_action mark #%d): mark not found", idx+1, step.MarkID)
					}
					req.PointX = mk.CenterX
					req.PointY = mk.CenterY
					req.HasPoint = true
				}
				if _, err := deps.Platform.UIAction(ctx, req); err != nil {
					return nil, fmt.Errorf("step %d (ui_action): %w", idx+1, err)
				}
			case "ocr_click":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (ocr_click %s)", clientLabel, idx+1, len(in.Actions), step.Text))
				}
				capRes, err := deps.Platform.CaptureScreen(ctx, platform.ScreenCaptureOptions{
					DisplayIndex: -2,
					WindowHandle: step.WindowHandle,
					MaxWidth:     1920,
					Quality:      85,
				})
				if err != nil {
					return nil, fmt.Errorf("step %d (ocr_click %q): %w", idx+1, step.Text, err)
				}
				ocrRes, err := deps.Platform.RecognizeOCR(ctx, capRes.JPEG, capRes.OriginX, capRes.OriginY, capRes.ScaleX, capRes.ScaleY)
				if err != nil {
					return nil, fmt.Errorf("step %d (ocr_click %q): %w", idx+1, step.Text, err)
				}
				match, ok := matchOCRPhrase(ocrRes.Words, step.Text, step.Occurrence)
				if !ok {
					return nil, fmt.Errorf("step %d (ocr_click %q): text not found on screen", idx+1, step.Text)
				}
				mAct := strings.ToLower(strings.TrimSpace(step.Action))
				if mAct == "" {
					mAct = "click"
				}
				if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
					Action: mAct,
					X:      match.CenterX,
					Y:      match.CenterY,
				}); err != nil {
					return nil, fmt.Errorf("step %d (ocr_click %q): %w", idx+1, step.Text, err)
				}
			case "assert_ui":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (assert_ui %s)", clientLabel, idx+1, len(in.Actions), step.Name))
				}
				if _, err := findUIElementFresh(ctx, deps.Platform, step.WindowHandle, step.Name, step.ControlType); err != nil {
					return nil, fmt.Errorf("step %d (assert_ui %q): assertion failed: %w", idx+1, step.Name, err)
				}
			case "assert_ocr":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (assert_ocr %s)", clientLabel, idx+1, len(in.Actions), step.Text))
				}
				capRes, err := deps.Platform.CaptureScreen(ctx, platform.ScreenCaptureOptions{
					DisplayIndex: -2,
					WindowHandle: step.WindowHandle,
					MaxWidth:     1600,
					Quality:      80,
				})
				if err != nil {
					return nil, fmt.Errorf("step %d (assert_ocr %q): %w", idx+1, step.Text, err)
				}
				ocrRes, err := deps.Platform.RecognizeOCR(ctx, capRes.JPEG, capRes.OriginX, capRes.OriginY, capRes.ScaleX, capRes.ScaleY)
				if err != nil {
					return nil, fmt.Errorf("step %d (assert_ocr %q): %w", idx+1, step.Text, err)
				}
				if _, ok := matchOCRPhrase(ocrRes.Words, step.Text, 1); !ok {
					return nil, fmt.Errorf("step %d (assert_ocr %q): assertion failed: text not visible on screen", idx+1, step.Text)
				}
			case "ocr_wait":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (ocr_wait %s)", clientLabel, idx+1, len(in.Actions), step.Text))
				}
				timeoutMs := step.Ms
				if timeoutMs <= 0 {
					timeoutMs = 5000
				}
				if timeoutMs > 15000 {
					timeoutMs = 15000
				}
				if err := waitForOCRText(ctx, deps.Platform, step.WindowHandle, step.Text, timeoutMs); err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					return nil, fmt.Errorf("step %d (ocr_wait %q): %w", idx+1, step.Text, err)
				}
			case "paste_text":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (paste_text)", clientLabel, idx+1, len(in.Actions)))
				}
				if _, err := executePasteText(ctx, deps.Platform, step.Text, step.PlainPaste, step.PressEnter, false); err != nil {
					return nil, fmt.Errorf("step %d (paste_text): %w", idx+1, err)
				}
			case "window_focus":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (focus window)", clientLabel, idx+1, len(in.Actions)))
				}
				if _, err := deps.Platform.ManageWindow(ctx, platform.WindowManageRequest{
					Handle:        step.WindowHandle,
					TitleContains: step.TitleContains,
					Action:        "focus",
				}); err != nil {
					return nil, fmt.Errorf("step %d (window_focus): %w", idx+1, err)
				}
			case "wait_window":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (wait_window %s)", clientLabel, idx+1, len(in.Actions), step.TitleContains))
				}
				timeoutMs := step.Ms
				if timeoutMs <= 0 {
					timeoutMs = 5000
				}
				if timeoutMs > 15000 {
					timeoutMs = 15000
				}
				if err := waitForWindowTitle(ctx, deps.Platform, step.TitleContains, timeoutMs); err != nil {
					return nil, fmt.Errorf("step %d (wait_window %q): %w", idx+1, step.TitleContains, err)
				}
			case "wait_settle":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (wait_settle)", clientLabel, idx+1, len(in.Actions)))
				}
				timeoutMs := step.Ms
				if timeoutMs <= 0 {
					timeoutMs = 5000
				}
				if timeoutMs > 15000 {
					timeoutMs = 15000
				}
				if err := waitForScreenSettleQuick(ctx, deps.Platform, step.WindowHandle, timeoutMs); err != nil {
					return nil, fmt.Errorf("step %d (wait_settle): %w", idx+1, err)
				}
			case "image_click":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (image_click)", clientLabel, idx+1, len(in.Actions)))
				}
				if err := executeBatchImageClick(ctx, deps, state, step); err != nil {
					return nil, fmt.Errorf("step %d (image_click): %w", idx+1, err)
				}
			case "ui_wait":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (waiting %s)", clientLabel, idx+1, len(in.Actions), step.Name))
				}
				timeoutMs := step.Ms
				if timeoutMs <= 0 {
					timeoutMs = 5000
				}
				if timeoutMs > 15000 {
					timeoutMs = 15000
				}
				if err := waitForUIElement(ctx, deps.Platform, step, timeoutMs); err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					return nil, fmt.Errorf("step %d (ui_wait %q): %w", idx+1, step.Name, err)
				}
			case "type_text", "key_press", "key_combo", "key_down", "key_up":
				if deps.OnActivity != nil {
					deps.OnActivity("gui_batch", fmt.Sprintf("%s · Step %d/%d (%s)", clientLabel, idx+1, len(in.Actions), kind))
				}
				if err := deps.Platform.KeyboardAction(ctx, platform.KeyboardActionRequest{
					Action: kind,
					Text:   step.Text,
					Key:    step.Key,
					Keys:   step.Keys,
				}); err != nil {
					return nil, fmt.Errorf("step %d (%s): %w", idx+1, kind, err)
				}
			default:
				return nil, fmt.Errorf("step %d: unsupported action type %q (use %s)", idx+1, step.Type, validGUIBatchStepTypes)
			}

			if idx < len(in.Actions)-1 && kind != "sleep" && kind != "wait" {
				timer := time.NewTimer(time.Duration(stepDelay) * time.Millisecond)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					return nil, ctx.Err()
				}
			}
		}

		summary := map[string]any{
			"steps_executed": len(in.Actions),
			"status":         "ok",
		}
		var content []mcp.Content

		if in.CaptureAfter {
			timer := time.NewTimer(70 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
			displayIdx := -2 // Active foreground window's monitor by default.
			if in.DisplayIndex != nil {
				displayIdx = *in.DisplayIndex
			}
			res, err := deps.Platform.CaptureScreen(ctx, platform.ScreenCaptureOptions{
				DisplayIndex: displayIdx,
				WindowHandle: in.WindowHandle,
				MaxWidth:     in.MaxWidth,
				Quality:      75,
				PreferDXGI:   in.PreferDXGI,
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				summary["capture_error"] = err.Error()
			} else {
				summary["capture"] = res
				annMode := strings.ToLower(strings.TrimSpace(in.AnnotateMode))
				if annMode == "" {
					annMode = "uia"
				}
				needOCR := in.OCR || (in.Annotate && (annMode == "ocr" || annMode == "hybrid"))
				var ocrRes *platform.OCRResult
				if needOCR {
					var ocrText string
					var ocrErr error
					ocrRes, ocrText, ocrErr = recognizeScreenTextWithPlatform(ctx, deps.Platform, res)
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if ocrErr != nil {
						summary["ocr_error"] = ocrErr.Error()
					} else {
						summary["ocr_text"] = ocrText
						if ocrRes != nil {
							summary["ocr_engine"] = ocrRes.Engine
						}
					}
				}
				if in.Annotate {
					var uiaElems []platform.UIElement
					if annMode == "uia" || annMode == "hybrid" {
						uiaElems, _, _ = deps.Platform.InspectUI(ctx, platform.UIInspectOptions{
							WindowHandle:    in.WindowHandle,
							MaxElements:     80,
							InteractiveOnly: true,
							BypassCache:     true,
						})
					}
					var ocrWords []platform.OCRWord
					if ocrRes != nil {
						ocrWords = ocrRes.Words
					}
					marks := buildSetOfMarks(res, uiaElems, ocrWords, annMode, 60)
					if len(marks) > 0 {
						if annotated, aErr := annotateScreenshotJPEG(res, marks, 78); aErr == nil {
							res.JPEG = annotated
						}
						summary["marks_count"] = len(marks)
						summary["marks"] = marks
					}
					state.setMarks(marks)
				}
				if in.SaveTemp {
					imagePath, saveErr := saveScreenCaptureTempFile(deps, res.JPEG)
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if saveErr != nil {
						summary["save_temp_error"] = saveErr.Error()
					} else {
						summary["screenshot_path"] = imagePath
					}
				}
				state.set(res)
				content = append(content, &mcp.ImageContent{Data: res.JPEG, MIMEType: res.MIMEType})
			}
		}
		b, err := json.Marshal(summary)
		if err != nil {
			return nil, fmt.Errorf("encode GUI batch summary: %w", err)
		}
		content = append([]mcp.Content{&mcp.TextContent{Text: string(b)}}, content...)
		return &mcp.CallToolResult{Content: content}, nil
	})
}

type uiInspectInput struct {
	WindowHandle    uint64 `json:"window_handle,omitempty" jsonschema:"Optional window handle to inspect (default: currently active foreground window)"`
	InteractiveOnly *bool  `json:"interactive_only,omitempty" jsonschema:"Filter to interactive clickable/editable controls exposed by the platform accessibility service (default true)"`
	Query           string `json:"query,omitempty" jsonschema:"Optional case-insensitive substring filter on element name or automation_id"`
	MaxElements     int    `json:"max_elements,omitempty" jsonschema:"Maximum elements to return (default 150, max 400)"`
	PointX          *int   `json:"point_x,omitempty" jsonschema:"Optional physical X coordinate to inspect the exact UI element under that point"`
	PointY          *int   `json:"point_y,omitempty" jsonschema:"Optional physical Y coordinate to inspect the exact UI element under that point"`
	FocusedOnly     bool   `json:"focused_only,omitempty" jsonschema:"If true, return only the currently keyboard-focused UI element"`
	BypassCache     bool   `json:"bypass_cache,omitempty" jsonschema:"If true, skip the 600ms UIA snapshot cache and force a fresh tree walk"`
}

type uiInspectOutput struct {
	WindowTitle string               `json:"window_title"`
	Count       int                  `json:"count"`
	Elements    []platform.UIElement `json:"elements"`
}

func registerUIInspect(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "ui_inspect",
		Title:       "Inspect UI Accessibility Tree",
		Description: "Inspect the active or target window's accessibility tree using native COM Windows UI Automation or Linux/X11 AT-SPI. Returns controls with names, roles, value, toggle/selection/focus state, supported UIA patterns, and screen coordinates. Also supports point_x/point_y element-at-point lookup and focused_only mode.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in uiInspectInput) (uiInspectOutput, error) {
		interOnly := true
		if in.InteractiveOnly != nil {
			interOnly = *in.InteractiveOnly
		}
		opts := platform.UIInspectOptions{
			WindowHandle:    in.WindowHandle,
			MaxElements:     in.MaxElements,
			InteractiveOnly: interOnly,
			Query:           in.Query,
			FocusedOnly:     in.FocusedOnly,
			BypassCache:     in.BypassCache,
		}
		if in.PointX != nil && in.PointY != nil {
			opts.PointX = *in.PointX
			opts.PointY = *in.PointY
			opts.HasPoint = true
		}
		elems, title, err := deps.Platform.InspectUI(ctx, opts)
		if err != nil {
			return uiInspectOutput{}, err
		}
		return uiInspectOutput{
			WindowTitle: title,
			Count:       len(elems),
			Elements:    elems,
		}, nil
	})
}

type uiClickInput struct {
	MarkID       int    `json:"mark_id,omitempty" jsonschema:"Set-of-Mark ID from the last annotated screen_capture (fastest, skips re-walking the UIA tree)"`
	Name         string `json:"name,omitempty" jsonschema:"Visible label, name, or automation_id of the UI element to click (supports fuzzy matching; required if mark_id is omitted)"`
	ControlType  string `json:"control_type,omitempty" jsonschema:"Optional control type filter (e.g. Button, Edit, MenuItem, TabItem, Hyperlink)"`
	NearText     string `json:"near_text,omitempty" jsonschema:"Optional nearby label/text anchor to disambiguate duplicate buttons (e.g. click Delete near Drafts)"`
	Occurrence   int    `json:"occurrence,omitempty" jsonschema:"1-based match index when multiple elements share a name (default 1)"`
	ScrollToFind bool   `json:"scroll_to_find,omitempty" jsonschema:"If true and element is not yet visible, automatically scroll down up to max_scrolls times until it appears"`
	MaxScrolls   int    `json:"max_scrolls,omitempty" jsonschema:"Maximum scroll steps when scroll_to_find=true (default 5, max 15)"`
	Action       string `json:"action,omitempty" jsonschema:"Click type: click (default), double_click, or right_click"`
	Method       string `json:"method,omitempty" jsonschema:"Execution method: mouse (default) or pattern (native UIA InvokePattern without moving cursor)"`
	WindowHandle uint64 `json:"window_handle,omitempty" jsonschema:"Optional target window handle (default: active foreground window)"`
}

type uiClickOutput struct {
	Element platform.UIElement `json:"element"`
	Action  string             `json:"action"`
	Method  string             `json:"method,omitempty"`
	Status  string             `json:"status"`
}

func registerUIClick(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "ui_click",
		Title:       "Click UI Element by Mark ID or Name",
		Description: "Click a UI element directly by its Set-of-Mark mark_id (from screen_capture with annotate=true) or by name/automation_id in Windows UI Automation or Linux AT-SPI. Set method=pattern to invoke via native UIA InvokePattern without moving the mouse cursor.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in uiClickInput) (uiClickOutput, error) {
		if in.MarkID <= 0 && strings.TrimSpace(in.Name) == "" {
			return uiClickOutput{}, errors.New("either mark_id or name is required")
		}
		act := strings.ToLower(strings.TrimSpace(in.Action))
		if act == "" {
			act = "click"
		}
		switch act {
		case "click", "double_click", "right_click":
		default:
			return uiClickOutput{}, fmt.Errorf("unsupported ui_click action %q (use click, double_click, or right_click)", in.Action)
		}

		method := strings.ToLower(strings.TrimSpace(in.Method))
		if method == "" {
			method = "mouse"
		}
		if method == "pattern" && act == "click" {
			req := platform.UIActionRequest{
				WindowHandle: in.WindowHandle,
				Name:         in.Name,
				ControlType:  in.ControlType,
				Action:       "invoke",
			}
			if in.MarkID > 0 {
				mk, ok := state.getMark(in.MarkID)
				if !ok {
					return uiClickOutput{}, fmt.Errorf("mark_id %d not found in last annotated capture", in.MarkID)
				}
				req.PointX = mk.CenterX
				req.PointY = mk.CenterY
				req.HasPoint = true
			}
			res, err := deps.Platform.UIAction(ctx, req)
			if err != nil {
				return uiClickOutput{}, err
			}
			return uiClickOutput{Element: res.Element, Action: act, Method: res.Method, Status: "ok"}, nil
		}

		var el platform.UIElement
		if in.MarkID > 0 {
			mk, ok := state.getMark(in.MarkID)
			if !ok {
				return uiClickOutput{}, fmt.Errorf("mark_id %d not found in last annotated capture; call screen_capture with annotate=true first", in.MarkID)
			}
			el = platform.UIElement{
				MarkID:       mk.MarkID,
				Name:         mk.Name,
				ControlType:  mk.ControlType,
				AutomationID: mk.AutomationID,
				Value:        mk.Value,
				ToggleState:  mk.ToggleState,
				Focused:      mk.Focused,
				Patterns:     mk.Patterns,
				X:            mk.X,
				Y:            mk.Y,
				Width:        mk.Width,
				Height:       mk.Height,
				CenterX:      mk.CenterX,
				CenterY:      mk.CenterY,
				Enabled:      mk.Enabled,
			}
		} else {
			var err error
			el, err = findUIElementSmart(ctx, deps.Platform, smartFindOptions{
				WindowHandle: in.WindowHandle,
				Name:         in.Name,
				ControlType:  in.ControlType,
				NearText:     in.NearText,
				Occurrence:   in.Occurrence,
				ScrollToFind: in.ScrollToFind,
				MaxScrolls:   in.MaxScrolls,
			})
			if err != nil {
				return uiClickOutput{}, err
			}
		}

		if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
			Action: act,
			X:      el.CenterX,
			Y:      el.CenterY,
		}); err != nil {
			return uiClickOutput{}, err
		}
		return uiClickOutput{Element: el, Action: act, Method: "mouse", Status: "ok"}, nil
	})
}

func waitForOCRText(ctx context.Context, plat platform.Platform, hwnd uint64, phrase string, timeoutMs int) error {
	deadline := time.Now().Add(time.Duration(timeoutMs) * time.Millisecond)
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		capRes, err := plat.CaptureScreen(waitCtx, platform.ScreenCaptureOptions{
			DisplayIndex: -2,
			WindowHandle: hwnd,
			MaxWidth:     1600,
			Quality:      80,
		})
		if err == nil {
			if ocrRes, oErr := plat.RecognizeOCR(waitCtx, capRes.JPEG, capRes.OriginX, capRes.OriginY, capRes.ScaleX, capRes.ScaleY); oErr == nil {
				if _, found := matchOCRPhrase(ocrRes.Words, phrase, 1); found {
					return nil
				}
			}
		}
		if waitCtx.Err() != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("timed out after %dms waiting for OCR text %q", timeoutMs, phrase)
		}
		t := time.NewTimer(200 * time.Millisecond)
		select {
		case <-t.C:
		case <-waitCtx.Done():
			t.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("timed out after %dms waiting for OCR text %q", timeoutMs, phrase)
		}
	}
}

func findUIElementFresh(ctx context.Context, plat platform.Platform, hwnd uint64, name, controlType string) (platform.UIElement, error) {
	return findUIElementOpts(ctx, plat, hwnd, name, controlType, true)
}

func findUIElement(ctx context.Context, plat platform.Platform, hwnd uint64, name, controlType string) (platform.UIElement, error) {
	return findUIElementOpts(ctx, plat, hwnd, name, controlType, false)
}

func findUIElementOpts(ctx context.Context, plat platform.Platform, hwnd uint64, name, controlType string, bypassCache bool) (platform.UIElement, error) {
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		return platform.UIElement{}, errors.New("element name is required")
	}
	ctype := strings.ToLower(strings.TrimSpace(controlType))

	// First search interactive controls (fast and high signal), then fall back to all controls.
	for _, interOnly := range []bool{true, false} {
		elems, _, err := plat.InspectUI(ctx, platform.UIInspectOptions{
			WindowHandle:    hwnd,
			MaxElements:     80,
			InteractiveOnly: interOnly,
			Query:           name,
			BypassCache:     bypassCache,
		})
		if err != nil {
			return platform.UIElement{}, err
		}
		bestScore := -1
		var best platform.UIElement
		for _, el := range elems {
			if ctype != "" && !strings.EqualFold(el.ControlType, ctype) {
				continue
			}
			score := 0
			nLow := strings.ToLower(strings.TrimSpace(el.Name))
			aLow := strings.ToLower(strings.TrimSpace(el.AutomationID))
			if nLow == target || aLow == target {
				score += 100
			} else if strings.HasPrefix(nLow, target) || strings.HasPrefix(aLow, target) {
				score += 50
			} else if strings.Contains(nLow, target) || strings.Contains(aLow, target) {
				score += 10
			} else {
				continue
			}
			if el.Enabled {
				score += 20
			}
			if score > bestScore {
				bestScore = score
				best = el
			}
		}
		if bestScore >= 0 {
			return best, nil
		}
	}
	return platform.UIElement{}, fmt.Errorf("no UI element found matching %q", name)
}
