package platform

import (
	"math"
	"strconv"
	"strings"
)

// parseTesseractTSV parses `tesseract --psm 3 tsv` output into an OCRResult
// with word-level bounding boxes mapped from image space to physical desktop coordinates.
func parseTesseractTSV(tsv string, originX, originY int, scaleX, scaleY float64) *OCRResult {
	if scaleX <= 0 {
		scaleX = 1.0
	}
	if scaleY <= 0 {
		scaleY = 1.0
	}
	lines := strings.Split(strings.ReplaceAll(tsv, "\r\n", "\n"), "\n")
	var words []OCRWord
	var lineBuilder strings.Builder
	var allLines []string
	prevLineKey := ""

	for i, raw := range lines {
		if i == 0 || strings.TrimSpace(raw) == "" {
			continue
		}
		cols := strings.Split(raw, "\t")
		if len(cols) < 12 {
			continue
		}
		if strings.TrimSpace(cols[0]) != "5" { // level 5 = word
			continue
		}
		text := strings.TrimSpace(cols[11])
		if text == "" {
			continue
		}
		left, err1 := strconv.Atoi(strings.TrimSpace(cols[6]))
		top, err2 := strconv.Atoi(strings.TrimSpace(cols[7]))
		width, err3 := strconv.Atoi(strings.TrimSpace(cols[8]))
		height, err4 := strconv.Atoi(strings.TrimSpace(cols[9]))
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || width <= 0 || height <= 0 {
			continue
		}

		px := originX + int(math.Round(float64(left)*scaleX))
		py := originY + int(math.Round(float64(top)*scaleY))
		pw := int(math.Round(float64(width) * scaleX))
		ph := int(math.Round(float64(height) * scaleY))
		if pw < 1 {
			pw = 1
		}
		if ph < 1 {
			ph = 1
		}
		words = append(words, OCRWord{
			Text:    text,
			X:       px,
			Y:       py,
			Width:   pw,
			Height:  ph,
			CenterX: px + pw/2,
			CenterY: py + ph/2,
		})

		lineKey := cols[1] + ":" + cols[2] + ":" + cols[3] + ":" + cols[4]
		if prevLineKey != "" && lineKey != prevLineKey {
			if s := strings.TrimSpace(lineBuilder.String()); s != "" {
				allLines = append(allLines, s)
			}
			lineBuilder.Reset()
		}
		if lineBuilder.Len() > 0 {
			lineBuilder.WriteByte(' ')
		}
		lineBuilder.WriteString(text)
		prevLineKey = lineKey
	}
	if s := strings.TrimSpace(lineBuilder.String()); s != "" {
		allLines = append(allLines, s)
	}
	return &OCRResult{
		Text:   strings.Join(allLines, "\n"),
		Words:  words,
		Engine: "tesseract",
	}
}
