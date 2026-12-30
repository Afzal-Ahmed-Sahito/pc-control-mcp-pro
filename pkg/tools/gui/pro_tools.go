package gui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

// registerProTools adds native UIA pattern control (ui_action), zero-dependency OCR clicking
// (ocr_click), event-driven waiting (wait_for), and cursor/caret inspection (cursor_info).
func registerProTools(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	registerUIAction(srv, deps, state)
	registerOCRClick(srv, deps, state)
	registerImageClick(srv, deps, state)
	registerWaitFor(srv, deps, state)
	registerCursorInfo(srv, deps)
	registerV2Tools(srv, deps, state)
}

type uiActionInput struct {
	Action          string `json:"action" jsonschema:"UIA pattern action: invoke, set_value, toggle, select, expand, collapse, focus, or scroll_into_view"`
	MarkID          int    `json:"mark_id,omitempty" jsonschema:"Set-of-Mark ID from the last annotated screen_capture (preferred when available)"`
	Name            string `json:"name,omitempty" jsonschema:"Visible label, name, or automation_id of the UI element (if mark_id is omitted)"`
	ControlType     string `json:"control_type,omitempty" jsonschema:"Optional control type filter (e.g. Button, Edit, CheckBox, TabItem, ComboBox)"`
	Value           string `json:"value,omitempty" jsonschema:"Text value to set (required for action=set_value)"`
	WindowHandle    uint64 `json:"window_handle,omitempty" jsonschema:"Optional target window handle (default: active foreground window)"`
	FallbackToClick bool   `json:"fallback_to_click,omitempty" jsonschema:"If true and invoke/toggle/select pattern is unsupported on the control, fall back to a physical mouse click"`
}

func registerUIAction(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "ui_action",
		Title:       "Invoke Native UIA Control Pattern",
		Description: "Directly invoke a native Windows UI Automation control pattern (invoke, set_value, toggle, select, expand, collapse, focus, scroll_into_view) by mark_id or element name — works without moving the physical cursor, handles occluded controls, and sets exact Unicode text without keyboard layout bugs.",
		InputSchema: tools.InputSchemaWithEnums[uiActionInput](map[string][]any{
			"action": {"invoke", "set_value", "toggle", "select", "expand", "collapse", "focus", "scroll_into_view"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in uiActionInput) (*platform.UIActionResult, error) {
		act := strings.ToLower(strings.TrimSpace(in.Action))
		if act == "" {
			act = "invoke"
		}
		req := platform.UIActionRequest{
			WindowHandle: in.WindowHandle,
			Name:         in.Name,
			ControlType:  in.ControlType,
			Action:       act,
			Value:        in.Value,
		}
		var fallbackMark *SetOfMark
		if in.MarkID > 0 {
			m, ok := state.getMark(in.MarkID)
			if !ok {
				return nil, fmt.Errorf("mark_id %d not found in last annotated capture; call screen_capture with annotate=true first", in.MarkID)
			}
			fallbackMark = &m
			req.PointX = m.CenterX
			req.PointY = m.CenterY
			req.HasPoint = true
			if req.Name == "" {
				req.Name = m.Name
			}
		} else if strings.TrimSpace(req.Name) == "" {
			return nil, errors.New("either mark_id or name is required")
		}

		res, err := deps.Platform.UIAction(ctx, req)
		if err == nil {
			return res, nil
		}
		if !in.FallbackToClick || (act != "invoke" && act != "toggle" && act != "select") {
			return nil, err
		}

		// Optional graceful fallback to mouse click if the target widget doesn't expose the pattern.
		var cx, cy int
		var el platform.UIElement
		if fallbackMark != nil {
			cx, cy = fallbackMark.CenterX, fallbackMark.CenterY
			el = platform.UIElement{
				MarkID:      fallbackMark.MarkID,
				Name:        fallbackMark.Name,
				ControlType: fallbackMark.ControlType,
				X:           fallbackMark.X,
				Y:           fallbackMark.Y,
				Width:       fallbackMark.Width,
				Height:      fallbackMark.Height,
				CenterX:     cx,
				CenterY:     cy,
				Enabled:     fallbackMark.Enabled,
			}
		} else {
			found, fErr := findUIElement(ctx, deps.Platform, in.WindowHandle, in.Name, in.ControlType)
			if fErr != nil {
				return nil, err
			}
			cx, cy = found.CenterX, found.CenterY
			el = found
		}
		if mErr := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
			Action: "click",
			X:      cx,
			Y:      cy,
		}); mErr != nil {
			return nil, mErr
		}
		return &platform.UIActionResult{
			Element: el,
			Action:  act,
			Method:  "mouse_fallback",
		}, nil
	})
}

type ocrClickInput struct {
	Text         string `json:"text" jsonschema:"Word or phrase to locate on screen using native Windows WinRT OCR (case-insensitive)"`
	Action       string `json:"action,omitempty" jsonschema:"Mouse action: click (default), double_click, right_click, or move"`
	Occurrence   int    `json:"occurrence,omitempty" jsonschema:"1-based match index when text appears multiple times (default 1)"`
	DisplayIndex *int   `json:"display_index,omitempty" jsonschema:"Monitor index (default -2 = active foreground window's monitor; 0 = primary; -1 = all monitors)"`
	WindowHandle uint64 `json:"window_handle,omitempty" jsonschema:"Optional specific window handle to scan"`
	RegionX      int    `json:"region_x,omitempty" jsonschema:"Optional crop region X in physical pixels"`
	RegionY      int    `json:"region_y,omitempty" jsonschema:"Optional crop region Y in physical pixels"`
	RegionW      int    `json:"region_w,omitempty" jsonschema:"Optional crop region width in physical pixels"`
	RegionH      int    `json:"region_h,omitempty" jsonschema:"Optional crop region height in physical pixels"`
	PreferDXGI   bool   `json:"prefer_dxgi,omitempty" jsonschema:"Prefer GPU-accelerated DXGI Desktop Duplication capture"`
}

type ocrClickOutput struct {
	MatchedText string           `json:"matched_text"`
	Action      string           `json:"action"`
	Word        platform.OCRWord `json:"word"`
	Engine      string           `json:"engine"`
	Status      string           `json:"status"`
}

func registerOCRClick(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "ocr_click",
		Title:       "Click Visible Text via Native OCR",
		Description: "Locate a visible word or multi-word phrase on screen using zero-dependency native Windows WinRT OCR and click it directly — ideal for games, Canvas/OpenGL apps, Blender, remote desktops, or custom UIs without UI Automation trees.",
		InputSchema: tools.InputSchemaWithEnums[ocrClickInput](map[string][]any{
			"action": {"click", "double_click", "right_click", "move"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in ocrClickInput) (ocrClickOutput, error) {
		query := strings.TrimSpace(in.Text)
		if query == "" {
			return ocrClickOutput{}, errors.New("text is required")
		}
		act := strings.ToLower(strings.TrimSpace(in.Action))
		if act == "" {
			act = "click"
		}
		switch act {
		case "click", "double_click", "right_click", "move":
		default:
			return ocrClickOutput{}, fmt.Errorf("unsupported ocr_click action %q (use click, double_click, right_click, or move)", in.Action)
		}

		displayIdx := -2
		if in.DisplayIndex != nil {
			displayIdx = *in.DisplayIndex
		}
		capRes, err := deps.Platform.CaptureScreen(ctx, platform.ScreenCaptureOptions{
			DisplayIndex: displayIdx,
			WindowHandle: in.WindowHandle,
			RegionX:      in.RegionX,
			RegionY:      in.RegionY,
			RegionW:      in.RegionW,
			RegionH:      in.RegionH,
			MaxWidth:     1920, // keep high text legibility for OCR
			Quality:      85,
			PreferDXGI:   in.PreferDXGI,
		})
		if err != nil {
			return ocrClickOutput{}, err
		}
		state.set(capRes)

		ocrRes, err := deps.Platform.RecognizeOCR(ctx, capRes.JPEG, capRes.OriginX, capRes.OriginY, capRes.ScaleX, capRes.ScaleY)
		if err != nil {
			return ocrClickOutput{}, err
		}

		match, ok := matchOCRPhrase(ocrRes.Words, query, in.Occurrence)
		if !ok {
			return ocrClickOutput{}, fmt.Errorf("OCR text %q not found on screen (engine=%s, %d words recognized)", query, ocrRes.Engine, len(ocrRes.Words))
		}

		if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
			Action: act,
			X:      match.CenterX,
			Y:      match.CenterY,
		}); err != nil {
			return ocrClickOutput{}, err
		}

		return ocrClickOutput{
			MatchedText: match.Text,
			Action:      act,
			Word:        match,
			Engine:      ocrRes.Engine,
			Status:      "ok",
		}, nil
	})
}

// matchOCRPhrase matches a single word or multi-word phrase across line-grouped OCR words
// and returns the combined bounding box in physical coordinates.
func matchOCRPhrase(words []platform.OCRWord, query string, occurrence int) (platform.OCRWord, bool) {
	if len(words) == 0 {
		return platform.OCRWord{}, false
	}
	if occurrence <= 0 {
		occurrence = 1
	}
	tokens := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(tokens) == 0 {
		return platform.OCRWord{}, false
	}

	var exactMatches []platform.OCRWord
	var partialMatches []platform.OCRWord

	if len(tokens) == 1 {
		target := tokens[0]
		for _, w := range words {
			low := strings.ToLower(strings.TrimSpace(w.Text))
			stripped := strings.Trim(low, ".,:;!?\"'()[]{}")
			if low == target || stripped == target {
				exactMatches = append(exactMatches, w)
			} else if strings.Contains(low, target) {
				partialMatches = append(partialMatches, w)
			}
		}
	} else {
		// Multi-word sliding window within the same OCR line.
		n := len(tokens)
		for i := 0; i+n <= len(words); i++ {
			line := words[i].Line
			exact := true
			partial := true
			minX, minY := words[i].X, words[i].Y
			maxX, maxY := words[i].X+words[i].Width, words[i].Y+words[i].Height
			parts := make([]string, 0, n)
			for j := 0; j < n; j++ {
				w := words[i+j]
				if w.Line != line {
					exact = false
					partial = false
					break
				}
				low := strings.ToLower(strings.TrimSpace(w.Text))
				stripped := strings.Trim(low, ".,:;!?\"'()[]{}")
				if low != tokens[j] && stripped != tokens[j] {
					exact = false
				}
				if !strings.Contains(low, tokens[j]) {
					partial = false
					break
				}
				if w.X < minX {
					minX = w.X
				}
				if w.Y < minY {
					minY = w.Y
				}
				if w.X+w.Width > maxX {
					maxX = w.X + w.Width
				}
				if w.Y+w.Height > maxY {
					maxY = w.Y + w.Height
				}
				parts = append(parts, w.Text)
			}
			if !partial {
				continue
			}
			combined := platform.OCRWord{
				Text:    strings.Join(parts, " "),
				Line:    line,
				X:       minX,
				Y:       minY,
				Width:   maxX - minX,
				Height:  maxY - minY,
				CenterX: minX + (maxX-minX)/2,
				CenterY: minY + (maxY-minY)/2,
			}
			if exact {
				exactMatches = append(exactMatches, combined)
			} else {
				partialMatches = append(partialMatches, combined)
			}
		}
	}

	candidates := exactMatches
	if len(candidates) == 0 {
		candidates = partialMatches
	}
	if len(candidates) == 0 {
		return platform.OCRWord{}, false
	}
	idx := occurrence - 1
	if idx >= len(candidates) {
		idx = len(candidates) - 1
	}
	return candidates[idx], true
}

type waitForInput struct {
	Condition     string  `json:"condition" jsonschema:"Wait condition: ui_element, window, ocr_text, screen_change, or screen_settle"`
	Name          string  `json:"name,omitempty" jsonschema:"Element name/automation_id (for ui_element)"`
	ControlType   string  `json:"control_type,omitempty" jsonschema:"Optional control type filter (for ui_element)"`
	TitleContains string  `json:"title_contains,omitempty" jsonschema:"Window title or process substring (for window)"`
	Text          string  `json:"text,omitempty" jsonschema:"Text phrase to wait for via WinRT OCR (for ocr_text)"`
	Disappear     bool    `json:"disappear,omitempty" jsonschema:"If true, wait until the target ui_element, window, or ocr_text disappears instead of appearing"`
	WindowHandle  uint64  `json:"window_handle,omitempty" jsonschema:"Optional target window handle"`
	DisplayIndex  *int    `json:"display_index,omitempty" jsonschema:"Monitor index for ocr_text/screen_change/screen_settle (default -2 = active monitor)"`
	RegionX       int     `json:"region_x,omitempty" jsonschema:"Optional region X in physical pixels"`
	RegionY       int     `json:"region_y,omitempty" jsonschema:"Optional region Y in physical pixels"`
	RegionW       int     `json:"region_w,omitempty" jsonschema:"Optional region width in physical pixels"`
	RegionH       int     `json:"region_h,omitempty" jsonschema:"Optional region height in physical pixels"`
	Threshold     float64 `json:"threshold,omitempty" jsonschema:"Normalized pixel change threshold 0.001-1.0 for screen_change/screen_settle (default 0.015)"`
	StableMs      int     `json:"stable_ms,omitempty" jsonschema:"Consecutive quiet duration in ms required for screen_settle (default 450, max 5000)"`
	TimeoutMs     int     `json:"timeout_ms,omitempty" jsonschema:"Maximum wait duration in ms (default 10000, max 60000)"`
	PollMs        int     `json:"poll_ms,omitempty" jsonschema:"Polling interval in ms (default 150, min 50, max 2000)"`
}

type waitForOutput struct {
	Condition string               `json:"condition"`
	Matched   bool                 `json:"matched"`
	ElapsedMs int64                `json:"elapsed_ms"`
	DiffScore float64              `json:"diff_score,omitempty"`
	Element   *platform.UIElement  `json:"element,omitempty"`
	Window    *platform.WindowInfo `json:"window,omitempty"`
	OCRWord   *platform.OCRWord    `json:"ocr_word,omitempty"`
}

func registerWaitFor(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "wait_for",
		Title:       "Wait for UI, Window, OCR, or Screen Condition",
		Description: "Event-driven smart waiting that replaces brittle sleeps: wait for a UI element (appear/disappear), a window (open/close), OCR text (appear/disappear), a screen pixel change, or for screen animations/page loads to settle.",
		InputSchema: tools.InputSchemaWithEnums[waitForInput](map[string][]any{
			"condition": {"ui_element", "window", "ocr_text", "screen_change", "screen_settle"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in waitForInput) (waitForOutput, error) {
		cond := strings.ToLower(strings.TrimSpace(in.Condition))
		timeoutMs := in.TimeoutMs
		if timeoutMs <= 0 {
			timeoutMs = 10000
		}
		if timeoutMs > 60000 {
			timeoutMs = 60000
		}
		pollMs := in.PollMs
		if pollMs <= 0 {
			pollMs = 150
		}
		if pollMs < 50 {
			pollMs = 50
		}
		if pollMs > 2000 {
			pollMs = 2000
		}
		threshold := in.Threshold
		if threshold <= 0 {
			threshold = 0.015
		}
		stableMs := in.StableMs
		if stableMs <= 0 {
			stableMs = 450
		}
		if stableMs > 5000 {
			stableMs = 5000
		}

		displayIdx := -2
		if in.DisplayIndex != nil {
			displayIdx = *in.DisplayIndex
		}

		start := time.Now()
		deadline := start.Add(time.Duration(timeoutMs) * time.Millisecond)
		waitCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()

		sleepPoll := func() error {
			t := time.NewTimer(time.Duration(pollMs) * time.Millisecond)
			defer t.Stop()
			select {
			case <-t.C:
				return nil
			case <-waitCtx.Done():
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return fmt.Errorf("timed out after %dms waiting for %s", timeoutMs, cond)
			}
		}

		switch cond {
		case "ui_element":
			targetName := strings.TrimSpace(in.Name)
			if targetName == "" {
				targetName = strings.TrimSpace(in.Text)
			}
			if targetName == "" {
				return waitForOutput{}, errors.New("name is required for condition=ui_element")
			}
			for {
				el, err := findUIElementFresh(waitCtx, deps.Platform, in.WindowHandle, targetName, in.ControlType)
				if in.Disappear {
					if err != nil {
						if ctx.Err() != nil {
							return waitForOutput{}, ctx.Err()
						}
						return waitForOutput{Condition: cond, Matched: true, ElapsedMs: time.Since(start).Milliseconds()}, nil
					}
				} else if err == nil {
					return waitForOutput{Condition: cond, Matched: true, ElapsedMs: time.Since(start).Milliseconds(), Element: &el}, nil
				}
				if err := sleepPoll(); err != nil {
					return waitForOutput{}, err
				}
			}

		case "window":
			titleQ := strings.TrimSpace(in.TitleContains)
			if titleQ == "" {
				titleQ = strings.TrimSpace(in.Text)
			}
			if titleQ == "" {
				titleQ = strings.TrimSpace(in.Name)
			}
			if titleQ == "" {
				return waitForOutput{}, errors.New("title_contains is required for condition=window")
			}
			for {
				wins, err := deps.Platform.ListWindows(waitCtx, titleQ)
				if err != nil && ctx.Err() != nil {
					return waitForOutput{}, ctx.Err()
				}
				if in.Disappear {
					if err == nil && len(wins) == 0 {
						return waitForOutput{Condition: cond, Matched: true, ElapsedMs: time.Since(start).Milliseconds()}, nil
					}
				} else if err == nil && len(wins) > 0 {
					w := wins[0]
					return waitForOutput{Condition: cond, Matched: true, ElapsedMs: time.Since(start).Milliseconds(), Window: &w}, nil
				}
				if err := sleepPoll(); err != nil {
					return waitForOutput{}, err
				}
			}

		case "ocr_text":
			if strings.TrimSpace(in.Text) == "" {
				return waitForOutput{}, errors.New("text is required for condition=ocr_text")
			}
			for {
				capRes, err := deps.Platform.CaptureScreen(waitCtx, platform.ScreenCaptureOptions{
					DisplayIndex: displayIdx,
					WindowHandle: in.WindowHandle,
					RegionX:      in.RegionX,
					RegionY:      in.RegionY,
					RegionW:      in.RegionW,
					RegionH:      in.RegionH,
					MaxWidth:     1600,
					Quality:      80,
				})
				if err == nil {
					ocrRes, oErr := deps.Platform.RecognizeOCR(waitCtx, capRes.JPEG, capRes.OriginX, capRes.OriginY, capRes.ScaleX, capRes.ScaleY)
					if oErr == nil {
						word, found := matchOCRPhrase(ocrRes.Words, in.Text, 1)
						if in.Disappear {
							if !found {
								return waitForOutput{Condition: cond, Matched: true, ElapsedMs: time.Since(start).Milliseconds()}, nil
							}
						} else if found {
							state.set(capRes)
							return waitForOutput{Condition: cond, Matched: true, ElapsedMs: time.Since(start).Milliseconds(), OCRWord: &word}, nil
						}
					}
				}
				if err := sleepPoll(); err != nil {
					return waitForOutput{}, err
				}
			}

		case "screen_change", "screen_settle":
			capOpts := platform.ScreenCaptureOptions{
				DisplayIndex: displayIdx,
				WindowHandle: in.WindowHandle,
				RegionX:      in.RegionX,
				RegionY:      in.RegionY,
				RegionW:      in.RegionW,
				RegionH:      in.RegionH,
				MaxWidth:     640, // fast low-res capture for pixel diffing
				Quality:      50,
			}
			prev, err := deps.Platform.CaptureScreen(waitCtx, capOpts)
			if err != nil {
				return waitForOutput{}, err
			}
			stableSince := time.Now()
			for {
				if err := sleepPoll(); err != nil {
					return waitForOutput{}, err
				}
				cur, err := deps.Platform.CaptureScreen(waitCtx, capOpts)
				if err != nil {
					if ctx.Err() != nil {
						return waitForOutput{}, ctx.Err()
					}
					continue
				}
				diff := frameThumbDiff(prev.GrayThumb, cur.GrayThumb)
				if cond == "screen_change" {
					if diff >= threshold {
						return waitForOutput{
							Condition: cond,
							Matched:   true,
							ElapsedMs: time.Since(start).Milliseconds(),
							DiffScore: diff,
						}, nil
					}
				} else {
					if diff >= threshold {
						stableSince = time.Now()
					} else if time.Since(stableSince) >= time.Duration(stableMs)*time.Millisecond {
						return waitForOutput{
							Condition: cond,
							Matched:   true,
							ElapsedMs: time.Since(start).Milliseconds(),
							DiffScore: diff,
						}, nil
					}
					prev = cur
				}
			}

		default:
			return waitForOutput{}, fmt.Errorf("unsupported wait_for condition %q (use ui_element, window, ocr_text, screen_change, or screen_settle)", in.Condition)
		}
	})
}

// frameThumbDiff computes the fraction of pixels in two 64x36 luma thumbnails whose
// intensity differs by more than 10 levels (robust against minor JPEG/subpixel noise).
func frameThumbDiff(a, b []byte) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 1.0
	}
	changed := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		if d > 10 {
			changed++
		}
	}
	return float64(changed) / float64(len(a))
}

func registerCursorInfo(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "cursor_info",
		Title:       "Get Cursor & Caret Position",
		Description: "Return the current physical mouse cursor (x, y) coordinates, focused window handle, and active text input caret position/bounds when exposed by the active app.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, _ emptyInput) (*platform.CursorInfo, error) {
		return deps.Platform.CursorInfo(ctx)
	})
}
