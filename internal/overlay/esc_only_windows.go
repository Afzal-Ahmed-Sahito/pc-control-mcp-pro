//go:build windows

package overlay

import (
	"sync"
	"sync/atomic"
	"time"
)

var procGetAsyncKeyState = user32.NewProc("GetAsyncKeyState")

// escOnlyOverlay provides the physical Esc emergency stop even when the visual
// glowing screen border is disabled (--no-overlay). It polls GetAsyncKeyState(VK_ESCAPE)
// whenever any tool call is actively executing (via isActive) or during the brief
// post-activity window after Pulse/Extend, staying idle with zero syscalls otherwise.
type escOnlyOverlay struct {
	onCancel    func()
	isActive    func() bool
	activeUntil atomic.Int64 // UnixMilli tail window after Pulse/Extend
	stopCh      chan struct{}
	doneCh      chan struct{}
	once        sync.Once
}

func newEscOnlyOverlay(onCancel func(), isActive func() bool) Overlay {
	o := &escOnlyOverlay{
		onCancel: onCancel,
		isActive: isActive,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
	}
	go o.loop()
	return o
}

func (o *escOnlyOverlay) Pulse(_ string) {
	o.activeUntil.Store(time.Now().Add(10 * time.Second).UnixMilli())
}

func (o *escOnlyOverlay) Extend(_ string) {
	if time.Now().UnixMilli() < o.activeUntil.Load() {
		o.activeUntil.Store(time.Now().Add(10 * time.Second).UnixMilli())
	}
}

func (o *escOnlyOverlay) Hide() {
	o.activeUntil.Store(0)
}

func (o *escOnlyOverlay) Close() error {
	o.once.Do(func() {
		close(o.stopCh)
		<-o.doneCh
	})
	return nil
}

func (o *escOnlyOverlay) shouldPoll() bool {
	if o.isActive != nil && o.isActive() {
		return true
	}
	return time.Now().UnixMilli() < o.activeUntil.Load()
}

func (o *escOnlyOverlay) loop() {
	defer close(o.doneCh)
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()

	wasDown := false
	for {
		select {
		case <-o.stopCh:
			return
		case <-ticker.C:
			if !o.shouldPoll() {
				wasDown = false
				continue
			}
			state, _, _ := procGetAsyncKeyState.Call(vkEscape)
			down := (state & 0x8000) != 0
			if down && !wasDown {
				o.activeUntil.Store(0)
				if o.onCancel != nil {
					go o.onCancel()
				}
			}
			wasDown = down
		}
	}
}
