//go:build linux

package platform

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// RecognizeOCR runs Tesseract TSV OCR on Linux when the `tesseract` CLI is installed,
// returning full text plus exact word-level physical bounding boxes so ocr_click,
// wait_for(ocr_text), and hybrid Set-of-Mark work on Linux/X11 as well as Windows.
func (b *linuxBackend) RecognizeOCR(ctx context.Context, img []byte, originX, originY int, scaleX, scaleY float64) (*OCRResult, error) {
	if len(img) == 0 {
		return nil, errors.New("empty image for OCR")
	}
	bin, err := exec.LookPath("tesseract")
	if err != nil {
		return nil, errors.New("OCR on Linux requires tesseract in PATH (e.g. `sudo apt install tesseract-ocr`)")
	}
	cmdCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, bin, "stdin", "stdout", "--psm", "3", "tsv")
	cmd.Stdin = bytes.NewReader(img)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("tesseract OCR failed: %w: %s", err, msg)
		}
		return nil, fmt.Errorf("tesseract OCR failed: %w", err)
	}
	return parseTesseractTSV(stdout.String(), originX, originY, scaleX, scaleY), nil
}
