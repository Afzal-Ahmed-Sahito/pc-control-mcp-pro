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
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return platform.UIElement{}, ctx.Err()
		}
		bypass := opts.BypassCache || attempt > 0
		el, err := findUIElementOnceSmart(ctx, plat, opts.WindowHandle, target, opts.ControlType, opts.NearText, opts.Occurrence, bypass)
		if err == nil {
			return el, nil
		}
		lastErr = err
		if attempt < attempts-1 {
			// Scroll down in the active/target window and wait briefly for layout to update.
			if mErr := plat.MouseAction(ctx, platform.MouseActionRequest{
				Action: "scroll",
				Delta:  -5,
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
	return platform.UIElement{}, lastErr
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
