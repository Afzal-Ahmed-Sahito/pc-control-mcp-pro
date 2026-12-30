//go:build windows

package overlay

import (
	"sync/atomic"
	"testing"
)

func TestEscOnlyOverlayTracksActiveCallsBeyondPulseWindow(t *testing.T) {
	var active atomic.Bool
	ov := newEscOnlyOverlay(func() {}, active.Load).(*escOnlyOverlay)
	defer ov.Close()

	if ov.shouldPoll() {
		t.Fatal("expected shouldPoll=false when idle and no active tool")
	}

	active.Store(true)
	if !ov.shouldPoll() {
		t.Fatal("expected shouldPoll=true while an active tool is executing, even without Pulse")
	}

	ov.Hide()
	if !ov.shouldPoll() {
		t.Fatal("expected shouldPoll=true while active tool is still running even after Hide")
	}

	active.Store(false)
	if ov.shouldPoll() {
		t.Fatal("expected shouldPoll=false once active tool finishes and pulse window is cleared")
	}

	ov.Pulse("clicking")
	if !ov.shouldPoll() {
		t.Fatal("expected shouldPoll=true during post-pulse grace window")
	}
}
