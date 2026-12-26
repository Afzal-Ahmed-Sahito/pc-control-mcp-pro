//go:build !windows && !linux

package platform

import (
	"context"
	"errors"
	"math"
	"os"
	"testing"
)

func TestOtherKillProcessRejectsUnsafePIDs(t *testing.T) {
	b := New()
	unsafe := []uint32{
		0,
		1,
		uint32(os.Getpid()),
		uint32(math.MaxInt32) + 1,
		4294967295,
	}
	for _, pid := range unsafe {
		if err := b.KillProcess(context.Background(), pid, true); err == nil {
			t.Errorf("KillProcess(%d) succeeded, want rejection", pid)
		}
	}
}

func TestOtherUnsupportedStubsReturnErrUnsupported(t *testing.T) {
	b := New()
	ctx := context.Background()
	if _, err := b.ClipboardGet(ctx); !errors.Is(err, ErrUnsupported) {
		t.Errorf("ClipboardGet() error = %v, want ErrUnsupported", err)
	}
	if _, err := b.ListProcesses(ctx, ""); !errors.Is(err, ErrUnsupported) {
		t.Errorf("ListProcesses() error = %v, want ErrUnsupported", err)
	}
	if _, err := b.ListDisplays(ctx); !errors.Is(err, ErrUnsupported) {
		t.Errorf("ListDisplays() error = %v, want ErrUnsupported", err)
	}
	if _, err := b.ListWindows(ctx, ""); !errors.Is(err, ErrUnsupported) {
		t.Errorf("ListWindows() error = %v, want ErrUnsupported", err)
	}
}
