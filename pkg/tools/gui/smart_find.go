package gui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
)

type smartFindOptions struct {
	WindowHandle uint64
	Name         string
	ControlType  string
	NearText     string
	Occurrence   int
	ScrollToFind bool
	MaxScrolls   int
	BypassCache  bool
}

// findUIElementSmart locates a UI element using exact, prefix, substring, and fuzzy token/edit
// matching, with optional spatial anchoring (near_text), occurrence index, and auto-scroll-to-find.
func findUIElementSmart(ctx context.Context, plat platform.Platform, opts smartFindOptions) (platform.UIElement, error) {
	target := strings.ToLower(strings.TrimSpace(opts.Name))
	if target == "" {
		return platform.UIElement{}, errors.New("element name is required")
	}
	if opts.Occurrence <= 0 {
		opts.Occurrence = 1
	}
	maxScrolls := opts.MaxScrolls
	if maxScrolls <= 0 {
		maxScrolls = 5
	}
	if maxScrolls > 15 {
		maxScrolls = 15
	}

	attempts := 1
	if opts.ScrollToFind {
		attempts = maxScrolls + 1
	}

	var lastErr error
	var lastFound *platform.UIElement
	triedScrollIntoView := false
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return platform.UIElement{}, ctx.Err()
		}
		bypass := opts.BypassCache || attempt > 0
		el, err := findUIElementOnceSmart(ctx, plat, opts.WindowHandle, target, opts.ControlType, opts.NearText, opts.Occurrence, bypass)
		if err == nil {
			if !opts.ScrollToFind || isElementVisiblyHittable(ctx, plat, el) {
				return el, nil
			}
			cp := el
			lastFound = &cp
			// Element exists in the accessibility tree but is clipped/offscreen behind a scroll viewport.
			if !triedScrollIntoView {
				triedScrollIntoView = true
				if _, sErr := plat.UIAction(ctx, platform.UIActionRequest{
					WindowHandle: opts.WindowHandle,
					Name:         el.Name,
					ControlType:  el.ControlType,
					Action:       "scroll_into_view",
				}); sErr == nil {
					if refreshed, rErr := findUIElementOnceSmart(ctx, plat, opts.WindowHandle, target, opts.ControlType, opts.NearText, opts.Occurrence, true); rErr == nil {
						if isElementVisiblyHittable(ctx, plat, refreshed) {
							return refreshed, nil
						}
						cp2 := refreshed
						lastFound = &cp2
					}
				}
			}
			lastErr = fmt.Errorf("element %q found at (%d,%d) but is clipped/offscreen", el.Name, el.CenterX, el.CenterY)
		} else {
			lastErr = err
		}

		if attempt < attempts-1 {
			scrollX, scrollY := resolveScrollPoint(ctx, plat, opts.WindowHandle, lastFound)
			delta := -6
			if lastFound != nil && scrollY > 0 && lastFound.CenterY < scrollY-40 {
				delta = 6
			}
			if mErr := plat.MouseAction(ctx, platform.MouseActionRequest{
				Action: "scroll",
				X:      scrollX,
				Y:      scrollY,
				Delta:  delta,
			}); mErr != nil {
				return platform.UIElement{}, lastErr
			}
			t := time.NewTimer(180 * time.Millisecond)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				return platform.UIElement{}, ctx.Err()
			}
		}
	}
	if lastFound != nil {
		return *lastFound, nil
	}
	return platform.UIElement{}, lastErr
}

// isElementVisiblyHittable checks via ElementFromPoint whether clicking (el.CenterX, el.CenterY)
// actually hits el (or a child inside el's bounds) rather than a covering container or background.
func isElementVisiblyHittable(ctx context.Context, plat platform.Platform, el platform.UIElement) bool {
	if el.Width <= 0 || el.Height <= 0 {
		return false
	}
	hits, _, err := plat.InspectUI(ctx, platform.UIInspectOptions{
		PointX:      el.CenterX,
		PointY:      el.CenterY,
		HasPoint:    true,
		BypassCache: true,
	})
	if err != nil || len(hits) == 0 {
		// Platform/mock does not support ElementFromPoint; assume hittable.
		return true
	}
	h := hits[0]
	if el.AutomationID != "" && h.AutomationID != "" && strings.EqualFold(el.AutomationID, h.AutomationID) {
		return true
	}
	if el.Name != "" && h.Name != "" && strings.EqualFold(strings.TrimSpace(el.Name), strings.TrimSpace(h.Name)) {
		return true
	}
	// Accept if hit element is a child visually nested inside el's bounding box.
	if h.Width > 0 && h.Height > 0 &&
		h.X >= el.X-2 && h.Y >= el.Y-2 &&
		h.X+h.Width <= el.X+el.Width+2 && h.Y+h.Height <= el.Y+el.Height+2 {
		return true
	}
	return false
}

// resolveScrollPoint picks an interior coordinate inside the scrollable container closest
// to targetEl (adjacent to its vertical ScrollBar when present) or the center of the target window.
func resolveScrollPoint(ctx context.Context, plat platform.Platform, hwnd uint64, targetEl *platform.UIElement) (int, int) {
	if elems, _, err := plat.InspectUI(ctx, platform.UIInspectOptions{
		WindowHandle:    hwnd,
		MaxElements:     150,
		InteractiveOnly: false,
	}); err == nil {
		var bestSB *platform.UIElement
		bestDist := math.MaxFloat64
		for i := range elems {
			e := &elems[i]
			if strings.EqualFold(e.ControlType, "ScrollBar") && e.Height > e.Width && e.Height >= 40 {
				if targetEl == nil {
					bestSB = e
					break
				}
				// Prefer the vertical scrollbar closest to the clipped target element (and to its right).
				d := math.Hypot(float64(e.CenterX-targetEl.CenterX), float64(e.CenterY-targetEl.CenterY))
				if e.X < targetEl.X-20 {
					d += 2000 // penalize scrollbars in a different column to the left
				}
				if d < bestDist {
					bestDist = d
					bestSB = e
				}
			}
		}
		if bestSB != nil {
			sx := bestSB.X - 60
			if sx < 4 {
				sx = bestSB.CenterX
			}
			return sx, bestSB.CenterY
		}
	}
	if wins, err := plat.ListWindows(ctx, ""); err == nil {
		for _, w := range wins {
			if (hwnd != 0 && w.Handle == hwnd) || (hwnd == 0 && w.Active) {
				if w.Width > 20 && w.Height > 20 {
					return w.X + w.Width/2, w.Y + w.Height/2
				}
			}
		}
	}
	return 0, 0
}

func findUIElementOnceSmart(
	ctx context.Context,
	plat platform.Platform,
	hwnd uint64,
	target, controlType, nearText string,
	occurrence int,
	bypassCache bool,
) (platform.UIElement, error) {
	ctype := strings.ToLower(strings.TrimSpace(controlType))
	nearNorm := strings.ToLower(strings.TrimSpace(nearText))

	// Resolve optional spatial anchor coordinate (e.g. near_text="Drafts").
	hasAnchor := false
	var anchorX, anchorY float64
	if nearNorm != "" {
		if anchorElems, _, aErr := plat.InspectUI(ctx, platform.UIInspectOptions{
			WindowHandle:    hwnd,
			MaxElements:     40,
			InteractiveOnly: false,
			Query:           nearText,
			BypassCache:     bypassCache,
		}); aErr == nil && len(anchorElems) > 0 {
			bestAnchor := anchorElems[0]
			bestAScore := -1
			for _, ae := range anchorElems {
				sc := scoreElementName(ae.Name, ae.AutomationID, nearNorm)
				if sc > bestAScore {
					bestAScore = sc
					bestAnchor = ae
				}
			}
			anchorX = float64(bestAnchor.CenterX)
			anchorY = float64(bestAnchor.CenterY)
			hasAnchor = true
		}
	}

	// Pass 1: Fast native query filter (interactive then all).
	// Pass 2: Full unfiltered tree fuzzy match when exact/substring didn't match (handles typos / reworded labels).
	type searchPass struct {
		interOnly bool
		query     string
		maxElems  int
	}
	passes := []searchPass{
		{interOnly: true, query: target, maxElems: 80},
		{interOnly: false, query: target, maxElems: 80},
		{interOnly: true, query: "", maxElems: 250},
	}

	type scoredElem struct {
		el    platform.UIElement
		score float64
		dist  float64
	}

	for _, p := range passes {
		elems, _, err := plat.InspectUI(ctx, platform.UIInspectOptions{
			WindowHandle:    hwnd,
			MaxElements:     p.maxElems,
			InteractiveOnly: p.interOnly,
			Query:           p.query,
			BypassCache:     bypassCache,
		})
		if err != nil {
			return platform.UIElement{}, err
		}

		var cands []scoredElem
		for _, el := range elems {
			if ctype != "" && !strings.EqualFold(el.ControlType, ctype) {
				continue
			}
			sc := scoreElementName(el.Name, el.AutomationID, target)
			if sc < 25 {
				continue
			}
			fScore := float64(sc)
			if el.Enabled {
				fScore += 20
			}
			dist := 0.0
			if hasAnchor {
				dist = math.Hypot(float64(el.CenterX)-anchorX, float64(el.CenterY)-anchorY)
				// Strongly prefer elements closer to near_text anchor.
				fScore += 120.0 / (1.0 + dist/120.0)
			}
			cands = append(cands, scoredElem{el: el, score: fScore, dist: dist})
		}

		if len(cands) == 0 {
			continue
		}
		sort.SliceStable(cands, func(i, j int) bool {
			if hasAnchor && math.Abs(cands[i].score-cands[j].score) < 5 {
				return cands[i].dist < cands[j].dist
			}
			if cands[i].score != cands[j].score {
				return cands[i].score > cands[j].score
			}
			if cands[i].el.Y != cands[j].el.Y {
				return cands[i].el.Y < cands[j].el.Y
			}
			return cands[i].el.X < cands[j].el.X
		})
		idx := occurrence - 1
		if idx >= len(cands) {
			idx = len(cands) - 1
		}
		return cands[idx].el, nil
	}
	return platform.UIElement{}, fmt.Errorf("no UI element found matching %q", target)
}

func scoreElementName(name, automationID, target string) int {
	nLow := strings.ToLower(strings.TrimSpace(name))
	aLow := strings.ToLower(strings.TrimSpace(automationID))
	if nLow == "" && aLow == "" {
		return 0
	}
	if nLow == target || aLow == target {
		return 100
	}
	if (nLow != "" && strings.HasPrefix(nLow, target)) || (aLow != "" && strings.HasPrefix(aLow, target)) {
		return 75
	}
	if strings.Contains(nLow, target) || strings.Contains(aLow, target) {
		return 55
	}
	// Token overlap score (e.g. "sign in" matching "sign in to microsoft")
	tTokens := strings.Fields(target)
	if len(tTokens) > 1 {
		bestTok := tokenOverlapScore(nLow, tTokens)
		if aScore := tokenOverlapScore(aLow, tTokens); aScore > bestTok {
			bestTok = aScore
		}
		if bestTok >= 40 {
			return bestTok
		}
	}
	// Fuzzy edit-distance similarity for minor typos (e.g. "Setings" -> "Settings")
	if len(target) >= 4 {
		bestSim := stringSimilarity(nLow, target)
		if aSim := stringSimilarity(aLow, target); aSim > bestSim {
			bestSim = aSim
		}
		if bestSim >= 0.72 {
			return int(bestSim * 50.0)
		}
	}
	return 0
}

func tokenOverlapScore(candidate string, targetTokens []string) int {
	if candidate == "" || len(targetTokens) == 0 {
		return 0
	}
	matched := 0
	for _, tok := range targetTokens {
		if strings.Contains(candidate, tok) {
			matched++
		}
	}
	if matched == 0 {
		return 0
	}
	return matched * 50 / len(targetTokens)
}

func stringSimilarity(a, b string) float64 {
	if a == "" || b == "" {
		return 0
	}
	ra := []rune(a)
	rb := []rune(b)
	// Skip very long strings to keep matching fast.
	if len(ra) > 64 {
		ra = ra[:64]
	}
	if len(rb) > 64 {
		rb = rb[:64]
	}
	maxLen := max(len(ra), len(rb))
	if maxLen == 0 {
		return 0
	}
	dist := levenshteinRunes(ra, rb)
	return 1.0 - float64(dist)/float64(maxLen)
}

func levenshteinRunes(a, b []rune) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			del := prev[j] + 1
			ins := cur[j-1] + 1
			sub := prev[j-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			cur[j] = m
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
