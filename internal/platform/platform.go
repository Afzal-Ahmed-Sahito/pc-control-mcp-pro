package platform

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"
)

// ErrUnsupported indicates a platform capability is not yet implemented on this OS.
var ErrUnsupported = errors.New("operation not supported on this platform")

// ErrHumanYield is returned when human auto-yield detects manual physical mouse movement during AI control.
var ErrHumanYield = errors.New("human auto-yield triggered: user moved the mouse manually; stop and ask the user before continuing")

// Point represents a 2D coordinate in physical desktop or screenshot space.
type Point struct {
	X int `json:"x"`
	Y int `json:"y"`
}

// SystemInfo describes the host computer's hardware, OS, and runtime state.
type SystemInfo struct {
	Hostname      string     `json:"hostname"`
	Username      string     `json:"username"`
	OS            string     `json:"os"`
	Arch          string     `json:"arch"`
	NumCPU        int        `json:"num_cpu"`
	TotalMemoryMB uint64     `json:"total_memory_mb,omitempty"`
	AvailMemoryMB uint64     `json:"avail_memory_mb,omitempty"`
	UptimeSeconds uint64     `json:"uptime_seconds,omitempty"`
	LocalIPs      []string   `json:"local_ips,omitempty"`
	Disks         []DiskInfo `json:"disks,omitempty"`
	WorkingDir    string     `json:"working_dir,omitempty"`
	Timestamp     time.Time  `json:"timestamp"`
}

// DiskInfo describes storage capacity for a volume/mount.
type DiskInfo struct {
	Path    string  `json:"path"`
	TotalGB float64 `json:"total_gb"`
	FreeGB  float64 `json:"free_gb"`
}

// ProcessInfo describes a running OS process.
type ProcessInfo struct {
	PID     uint32 `json:"pid"`
	PPID    uint32 `json:"ppid,omitempty"`
	Name    string `json:"name"`
	MemMB   uint64 `json:"mem_mb,omitempty"`
	Threads uint32 `json:"threads,omitempty"`
}

// DisplayInfo describes a connected monitor/display.
type DisplayInfo struct {
	Index       int     `json:"index"`
	Name        string  `json:"name"`
	Primary     bool    `json:"primary"`
	X           int     `json:"x"`
	Y           int     `json:"y"`
	Width       int     `json:"width"`
	Height      int     `json:"height"`
	ScaleFactor float64 `json:"scale_factor"`
}

// ScreenCaptureOptions configures a screenshot capture.
type ScreenCaptureOptions struct {
	DisplayIndex int    // -1 = full virtual desktop (default 0 = primary monitor), -2 = active window's monitor
	WindowHandle uint64 // non-zero captures a specific window
	RegionX      int
	RegionY      int
	RegionW      int
	RegionH      int
	MaxWidth     int  // resize width cap (default 1280)
	Quality      int  // JPEG quality 1-100 (default 75)
	PreferDXGI   bool // prefer DXGI Desktop Duplication on Windows (auto-falls back to GDI)
}

// ScreenCaptureResult contains the encoded JPEG image plus exact physical coordinate mapping metadata.
type ScreenCaptureResult struct {
	JPEG           []byte  `json:"-"`
	GrayThumb      []byte  `json:"-"` // compact 64x36 grayscale fingerprint for fast diff/settle detection
	MIMEType       string  `json:"mime_type"`
	ImageWidth     int     `json:"image_width"`
	ImageHeight    int     `json:"image_height"`
	OriginX        int     `json:"origin_x"`
	OriginY        int     `json:"origin_y"`
	SourceWidth    int     `json:"source_width"`
	SourceHeight   int     `json:"source_height"`
	ScaleX         float64 `json:"scale_x"`
	ScaleY         float64 `json:"scale_y"`
	FrameHash      uint64  `json:"frame_hash,omitempty"`
	CaptureBackend string  `json:"capture_backend,omitempty"`
}

// MouseActionRequest describes a mouse operation in physical desktop coordinates.
type MouseActionRequest struct {
	Action    string   // move, click, double_click, right_click, middle_click, down, up, drag, drag_path, scroll, hscroll
	X         int
	Y         int
	EndX      int      // for drag
	EndY      int      // for drag
	Path      []Point  // for drag_path (multi-waypoint smooth drag)
	Button    string   // left, right, middle (for down/up/drag/drag_path)
	Delta     int      // wheel notches for scroll/hscroll (positive = up/right, negative = down/left)
	Modifiers []string // optional modifier keys held during mouse action (e.g. ["ctrl"], ["shift"])
	Smooth    *bool    // optional per-call override for smooth mouse animation
}

// KeyboardActionRequest describes a keyboard input operation.
type KeyboardActionRequest struct {
	Action string   // type_text, key_press, key_combo, key_down, key_up
	Text   string   // for type_text
	Key    string   // for key_press, key_down, key_up
	Keys   []string // for key_combo (e.g. ["ctrl", "c"])
}

// WindowInfo describes a visible top-level GUI window.
type WindowInfo struct {
	Handle    uint64 `json:"handle"`
	Title     string `json:"title"`
	Process   string `json:"process,omitempty"`
	PID       uint32 `json:"pid"`
	X         int    `json:"x"`
	Y         int    `json:"y"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	Active    bool   `json:"active"`
	Minimized bool   `json:"minimized"`
	Maximized bool   `json:"maximized"`
}

// WindowManageRequest describes a window state or geometry mutation.
type WindowManageRequest struct {
	Handle        uint64
	TitleContains string
	Action        string  // focus, minimize, maximize, restore, close, move_resize, snap_*, center, topmost, untopmost, move_to_display, set_opacity, click_through, no_click_through
	X             int
	Y             int
	Width         int
	Height        int
	DisplayIndex  int     // target monitor index for snap_* / center / move_to_display (-1 = window's current monitor)
	Opacity       float64 // 0.1 to 1.0 for set_opacity
}

// AudioSessionInfo describes a single application's audio mixer session.
type AudioSessionInfo struct {
	PID         uint32 `json:"pid"`
	Process     string `json:"process,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Volume      int    `json:"volume"` // 0-100
	Muted       bool   `json:"muted"`
	State       string `json:"state"` // active, inactive, expired
}

// AudioMixerRequest queries or mutates Windows master or per-app audio volume/mute.
type AudioMixerRequest struct {
	Action  string // list, set_volume, mute, unmute, toggle_mute
	Process string // optional process/app substring filter (omit for master volume)
	PID     uint32 // optional exact PID (takes priority over Process)
	Volume  int    // 0-100 for set_volume
}

// AudioMixerState reports master audio state and all active per-app sessions.
type AudioMixerState struct {
	MasterVolume int                `json:"master_volume"`
	MasterMuted  bool               `json:"master_muted"`
	Matched      int                `json:"matched,omitempty"`
	Sessions     []AudioSessionInfo `json:"sessions"`
}

// ListeningPort describes a local listening TCP socket and its owning process.
type ListeningPort struct {
	Protocol string `json:"protocol"`
	Address  string `json:"address"`
	Port     uint16 `json:"port"`
	PID      uint32 `json:"pid"`
	Process  string `json:"process,omitempty"`
}

// BatteryInfo describes laptop battery charge and power state.
type BatteryInfo struct {
	Present    bool   `json:"present"`
	OnAC       bool   `json:"on_ac"`
	Percent    int    `json:"percent,omitempty"`
	Status     string `json:"status,omitempty"`
	MinutesRem int    `json:"minutes_remaining,omitempty"`
}

// WiFiInfo describes the active Wi-Fi interface name, SSID, and signal percentage.
type WiFiInfo struct {
	Connected     bool   `json:"connected"`
	SSID          string `json:"ssid,omitempty"`
	SignalPercent int    `json:"signal_percent,omitempty"`
	Interface     string `json:"interface,omitempty"`
}

// SystemMonitorReport provides live CPU, memory, battery, Wi-Fi, and listening TCP ports.
type SystemMonitorReport struct {
	CPUPercent     float64         `json:"cpu_percent"`
	MemoryUsedMB   uint64          `json:"memory_used_mb"`
	MemoryTotalMB  uint64          `json:"memory_total_mb"`
	MemoryPercent  float64         `json:"memory_percent"`
	Battery        BatteryInfo     `json:"battery"`
	WiFi           WiFiInfo        `json:"wifi"`
	ListeningPorts []ListeningPort `json:"listening_ports"`
	Timestamp      time.Time       `json:"timestamp"`
}

// VirtualDesktopRequest switches Windows virtual desktops or checks window desktop membership.
type VirtualDesktopRequest struct {
	Action       string // next, prev, new, close, check_window
	WindowHandle uint64 // for check_window
}

// VirtualDesktopResult reports the outcome of a virtual desktop action.
type VirtualDesktopResult struct {
	Action           string `json:"action"`
	OnCurrentDesktop *bool  `json:"on_current_desktop,omitempty"`
	DesktopID        string `json:"desktop_id,omitempty"`
	Status           string `json:"status"`
}

// WindowSendRequest sends background input messages directly to a window without stealing focus or cursor.
type WindowSendRequest struct {
	Handle        uint64
	TitleContains string
	Action        string // click, double_click, right_click, scroll, key_press, type_text
	CoordSpace    string // client (default) or screen/desktop (converted via ScreenToClient)
	X             int    // X coordinate (client-relative by default, or screen physical when coord_space=screen)
	Y             int    // Y coordinate (client-relative by default, or screen physical when coord_space=screen)
	Delta         int    // wheel notches (for scroll)
	Key           string // key name (for key_press)
	Text          string // exact Unicode text (for type_text via WM_CHAR)
}

// UIReadTextOptions configures exact zero-OCR text extraction via UI Automation.
type UIReadTextOptions struct {
	WindowHandle  uint64
	SelectionOnly bool
	MaxChars      int
}

// UIReadTextResult holds exact text extracted from a window via UIA TextPattern or text tree.
type UIReadTextResult struct {
	WindowTitle string `json:"window_title"`
	Text        string `json:"text"`
	Method      string `json:"method"` // uia_text_pattern, uia_selection, or uia_tree
	Truncated   bool   `json:"truncated,omitempty"`
}

// PixelInspectResult reports exact RGB/HEX color at a screen point or averaged over a region.
type PixelInspectResult struct {
	X         int     `json:"x"`
	Y         int     `json:"y"`
	Width     int     `json:"width"`
	Height    int     `json:"height"`
	R         uint8   `json:"r"`
	G         uint8   `json:"g"`
	B         uint8   `json:"b"`
	Hex       string  `json:"hex"`
	Luminance float64 `json:"luminance"`
}

// InstalledApp describes an installed desktop or Store application with its exact launch target.
type InstalledApp struct {
	Name         string `json:"name"`
	LaunchTarget string `json:"launch_target"`
	Source       string `json:"source"` // start_menu, uwp, or registry
	Publisher    string `json:"publisher,omitempty"`
	Version      string `json:"version,omitempty"`
}

// FastFileMatch describes a single file match from Windows Search Index.
type FastFileMatch struct {
	Path     string `json:"path"`
	Name     string `json:"name"`
	Size     int64  `json:"size,omitempty"`
	Modified string `json:"modified,omitempty"`
}

// RegistryReadResult holds safely queried Windows Registry values and subkeys.
type RegistryReadResult struct {
	Hive    string         `json:"hive"`
	SubKey  string         `json:"sub_key"`
	Values  map[string]any `json:"values,omitempty"`
	SubKeys []string       `json:"sub_keys,omitempty"`
}

// UIElement represents an element from the OS accessibility tree.
type UIElement struct {
	MarkID       int      `json:"mark_id,omitempty"`
	Name         string   `json:"name,omitempty"`
	ControlType  string   `json:"control_type"`
	AutomationID string   `json:"automation_id,omitempty"`
	ClassName    string   `json:"class_name,omitempty"`
	Value        string   `json:"value,omitempty"`
	ToggleState  string   `json:"toggle_state,omitempty"`
	IsSelected   *bool    `json:"is_selected,omitempty"`
	Focused      bool     `json:"focused,omitempty"`
	HelpText     string   `json:"help_text,omitempty"`
	Patterns     []string `json:"patterns,omitempty"`
	X            int      `json:"x"`
	Y            int      `json:"y"`
	Width        int      `json:"width"`
	Height       int      `json:"height"`
	CenterX      int      `json:"center_x"`
	CenterY      int      `json:"center_y"`
	Enabled      bool     `json:"enabled"`
}

// UIInspectOptions configures accessibility tree inspection.
type UIInspectOptions struct {
	WindowHandle    uint64
	MaxElements     int
	InteractiveOnly bool   // filter to clickable/editable controls natively in UIA
	Query           string // optional case-insensitive substring match on name or automation_id
	PointX          int    // physical X for element-at-point lookup (when HasPoint is true)
	PointY          int    // physical Y for element-at-point lookup (when HasPoint is true)
	HasPoint        bool
	FocusedOnly     bool // return only the currently keyboard-focused UI element
	BypassCache     bool // force a fresh UIA traversal instead of reading the short-TTL cache
}

// UIActionRequest performs a native UI Automation control pattern action on a target element.
type UIActionRequest struct {
	WindowHandle uint64
	Name         string
	ControlType  string
	Action       string // invoke, set_value, toggle, select, expand, collapse, focus, scroll_into_view
	Value        string // text value for set_value
	PointX       int    // optional exact physical X (e.g. from Set-of-Mark ID)
	PointY       int    // optional exact physical Y (e.g. from Set-of-Mark ID)
	HasPoint     bool
}

// UIActionResult reports the outcome of a native UI Automation pattern action.
type UIActionResult struct {
	Element     UIElement `json:"element"`
	Action      string    `json:"action"`
	Method      string    `json:"method"`
	ToggleState string    `json:"toggle_state,omitempty"`
	Value       string    `json:"value,omitempty"`
}

// OCRWord represents a single OCR-recognized word with physical desktop bounding box coordinates.
type OCRWord struct {
	Text    string `json:"text"`
	Line    int    `json:"line"`
	X       int    `json:"x"`
	Y       int    `json:"y"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	CenterX int    `json:"center_x"`
	CenterY int    `json:"center_y"`
}

// OCRResult holds full OCR text plus word-level bounding boxes in physical desktop coordinates.
type OCRResult struct {
	Text     string    `json:"text"`
	Words    []OCRWord `json:"words,omitempty"`
	Engine   string    `json:"engine"`
	Language string    `json:"language,omitempty"`
}

// CursorInfo reports the current physical mouse cursor position and active text caret rectangle if available.
type CursorInfo struct {
	X                   int    `json:"x"`
	Y                   int    `json:"y"`
	CaretAvailable      bool   `json:"caret_available"`
	CaretX              int    `json:"caret_x,omitempty"`
	CaretY              int    `json:"caret_y,omitempty"`
	CaretWidth          int    `json:"caret_width,omitempty"`
	CaretHeight         int    `json:"caret_height,omitempty"`
	FocusedWindowHandle uint64 `json:"focused_window_handle,omitempty"`
}

// Platform defines the OS-abstracted capabilities implemented per operating system.
type Platform interface {
	InitDPI() error

	// System & Clipboard
	SystemInfo(ctx context.Context) (*SystemInfo, error)
	ClipboardGet(ctx context.Context) (string, error)
	ClipboardSet(ctx context.Context, text string) error
	ClipboardImageGet(ctx context.Context) (pngData []byte, width int, height int, err error)
	ClipboardImageSet(ctx context.Context, imgBytes []byte) error
	ClipboardFilesGet(ctx context.Context) ([]string, error)

	// Processes
	ListProcesses(ctx context.Context, filter string) ([]ProcessInfo, error)
	KillProcess(ctx context.Context, pid uint32, force bool) error

	// Screen, Vision & OCR
	ListDisplays(ctx context.Context) ([]DisplayInfo, error)
	CaptureScreen(ctx context.Context, opts ScreenCaptureOptions) (*ScreenCaptureResult, error)
	RecognizeOCR(ctx context.Context, img []byte, originX, originY int, scaleX, scaleY float64) (*OCRResult, error)
	CursorInfo(ctx context.Context) (*CursorInfo, error)

	// Input Automation
	SetSmoothMouse(enabled bool)
	SetHumanAutoYield(enabled bool)
	MouseAction(ctx context.Context, req MouseActionRequest) error
	KeyboardAction(ctx context.Context, req KeyboardActionRequest) error

	// Windows, Apps & UI Automation
	ListWindows(ctx context.Context, filter string) ([]WindowInfo, error)
	ManageWindow(ctx context.Context, req WindowManageRequest) (*WindowInfo, error)
	SendToWindow(ctx context.Context, req WindowSendRequest) error
	LaunchApp(ctx context.Context, target, args, workingDir string) error
	ListInstalledApps(ctx context.Context, filter string, limit int) ([]InstalledApp, error)
	InspectUI(ctx context.Context, opts UIInspectOptions) ([]UIElement, string, error)
	UIAction(ctx context.Context, req UIActionRequest) (*UIActionResult, error)
	ReadUIText(ctx context.Context, opts UIReadTextOptions) (*UIReadTextResult, error)

	// Screen Pixel, Fast Index Search & Registry
	InspectPixel(ctx context.Context, x, y, w, h int) (*PixelInspectResult, error)
	FastFileSearch(ctx context.Context, query, scope string, limit int) ([]FastFileMatch, error)
	ReadRegistry(ctx context.Context, hive, subKey, valueName string) (*RegistryReadResult, error)

	// Notifications, Media, Audio Mixer, Hardware Monitor, Virtual Desktops, Recycle Bin & Power
	Notify(ctx context.Context, title, message string) error
	MediaControl(ctx context.Context, action string, steps int) error
	AudioMixer(ctx context.Context, req AudioMixerRequest) (*AudioMixerState, error)
	SystemMonitor(ctx context.Context, portFilter int, processFilter string) (*SystemMonitorReport, error)
	ManageVirtualDesktop(ctx context.Context, req VirtualDesktopRequest) (*VirtualDesktopResult, error)
	RecyclePath(ctx context.Context, path string) error
	PowerAction(ctx context.Context, action string, brightness int) error

	// Close releases any background platform workers (e.g. warm UIA/OCR workers).
	Close() error
}

var validNamedKeys = map[string]struct{}{
	"ctrl": {}, "control": {}, "lctrl": {}, "rctrl": {},
	"shift": {}, "lshift": {}, "rshift": {},
	"alt": {}, "lalt": {}, "option": {}, "ralt": {},
	"win": {}, "lwin": {}, "meta": {}, "super": {}, "cmd": {}, "command": {}, "rwin": {},
	"enter": {}, "return": {}, "tab": {}, "esc": {}, "escape": {},
	"space": {}, "spacebar": {},
	"backspace": {}, "bksp": {}, "bs": {},
	"delete": {}, "del": {}, "insert": {}, "ins": {},
	"home": {}, "end": {}, "pageup": {}, "pgup": {}, "pagedown": {}, "pgdn": {},
	"up": {}, "down": {}, "left": {}, "right": {},
	"printscreen": {}, "prtsc": {}, "prtscn": {}, "print": {},
	"menu": {}, "apps": {}, "capslock": {},
	"f1": {}, "f2": {}, "f3": {}, "f4": {}, "f5": {}, "f6": {},
	"f7": {}, "f8": {}, "f9": {}, "f10": {}, "f11": {}, "f12": {},
	"f13": {}, "f14": {}, "f15": {}, "f16": {}, "f17": {}, "f18": {},
	"f19": {}, "f20": {}, "f21": {}, "f22": {}, "f23": {}, "f24": {},
	"volume_mute": {}, "mute": {}, "volume_down": {}, "volume_up": {},
	"media_next": {}, "next": {}, "media_prev": {}, "prev": {},
	"media_stop": {}, "stop": {}, "media_play_pause": {}, "play_pause": {},
	"-": {}, "minus": {}, "subtract": {}, "dash": {}, "underscore": {},
	"=": {}, "+": {}, "plus": {}, "add": {}, "equal": {}, "equals": {},
	"*": {}, "multiply": {}, "numpad_multiply": {},
	"divide": {}, "numpad_divide": {},
	"numpad_add": {}, "numpad_subtract": {}, "decimal": {}, "numpad_decimal": {},
	"numpad0": {}, "numpad1": {}, "numpad2": {}, "numpad3": {}, "numpad4": {},
	"numpad5": {}, "numpad6": {}, "numpad7": {}, "numpad8": {}, "numpad9": {},
	"[": {}, "lbracket": {}, "]": {}, "rbracket": {},
	`\`: {}, "backslash": {}, ";": {}, "semicolon": {}, "'": {}, "quote": {},
	",": {}, "comma": {}, ".": {}, "period": {}, "/": {}, "slash": {}, "`": {}, "backtick": {},
}

// ValidateKeyName checks whether raw is a supported key name for key_press,
// key_down, key_up, or key_combo before executing any multi-step GUI batch.
func ValidateKeyName(raw string) error {
	if raw == " " {
		return nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return errors.New("key name is required")
	}
	k := strings.ToLower(trimmed)
	if len(k) == 1 {
		c := k[0]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			return nil
		}
	}
	if _, ok := validNamedKeys[k]; ok {
		return nil
	}
	if runtime.GOOS != "windows" {
		runes := []rune(trimmed)
		if len(runes) == 1 && runes[0] >= 0x20 && runes[0] <= 0x7e {
			return nil
		}
	}
	return fmt.Errorf("unknown key %q", raw)
}
