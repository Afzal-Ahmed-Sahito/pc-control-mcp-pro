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
// only while AI activity was pulsed recently (idle-sleeps with zero CPU otherwise).
type escOnlyOverlay struct {
	onCancel    func()
	activeUntil atomic.Int64 // UnixMilli until which Esc should trigger onCancel
	stopCh      chan struct{}
	doneCh      chan struct{}
	once        sync.Once
}

func newEscOnlyOverlay(onCancel func()) Overlay {
	o := &escOnlyOverlay{
		onCancel: onCancel,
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
			if time.Now().UnixMilli() >= o.activeUntil.Load() {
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
