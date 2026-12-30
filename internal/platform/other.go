//go:build !windows && !linux

package platform

import (
	"context"
	"fmt"
	"math"
	"net"
	"os"
	"os/user"
	"runtime"
	"time"
)

type otherBackend struct{}

// New returns the fallback implementation for unsupported operating systems.
func New() Platform {
	return &otherBackend{}
}

func (b *otherBackend) InitDPI() error { return nil }

func (b *otherBackend) SystemInfo(_ context.Context) (*SystemInfo, error) {
	hostname, _ := os.Hostname()
	username := ""
	if u, err := user.Current(); err == nil {
		username = u.Username
	}
	wd, _ := os.Getwd()
	var ips []string
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && !ipnet.IP.IsLoopback() && ipnet.IP.To4() != nil {
				ips = append(ips, ipnet.IP.String())
			}
		}
	}
	return &SystemInfo{
		Hostname:   hostname,
		Username:   username,
		OS:         runtime.GOOS,
		Arch:       runtime.GOARCH,
		NumCPU:     runtime.NumCPU(),
		LocalIPs:   ips,
		WorkingDir: wd,
		Timestamp:  time.Now().UTC(),
	}, nil
}

func (b *otherBackend) ClipboardGet(_ context.Context) (string, error) { return "", ErrUnsupported }
func (b *otherBackend) ClipboardSet(_ context.Context, _ string) error { return ErrUnsupported }
func (b *otherBackend) ClipboardImageGet(_ context.Context) ([]byte, int, int, error) {
	return nil, 0, 0, ErrUnsupported
}
func (b *otherBackend) ClipboardImageSet(_ context.Context, _ []byte) error { return ErrUnsupported }
func (b *otherBackend) ClipboardFilesGet(_ context.Context) ([]string, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) RecognizeOCR(_ context.Context, _ []byte, _, _ int, _, _ float64) (*OCRResult, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) CursorInfo(_ context.Context) (*CursorInfo, error) { return nil, ErrUnsupported }
func (b *otherBackend) SetHumanAutoYield(_ bool)                          {}
func (b *otherBackend) UIAction(_ context.Context, _ UIActionRequest) (*UIActionResult, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) ListProcesses(_ context.Context, _ string) ([]ProcessInfo, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) KillProcess(_ context.Context, pid uint32, _ bool) error {
	if pid <= 1 || pid > math.MaxInt32 || int(pid) == os.Getpid() {
		return fmt.Errorf("refusing to signal PID %d", pid)
	}
	p, err := os.FindProcess(int(pid))
	if err != nil {
		return err
	}
	return p.Kill()
}
func (b *otherBackend) ListDisplays(_ context.Context) ([]DisplayInfo, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) CaptureScreen(_ context.Context, _ ScreenCaptureOptions) (*ScreenCaptureResult, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) SetSmoothMouse(_ bool) {}
func (b *otherBackend) MouseAction(_ context.Context, _ MouseActionRequest) error {
	return ErrUnsupported
}
func (b *otherBackend) KeyboardAction(_ context.Context, _ KeyboardActionRequest) error {
	return ErrUnsupported
}
func (b *otherBackend) ListWindows(_ context.Context, _ string) ([]WindowInfo, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) ManageWindow(_ context.Context, _ WindowManageRequest) (*WindowInfo, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) LaunchApp(_ context.Context, _, _, _ string) error { return ErrUnsupported }
func (b *otherBackend) InspectUI(_ context.Context, _ UIInspectOptions) ([]UIElement, string, error) {
	return nil, "", ErrUnsupported
}
func (b *otherBackend) Notify(_ context.Context, _, _ string) error           { return ErrUnsupported }
func (b *otherBackend) MediaControl(_ context.Context, _ string, _ int) error { return ErrUnsupported }
func (b *otherBackend) AudioMixer(_ context.Context, _ AudioMixerRequest) (*AudioMixerState, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) SystemMonitor(_ context.Context, _ int, _ string) (*SystemMonitorReport, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) ManageVirtualDesktop(_ context.Context, _ VirtualDesktopRequest) (*VirtualDesktopResult, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) SendToWindow(_ context.Context, _ WindowSendRequest) error { return ErrUnsupported }
func (b *otherBackend) ListInstalledApps(_ context.Context, _ string, _ int) ([]InstalledApp, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) ReadUIText(_ context.Context, _ UIReadTextOptions) (*UIReadTextResult, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) InspectPixel(_ context.Context, _, _, _, _ int) (*PixelInspectResult, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) FastFileSearch(_ context.Context, _, _ string, _ int) ([]FastFileMatch, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) ReadRegistry(_ context.Context, _, _, _ string) (*RegistryReadResult, error) {
	return nil, ErrUnsupported
}
func (b *otherBackend) RecyclePath(_ context.Context, _ string) error         { return ErrUnsupported }
func (b *otherBackend) PowerAction(_ context.Context, _ string, _ int) error  { return ErrUnsupported }
func (b *otherBackend) Close() error                                          { return nil }
