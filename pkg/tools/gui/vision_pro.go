package gui

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"math"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

const (
	maxTemplateImageBytes = 10 * 1024 * 1024 // 10 MiB raw file/decoded image cap
	maxTemplateImageDim   = 4096             // max width/height in pixels to guard against decompression bombs
)

// TemplateMatch describes the best located match of a reference icon/image on screen.
type TemplateMatch struct {
	X          int     `json:"x"`
	Y          int     `json:"y"`
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	CenterX    int     `json:"center_x"`
	CenterY    int     `json:"center_y"`
	Confidence float64 `json:"confidence"`
}

type imageClickInput struct {
	TemplatePath   string  `json:"template_path,omitempty" jsonschema:"Path to a local PNG/JPEG reference icon or image to find on screen"`
	TemplateBase64 string  `json:"template_base64,omitempty" jsonschema:"Base64-encoded PNG/JPEG reference image (alternative to template_path)"`
	Action         string  `json:"action,omitempty" jsonschema:"Action: click (default), double_click, right_click, move, or locate_only"`
	MinConfidence  float64 `json:"min_confidence,omitempty" jsonschema:"Minimum match confidence 0.5-1.0 (default 0.85)"`
	DisplayIndex   *int    `json:"display_index,omitempty" jsonschema:"Monitor index (default -2 = active window's monitor; 0 = primary; -1 = all monitors)"`
	WindowHandle   uint64  `json:"window_handle,omitempty" jsonschema:"Optional window handle to search inside"`
	RegionX        int     `json:"region_x,omitempty" jsonschema:"Optional crop region X in physical pixels"`
	RegionY        int     `json:"region_y,omitempty" jsonschema:"Optional crop region Y in physical pixels"`
	RegionW        int     `json:"region_w,omitempty" jsonschema:"Optional crop region width in physical pixels"`
	RegionH        int     `json:"region_h,omitempty" jsonschema:"Optional crop region height in physical pixels"`
	PreferDXGI     bool    `json:"prefer_dxgi,omitempty" jsonschema:"Prefer GPU-accelerated DXGI capture on Windows"`
}

type imageClickOutput struct {
	Action string        `json:"action"`
	Match  TemplateMatch `json:"match"`
	Status string        `json:"status"`
}

func registerImageClick(srv *mcp.Server, deps tools.Dependencies, state *captureState) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "image_click",
		Title:       "Find & Click Icon by Reference Image",
		Description: "Locate an unlabeled icon, toolbar button, or UI graphic anywhere on screen using fast coarse-to-fine template matching on a reference PNG/JPEG image, and click or locate it. Use action=locate_only to find coordinates without clicking.",
		InputSchema: tools.InputSchemaWithEnums[imageClickInput](map[string][]any{
			"action": {"click", "double_click", "right_click", "move", "locate_only"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in imageClickInput) (imageClickOutput, error) {
		act := strings.ToLower(strings.TrimSpace(in.Action))
		if act == "" {
			act = "click"
		}
		switch act {
		case "click", "double_click", "right_click", "move", "locate_only":
		default:
			return imageClickOutput{}, fmt.Errorf("unsupported image_click action %q", in.Action)
		}

		minConf := in.MinConfidence
		if minConf <= 0 {
			minConf = 0.80
		}
		if minConf > 1.0 {
			minConf = 1.0
		}

		var tplBytes []byte
		var err error
		if p := strings.TrimSpace(in.TemplatePath); p != "" {
			if err := deps.Policy.CheckPath(p, false); err != nil {
				return imageClickOutput{}, err
			}
			st, statErr := os.Stat(p)
			if statErr != nil {
				return imageClickOutput{}, fmt.Errorf("stat template image %q: %w", p, statErr)
			}
			if st.Size() > maxTemplateImageBytes {
				return imageClickOutput{}, fmt.Errorf("template image %q exceeds maximum size of %d MB", p, maxTemplateImageBytes/(1024*1024))
			}
			tplBytes, err = os.ReadFile(p)
			if err != nil {
				return imageClickOutput{}, fmt.Errorf("read template image %q: %w", p, err)
			}
		} else if b64 := strings.TrimSpace(in.TemplateBase64); b64 != "" {
			if idx := strings.Index(b64, ","); idx >= 0 && strings.HasPrefix(b64[:idx], "data:") {
				b64 = b64[idx+1:]
			}
			if len(b64) > (maxTemplateImageBytes*4/3)+16 {
				return imageClickOutput{}, fmt.Errorf("template_base64 exceeds maximum size of %d MB", maxTemplateImageBytes/(1024*1024))
			}
			tplBytes, err = base64.StdEncoding.DecodeString(b64)
			if err != nil {
				return imageClickOutput{}, fmt.Errorf("decode template_base64: %w", err)
			}
			if len(tplBytes) > maxTemplateImageBytes {
				return imageClickOutput{}, fmt.Errorf("template image exceeds maximum size of %d MB", maxTemplateImageBytes/(1024*1024))
			}
		} else {
			return imageClickOutput{}, errors.New("either template_path or template_base64 is required")
		}

		cfg, _, err := image.DecodeConfig(bytes.NewReader(tplBytes))
		if err != nil {
			return imageClickOutput{}, fmt.Errorf("decode template image header: %w", err)
		}
		if cfg.Width < 4 || cfg.Height < 4 {
			return imageClickOutput{}, errors.New("template image must be at least 4x4 pixels")
		}
		if cfg.Width > maxTemplateImageDim || cfg.Height > maxTemplateImageDim {
			return imageClickOutput{}, fmt.Errorf("template image (%dx%d) exceeds maximum dimensions of %dx%d", cfg.Width, cfg.Height, maxTemplateImageDim, maxTemplateImageDim)
		}
		tplImg, _, err := image.Decode(bytes.NewReader(tplBytes))
		if err != nil {
			return imageClickOutput{}, fmt.Errorf("decode template image: %w", err)
		}
		tplRGBA := toRGBA(tplImg)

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
			MaxWidth:     3840, // keep 1:1 physical resolution for exact template matching
			Quality:      92,
			PreferDXGI:   in.PreferDXGI,
		})
		if err != nil {
			return imageClickOutput{}, err
		}
		state.set(capRes)

		screenImg, err := jpeg.Decode(bytes.NewReader(capRes.JPEG))
		if err != nil {
			return imageClickOutput{}, fmt.Errorf("decode screen capture: %w", err)
		}
		screenRGBA := toRGBA(screenImg)

		match, err := findTemplateInRGBA(screenRGBA, tplRGBA, capRes.OriginX, capRes.OriginY, capRes.ScaleX, capRes.ScaleY)
		if err != nil {
			return imageClickOutput{}, err
		}
		if match.Confidence < minConf {
			return imageClickOutput{}, fmt.Errorf("template not found with confidence >= %.2f (best match %.3f at %d,%d)", minConf, match.Confidence, match.CenterX, match.CenterY)
		}

		if act != "locate_only" {
			if err := deps.Platform.MouseAction(ctx, platform.MouseActionRequest{
				Action: act,
				X:      match.CenterX,
				Y:      match.CenterY,
			}); err != nil {
				return imageClickOutput{}, err
			}
		}

		return imageClickOutput{
			Action: act,
			Match:  match,
			Status: "ok",
		}, nil
	})
}

func toRGBA(src image.Image) *image.RGBA {
	if rgba, ok := src.(*image.RGBA); ok && rgba.Bounds().Min == (image.Point{}) {
		return rgba
	}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(dst, dst.Bounds(), src, b.Min, draw.Src)
	return dst
}

// findTemplateInRGBA performs a fast two-stage coarse-to-fine template match using
// RGB Mean Absolute Difference (converted to [0, 1] confidence).
func findTemplateInRGBA(haystack, needle *image.RGBA, originX, originY int, scaleX, scaleY float64) (TemplateMatch, error) {
	hw, hh := haystack.Bounds().Dx(), haystack.Bounds().Dy()
	nw, nh := needle.Bounds().Dx(), needle.Bounds().Dy()
	if nw > hw || nh > hh {
		return TemplateMatch{}, fmt.Errorf("template (%dx%d) is larger than captured screen (%dx%d)", nw, nh, hw, hh)
	}
	if scaleX <= 0 {
		scaleX = 1.0
	}
	if scaleY <= 0 {
		scaleY = 1.0
	}

	// Build sparse sample points inside the template for fast Stage-1 coarse search.
	sampleStride := 2
	if nw*nh > 2500 {
		sampleStride = 4
	}
	type samplePt struct {
		dx, dy  int
		r, g, b int
	}
	var samples []samplePt
	for ty := 0; ty < nh; ty += sampleStride {
		row := needle.Pix[ty*needle.Stride:]
		for tx := 0; tx < nw; tx += sampleStride {
			off := tx * 4
			if row[off+3] < 128 {
				continue // skip transparent pixels in PNG templates
			}
			samples = append(samples, samplePt{
				dx: tx, dy: ty,
				r: int(row[off]), g: int(row[off+1]), b: int(row[off+2]),
			})
		}
	}
	if len(samples) == 0 {
		return TemplateMatch{}, errors.New("template image has no opaque pixels")
	}

	searchStep := 2
	if hw*hh > 900*600 && nw >= 12 && nh >= 12 {
		searchStep = 3
	}

	// Track top-K coarse candidates to refine at 1-pixel accuracy.
	type cand struct {
		x, y int
		sad  int64
	}
	const topK = 6
	bestCands := make([]cand, 0, topK)
	worstBest := int64(math.MaxInt64)

	maxX := hw - nw
	maxY := hh - nh
	hPix := haystack.Pix
	hStride := haystack.Stride

	for y := 0; y <= maxY; y += searchStep {
		for x := 0; x <= maxX; x += searchStep {
			var sad int64
			aborted := false
			for _, s := range samples {
				off := (y+s.dy)*hStride + (x+s.dx)*4
				dr := int(hPix[off]) - s.r
				if dr < 0 {
					dr = -dr
				}
				dg := int(hPix[off+1]) - s.g
				if dg < 0 {
					dg = -dg
				}
				db := int(hPix[off+2]) - s.b
				if db < 0 {
					db = -db
				}
				sad += int64(dr + dg + db)
				if len(bestCands) == topK && sad >= worstBest {
					aborted = true
					break
				}
			}
			if aborted {
				continue
			}
			if len(bestCands) < topK {
				bestCands = append(bestCands, cand{x: x, y: y, sad: sad})
			} else {
				// Replace worst candidate.
				wIdx := 0
				for i := 1; i < len(bestCands); i++ {
					if bestCands[i].sad > bestCands[wIdx].sad {
						wIdx = i
					}
				}
				bestCands[wIdx] = cand{x: x, y: y, sad: sad}
			}
			if len(bestCands) == topK {
				wVal := bestCands[0].sad
				for i := 1; i < len(bestCands); i++ {
					if bestCands[i].sad > wVal {
						wVal = bestCands[i].sad
					}
				}
				worstBest = wVal
			}
		}
	}

	// Stage 2: Full-resolution 1-pixel refinement around each coarse candidate.
	bestX, bestY := 0, 0
	bestConf := -1.0
	evalFull := func(cx, cy int) float64 {
		var sad int64
		var count int64
		for ty := 0; ty < nh; ty++ {
			nRow := needle.Pix[ty*needle.Stride:]
			hRow := hPix[(cy+ty)*hStride:]
			for tx := 0; tx < nw; tx++ {
				no := tx * 4
				if nRow[no+3] < 128 {
					continue
				}
				ho := (cx + tx) * 4
				dr := int(hRow[ho]) - int(nRow[no])
				if dr < 0 {
					dr = -dr
				}
				dg := int(hRow[ho+1]) - int(nRow[no+1])
				if dg < 0 {
					dg = -dg
				}
				db := int(hRow[ho+2]) - int(nRow[no+2])
				if db < 0 {
					db = -db
				}
				sad += int64(dr + dg + db)
				count++
			}
		}
		if count == 0 {
			return 0
		}
		meanDiff := float64(sad) / float64(count*3*255)
		conf := 1.0 - meanDiff
		if conf < 0 {
			conf = 0
		}
		return conf
	}

	visited := make(map[int]struct{}, topK*25)
	for _, c := range bestCands {
		for dy := -searchStep; dy <= searchStep; dy++ {
			ry := c.y + dy
			if ry < 0 || ry > maxY {
				continue
			}
			for dx := -searchStep; dx <= searchStep; dx++ {
				rx := c.x + dx
				if rx < 0 || rx > maxX {
					continue
				}
				key := ry*hw + rx
				if _, seen := visited[key]; seen {
					continue
				}
				visited[key] = struct{}{}
				conf := evalFull(rx, ry)
				if conf > bestConf {
					bestConf = conf
					bestX, bestY = rx, ry
				}
			}
		}
	}

	px := originX + int(math.Round(float64(bestX)*scaleX))
	py := originY + int(math.Round(float64(bestY)*scaleY))
	pw := int(math.Round(float64(nw) * scaleX))
	ph := int(math.Round(float64(nh) * scaleY))
	if pw < 1 {
		pw = 1
	}
	if ph < 1 {
		ph = 1
	}
	return TemplateMatch{
		X:          px,
		Y:          py,
		Width:      pw,
		Height:     ph,
		CenterX:    px + pw/2,
		CenterY:    py + ph/2,
		Confidence: math.Round(bestConf*10000) / 10000,
	}, nil
}

// computeDiffCrop compares two 64x36 grayscale thumbnails and returns the tight image-space
// rectangle covering all changed cells (with 1-cell padding) plus the fraction of changed cells.
func computeDiffCrop(prevThumb, curThumb []byte, imgW, imgH int) (rect image.Rectangle, changedFrac float64, ok bool) {
	const (
		tw = 64
		th = 36
	)
	if len(prevThumb) != tw*th || len(curThumb) != tw*th || imgW <= 0 || imgH <= 0 {
		return image.Rectangle{}, 0, false
	}
	minX, minY := tw, th
	maxX, maxY := -1, -1
	changed := 0
	for y := 0; y < th; y++ {
		for x := 0; x < tw; x++ {
			i := y*tw + x
			d := int(curThumb[i]) - int(prevThumb[i])
			if d < 0 {
				d = -d
			}
			if d > 12 {
				changed++
				if x < minX {
					minX = x
				}
				if y < minY {
					minY = y
				}
				if x > maxX {
					maxX = x
				}
				if y > maxY {
					maxY = y
				}
			}
		}
	}
	if changed == 0 {
		return image.Rectangle{}, 0, true
	}
	changedFrac = float64(changed) / float64(tw*th)

	// Expand by 1 cell in each direction for clean visual context around edges.
	minX = max(minX-1, 0)
	minY = max(minY-1, 0)
	maxX = min(maxX+1, tw-1)
	maxY = min(maxY+1, th-1)

	x0 := minX * imgW / tw
	y0 := minY * imgH / th
	x1 := (maxX + 1) * imgW / tw
	y1 := (maxY + 1) * imgH / th
	x1 = min(max(x1, x0+1), imgW)
	y1 = min(max(y1, y0+1), imgH)
	return image.Rect(x0, y0, x1, y1), changedFrac, true
}

// cropJPEGSubRegion crops res.JPEG to imgRect and updates res's coordinate metadata so
// coord_space=screenshot clicks continue mapping 1:1 to exact desktop coordinates.
func cropJPEGSubRegion(res *platform.ScreenCaptureResult, imgRect image.Rectangle, quality int) error {
	src, err := jpeg.Decode(bytes.NewReader(res.JPEG))
	if err != nil {
		return err
	}
	b := src.Bounds()
	imgRect = imgRect.Intersect(image.Rect(0, 0, b.Dx(), b.Dy()))
	if imgRect.Dx() < 8 || imgRect.Dy() < 8 {
		return errors.New("diff crop too small")
	}
	cropped := image.NewRGBA(image.Rect(0, 0, imgRect.Dx(), imgRect.Dy()))
	draw.Draw(cropped, cropped.Bounds(), src, b.Min.Add(imgRect.Min), draw.Src)

	if quality <= 0 {
		quality = 80
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, cropped, &jpeg.Options{Quality: quality}); err != nil {
		return err
	}

	scaleX := res.ScaleX
	scaleY := res.ScaleY
	if scaleX <= 0 {
		scaleX = 1.0
	}
	if scaleY <= 0 {
		scaleY = 1.0
	}
	res.JPEG = buf.Bytes()
	res.OriginX = res.OriginX + int(math.Round(float64(imgRect.Min.X)*scaleX))
	res.OriginY = res.OriginY + int(math.Round(float64(imgRect.Min.Y)*scaleY))
	res.ImageWidth = imgRect.Dx()
	res.ImageHeight = imgRect.Dy()
	res.SourceWidth = int(math.Round(float64(imgRect.Dx()) * scaleX))
	res.SourceHeight = int(math.Round(float64(imgRect.Dy()) * scaleY))
	return nil
}
