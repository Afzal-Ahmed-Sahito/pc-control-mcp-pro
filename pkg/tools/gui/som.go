package gui

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"math"
	"strconv"
	"strings"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
)

// SetOfMark describes a single numbered interactive target overlaid on an annotated screenshot.
type SetOfMark struct {
	MarkID       int      `json:"mark_id"`
	Source       string   `json:"source"` // "uia" or "ocr"
	Name         string   `json:"name,omitempty"`
	ControlType  string   `json:"control_type,omitempty"`
	AutomationID string   `json:"automation_id,omitempty"`
	Value        string   `json:"value,omitempty"`
	ToggleState  string   `json:"toggle_state,omitempty"`
	Focused      bool     `json:"focused,omitempty"`
	Patterns     []string `json:"patterns,omitempty"`
	X            int      `json:"x"`
	Y            int      `json:"y"`
	Width        int      `json:"width"`
	Height       int      `json:"height"`
	CenterX      int      `json:"center_x"`
	CenterY      int      `json:"center_y"`
	Enabled      bool     `json:"enabled"`
}

// 5x7 crisp bitmap font for digits 0-9 (zero external font dependencies).
var digitFont5x7 = [10][7]uint8{
	{0b01110, 0b10001, 0b10011, 0b10101, 0b11001, 0b10001, 0b01110}, // 0
	{0b00100, 0b01100, 0b00100, 0b00100, 0b00100, 0b00100, 0b01110}, // 1
	{0b01110, 0b10001, 0b00001, 0b00110, 0b01000, 0b10000, 0b11111}, // 2
	{0b01110, 0b10001, 0b00001, 0b00110, 0b00001, 0b10001, 0b01110}, // 3
	{0b00010, 0b00110, 0b01010, 0b10010, 0b11111, 0b00010, 0b00010}, // 4
	{0b11111, 0b10000, 0b11110, 0b00001, 0b00001, 0b10001, 0b01110}, // 5
	{0b00110, 0b01000, 0b10000, 0b11110, 0b10001, 0b10001, 0b01110}, // 6
	{0b11111, 0b00001, 0b00010, 0b00100, 0b01000, 0b01000, 0b01000}, // 7
	{0b01110, 0b10001, 0b10001, 0b01110, 0b10001, 0b10001, 0b01110}, // 8
	{0b01110, 0b10001, 0b10001, 0b01111, 0b00001, 0b00010, 0b01100}, // 9
}

func markColorFor(controlType, source string) color.RGBA {
	if source == "ocr" {
		return color.RGBA{R: 225, G: 29, B: 72, A: 255} // rose
	}
	switch strings.ToLower(controlType) {
	case "edit", "document":
		return color.RGBA{R: 16, G: 185, B: 129, A: 255} // emerald
	case "tabitem", "menuitem":
		return color.RGBA{R: 245, G: 158, B: 11, A: 255} // amber
	case "checkbox", "radiobutton", "combobox", "slider":
		return color.RGBA{R: 139, G: 92, B: 246, A: 255} // purple
	default:
		return color.RGBA{R: 29, G: 107, B: 243, A: 255} // cobalt blue
	}
}

// buildSetOfMarks combines UIA elements and/or OCR words within the captured screen bounds
// into a deduplicated, 1-indexed list of interactive targets.
func buildSetOfMarks(res *platform.ScreenCaptureResult, uiaElems []platform.UIElement, ocrWords []platform.OCRWord, mode string, maxMarks int) []SetOfMark {
	if maxMarks <= 0 {
		maxMarks = 60
	}
	if maxMarks > 150 {
		maxMarks = 150
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "uia"
	}

	minX := res.OriginX
	minY := res.OriginY
	maxX := res.OriginX + res.SourceWidth
	maxY := res.OriginY + res.SourceHeight

	marks := make([]SetOfMark, 0, min(maxMarks, len(uiaElems)+len(ocrWords)))
	nextID := 1

	inBounds := func(cx, cy, w, h int) bool {
		return cx >= minX && cx < maxX && cy >= minY && cy < maxY && w >= 4 && h >= 4
	}

	if mode == "uia" || mode == "hybrid" {
		for _, el := range uiaElems {
			if len(marks) >= maxMarks {
				break
			}
			if !inBounds(el.CenterX, el.CenterY, el.Width, el.Height) {
				continue
			}
			// Skip huge full-window containers that clutter visual grounding.
			if el.Width > res.SourceWidth*85/100 && el.Height > res.SourceHeight*85/100 {
				continue
			}
			marks = append(marks, SetOfMark{
				MarkID:       nextID,
				Source:       "uia",
				Name:         el.Name,
				ControlType:  el.ControlType,
				AutomationID: el.AutomationID,
				Value:        el.Value,
				ToggleState:  el.ToggleState,
				Focused:      el.Focused,
				Patterns:     el.Patterns,
				X:            el.X,
				Y:            el.Y,
				Width:        el.Width,
				Height:       el.Height,
				CenterX:      el.CenterX,
				CenterY:      el.CenterY,
				Enabled:      el.Enabled,
			})
			nextID++
		}
	}

	if (mode == "ocr" || mode == "hybrid") && len(ocrWords) > 0 {
		for _, w := range ocrWords {
			if len(marks) >= maxMarks {
				break
			}
			if !inBounds(w.CenterX, w.CenterY, w.Width, w.Height) {
				continue
			}
			if mode == "hybrid" && overlapsExistingMark(w.CenterX, w.CenterY, marks) {
				continue
			}
			marks = append(marks, SetOfMark{
				MarkID:      nextID,
				Source:      "ocr",
				Name:        w.Text,
				ControlType: "OCRText",
				X:           w.X,
				Y:           w.Y,
				Width:       w.Width,
				Height:      w.Height,
				CenterX:     w.CenterX,
				CenterY:     w.CenterY,
				Enabled:     true,
			})
			nextID++
		}
	}
	return marks
}

func overlapsExistingMark(cx, cy int, marks []SetOfMark) bool {
	for _, m := range marks {
		if cx >= m.X-4 && cx <= m.X+m.Width+4 && cy >= m.Y-4 && cy <= m.Y+m.Height+4 {
			return true
		}
	}
	return false
}

// annotateScreenshotJPEG decodes res.JPEG, renders crisp colored boxes and numbered
// Set-of-Mark badges for every mark in marks, and re-encodes as JPEG.
func annotateScreenshotJPEG(res *platform.ScreenCaptureResult, marks []SetOfMark, quality int) ([]byte, error) {
	if len(marks) == 0 || len(res.JPEG) == 0 {
		return res.JPEG, nil
	}
	src, err := jpeg.Decode(bytes.NewReader(res.JPEG))
	if err != nil {
		return nil, fmt.Errorf("decode screenshot for annotation: %w", err)
	}
	b := src.Bounds()
	canvas := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(canvas, canvas.Bounds(), src, b.Min, draw.Src)

	scaleX := res.ScaleX
	scaleY := res.ScaleY
	if scaleX <= 0 {
		scaleX = 1.0
	}
	if scaleY <= 0 {
		scaleY = 1.0
	}

	imgW, imgH := b.Dx(), b.Dy()
	// Draw boxes first, then badges on top so labels remain legible even in dense UIs.
	type mappedRect struct {
		x0, y0, x1, y1 int
		col            color.RGBA
		id             int
	}
	mapped := make([]mappedRect, 0, len(marks))
	for _, m := range marks {
		x0 := int(math.Round(float64(m.X-res.OriginX) / scaleX))
		y0 := int(math.Round(float64(m.Y-res.OriginY) / scaleY))
		x1 := int(math.Round(float64(m.X+m.Width-res.OriginX) / scaleX))
		y1 := int(math.Round(float64(m.Y+m.Height-res.OriginY) / scaleY))
		x0 = clampInt(x0, 0, imgW-1)
		y0 = clampInt(y0, 0, imgH-1)
		x1 = clampInt(x1, x0+1, imgW-1)
		y1 = clampInt(y1, y0+1, imgH-1)
		col := markColorFor(m.ControlType, m.Source)
		drawRectBorder(canvas, x0, y0, x1, y1, col, 2)
		mapped = append(mapped, mappedRect{x0: x0, y0: y0, x1: x1, y1: y1, col: col, id: m.MarkID})
	}

	for _, r := range mapped {
		drawNumberBadge(canvas, r.x0, r.y0, r.id, r.col)
	}

	if quality <= 0 {
		quality = 80
	}
	if quality > 95 {
		quality = 95
	}
	var out bytes.Buffer
	out.Grow(len(res.JPEG) + 16*1024)
	if err := jpeg.Encode(&out, canvas, &jpeg.Options{Quality: quality}); err != nil {
		return nil, fmt.Errorf("re-encode annotated screenshot: %w", err)
	}
	return out.Bytes(), nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func drawRectBorder(img *image.RGBA, x0, y0, x1, y1 int, col color.RGBA, thickness int) {
	b := img.Bounds()
	for t := 0; t < thickness; t++ {
		for x := x0; x <= x1; x++ {
			if y0+t >= b.Min.Y && y0+t < b.Max.Y && x >= b.Min.X && x < b.Max.X {
				img.SetRGBA(x, y0+t, col)
			}
			if y1-t >= b.Min.Y && y1-t < b.Max.Y && x >= b.Min.X && x < b.Max.X {
				img.SetRGBA(x, y1-t, col)
			}
		}
		for y := y0; y <= y1; y++ {
			if x0+t >= b.Min.X && x0+t < b.Max.X && y >= b.Min.Y && y < b.Max.Y {
				img.SetRGBA(x0+t, y, col)
			}
			if x1-t >= b.Min.X && x1-t < b.Max.X && y >= b.Min.Y && y < b.Max.Y {
				img.SetRGBA(x1-t, y, col)
			}
		}
	}
}

func drawNumberBadge(img *image.RGBA, x0, y0, num int, bg color.RGBA) {
	label := strconv.Itoa(num)
	const (
		charW = 5
		charH = 7
		gap   = 1
		padX  = 3
		padY  = 2
	)
	textW := len(label)*charW + (len(label)-1)*gap
	badgeW := textW + padX*2
	badgeH := charH + padY*2

	b := img.Bounds()
	bx := x0
	by := y0 - badgeH
	if by < b.Min.Y {
		by = y0
	}
	if bx+badgeW >= b.Max.X {
		bx = b.Max.X - badgeW - 1
	}
	if bx < b.Min.X {
		bx = b.Min.X
	}
	if by+badgeH >= b.Max.Y {
		by = b.Max.Y - badgeH - 1
	}

	// Dark outline + colored fill for maximum legibility on both dark and light themes.
	outline := color.RGBA{R: 15, G: 23, B: 42, A: 255}
	for dy := -1; dy <= badgeH; dy++ {
		for dx := -1; dx <= badgeW; dx++ {
			px, py := bx+dx, by+dy
			if px < b.Min.X || px >= b.Max.X || py < b.Min.Y || py >= b.Max.Y {
				continue
			}
			if dx == -1 || dy == -1 || dx == badgeW || dy == badgeH {
				img.SetRGBA(px, py, outline)
			} else {
				img.SetRGBA(px, py, bg)
			}
		}
	}

	white := color.RGBA{R: 255, G: 255, B: 255, A: 255}
	curX := bx + padX
	curY := by + padY
	for i := 0; i < len(label); i++ {
		d := label[i] - '0'
		if d <= 9 {
			glyph := digitFont5x7[d]
			for row := 0; row < charH; row++ {
				bits := glyph[row]
				for col := 0; col < charW; col++ {
					if (bits>>(charW-1-col))&1 != 0 {
						img.SetRGBA(curX+col, curY+row, white)
					}
				}
			}
		}
		curX += charW + gap
	}
}
