package window

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

// Register adds window management, application launching tools, and the host://windows/open resource.
func Register(srv *mcp.Server, deps tools.Dependencies) {
	registerWindowList(srv, deps)
	registerWindowManage(srv, deps)
	registerWindowSend(srv, deps)
	registerDesktopManage(srv, deps)
	registerAppLaunch(srv, deps)
	registerAppList(srv, deps)
	registerResources(srv, deps)
}

type windowListInput struct {
	Filter string `json:"filter,omitempty" jsonschema:"Optional case-insensitive substring filter on window title or process name"`
}

type windowListOutput struct {
	Count   int                   `json:"count"`
	Windows []platform.WindowInfo `json:"windows"`
}

func registerWindowList(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "window_list",
		Title:       "List Open Windows",
		Description: "List all visible top-level desktop windows with their handle, title, process name, PID, bounds, and active/minimized/maximized state.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in windowListInput) (windowListOutput, error) {
		wins, err := deps.Platform.ListWindows(ctx, in.Filter)
		if err != nil {
			return windowListOutput{}, err
		}
		if wins == nil {
			wins = make([]platform.WindowInfo, 0)
		}
		return windowListOutput{Count: len(wins), Windows: wins}, nil
	})
}

type windowManageInput struct {
	Handle        uint64  `json:"handle,omitempty" jsonschema:"Window handle (from window_list)"`
	WindowHandle  uint64  `json:"window_handle,omitempty" jsonschema:"Alias for handle (window handle from window_list)"`
	TitleContains string  `json:"title_contains,omitempty" jsonschema:"Case-insensitive substring matching window title or process name (used if handle is omitted)"`
	Action        string  `json:"action" jsonschema:"Action: focus, minimize, maximize, restore, close, move_resize, snap_left, snap_right, snap_top_left, snap_top_right, snap_bottom_left, snap_bottom_right, center, topmost, untopmost, move_to_display, set_opacity, click_through, or no_click_through"`
	X             int     `json:"x,omitempty" jsonschema:"Target X position (for move_resize)"`
	Y             int     `json:"y,omitempty" jsonschema:"Target Y position (for move_resize)"`
	Width         int     `json:"width,omitempty" jsonschema:"Target width in pixels (for move_resize)"`
	Height        int     `json:"height,omitempty" jsonschema:"Target height in pixels (for move_resize)"`
	DisplayIndex  *int    `json:"display_index,omitempty" jsonschema:"Target monitor index for snap_*, center, or move_to_display (omit to use the window's current monitor)"`
	Opacity       float64 `json:"opacity,omitempty" jsonschema:"Window opacity 0.1-1.0 (for action=set_opacity)"`
}

type windowManageOutput struct {
	Action string               `json:"action"`
	Window *platform.WindowInfo `json:"window"`
}

func registerWindowManage(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "window_manage",
		Title:       "Manage Window",
		Description: "Focus, minimize, maximize, restore, move/resize, snap to monitor halves/quadrants, center, pin always-on-top, set semi-transparent opacity or click-through mode, move across monitors, or close an open window by handle or title substring.",
		InputSchema: tools.InputSchemaWithEnums[windowManageInput](map[string][]any{
			"action": {"focus", "minimize", "maximize", "restore", "close", "move_resize", "snap_left", "snap_right", "snap_top_left", "snap_top_right", "snap_bottom_left", "snap_bottom_right", "center", "topmost", "untopmost", "move_to_display", "set_opacity", "click_through", "no_click_through"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in windowManageInput) (windowManageOutput, error) {
		displayIdx := -1
		if in.DisplayIndex != nil {
			displayIdx = *in.DisplayIndex
		}
		handle := in.Handle
		if handle == 0 {
			handle = in.WindowHandle
		}
		win, err := deps.Platform.ManageWindow(ctx, platform.WindowManageRequest{
			Handle:        handle,
			TitleContains: in.TitleContains,
			Action:        in.Action,
			X:             in.X,
			Y:             in.Y,
			Width:         in.Width,
			Height:        in.Height,
			DisplayIndex:  displayIdx,
			Opacity:       in.Opacity,
		})
		if err != nil {
			return windowManageOutput{}, err
		}
		return windowManageOutput{Action: in.Action, Window: win}, nil
	})
}

type desktopManageInput struct {
	Action       string `json:"action" jsonschema:"Action: next, prev, new, close, or check_window"`
	WindowHandle uint64 `json:"window_handle,omitempty" jsonschema:"Window handle to check (for action=check_window; default active foreground window)"`
}

func registerDesktopManage(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "desktop_manage",
		Title:       "Manage Windows Virtual Desktops",
		Description: "Switch to the next/previous Windows Virtual Desktop, create a new virtual desktop, close the current one, or check if a window is on the currently active virtual desktop.",
		InputSchema: tools.InputSchemaWithEnums[desktopManageInput](map[string][]any{
			"action": {"next", "prev", "new", "close", "check_window"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(false),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in desktopManageInput) (*platform.VirtualDesktopResult, error) {
		return deps.Platform.ManageVirtualDesktop(ctx, platform.VirtualDesktopRequest{
			Action:       in.Action,
			WindowHandle: in.WindowHandle,
		})
	})
}

type windowSendInput struct {
	Handle        uint64 `json:"handle,omitempty" jsonschema:"Target window handle (from window_list)"`
	WindowHandle  uint64 `json:"window_handle,omitempty" jsonschema:"Alias for handle (target window handle from window_list)"`
	TitleContains string `json:"title_contains,omitempty" jsonschema:"Case-insensitive substring matching window title or process name"`
	Action        string `json:"action" jsonschema:"Background input action: click, double_click, right_click, scroll, key_press, or type_text"`
	CoordSpace    string `json:"coord_space,omitempty" jsonschema:"Coordinate space for x/y: client (default, window client-area pixels) or screen/desktop (physical screen coordinates from ui_inspect/desktop_snapshot, auto-converted via ScreenToClient)"`
	X             int    `json:"x,omitempty" jsonschema:"X coordinate for click/scroll (client-relative by default, or physical screen coordinate when coord_space=screen)"`
	Y             int    `json:"y,omitempty" jsonschema:"Y coordinate for click/scroll (client-relative by default, or physical screen coordinate when coord_space=screen)"`
	Delta         int    `json:"delta,omitempty" jsonschema:"Scroll wheel notches (for scroll, default -3)"`
	Key           string `json:"key,omitempty" jsonschema:"Key name (for key_press)"`
	Text          string `json:"text,omitempty" jsonschema:"Unicode text to send via WM_CHAR (for type_text)"`
}

type windowSendOutput struct {
	Action string `json:"action"`
	Status string `json:"status"`
}

func registerWindowSend(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "window_send",
		Title:       "Send Background Input to Window",
		Description: "Send mouse clicks, scrolling, key presses, or Unicode text directly to a background window via Win32 messages WITHOUT focusing it or moving the user's physical mouse cursor.",
		InputSchema: tools.InputSchemaWithEnums[windowSendInput](map[string][]any{
			"action":      {"click", "double_click", "right_click", "scroll", "key_press", "type_text"},
			"coord_space": {"client", "screen", "desktop"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in windowSendInput) (windowSendOutput, error) {
		handle := in.Handle
		if handle == 0 {
			handle = in.WindowHandle
		}
		if err := deps.Platform.SendToWindow(ctx, platform.WindowSendRequest{
			Handle:        handle,
			TitleContains: in.TitleContains,
			Action:        in.Action,
			CoordSpace:    in.CoordSpace,
			X:             in.X,
			Y:             in.Y,
			Delta:         in.Delta,
			Key:           in.Key,
			Text:          in.Text,
		}); err != nil {
			return windowSendOutput{}, err
		}
		return windowSendOutput{Action: in.Action, Status: "sent"}, nil
	})
}

type appListInput struct {
	Filter string `json:"filter,omitempty" jsonschema:"Optional case-insensitive substring filter (e.g. chrome, whatsapp, spotify, blender)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Maximum installed apps to return (default 80, max 300)"`
}

type appListOutput struct {
	Count int                     `json:"count"`
	Apps  []platform.InstalledApp `json:"apps"`
}

func registerAppList(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "app_list",
		Title:       "List Installed Desktop & Store Apps",
		Description: "Discover installed Windows desktop applications and Microsoft Store (UWP) apps with their exact launch_target paths/AppIDs so app_launch opens any app reliably without guessing executable names.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in appListInput) (appListOutput, error) {
		apps, err := deps.Platform.ListInstalledApps(ctx, in.Filter, in.Limit)
		if err != nil {
			return appListOutput{}, err
		}
		if apps == nil {
			apps = make([]platform.InstalledApp, 0)
		}
		return appListOutput{Count: len(apps), Apps: apps}, nil
	})
}

type appLaunchInput struct {
	Target     string `json:"target" jsonschema:"Application name, executable path, file path, folder path, or URL to open (e.g. notepad, calc, chrome, https://google.com)"`
	Args       string `json:"args,omitempty" jsonschema:"Optional command-line arguments"`
	WorkingDir string `json:"working_dir,omitempty" jsonschema:"Optional working directory"`
}

type appLaunchOutput struct {
	Target string `json:"target"`
	Status string `json:"status"`
}

var (
	uriSchemeRx  = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9+.\-]{1,}):`)
	winEnvVarRx  = regexp.MustCompile(`%[^%\s]+%`)
	uwpAppTarget = regexp.MustCompile(`(?i)^shell:AppsFolder\\[A-Za-z0-9._!{}\\\-]+$`)
)

func registerAppLaunch(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "app_launch",
		Title:       "Launch Application or URL",
		Description: "Launch an installed desktop application, executable, document, folder, or web URL on the host computer.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(ctx context.Context, in appLaunchInput) (appLaunchOutput, error) {
		target := sanitizeLaunchTarget(in.Target)
		if target == "" {
			return appLaunchOutput{}, errors.New("target is required")
		}
		workingDir := strings.TrimSpace(in.WorkingDir)

		cmdLine := strings.TrimSpace(target + " " + in.Args)
		if err := deps.Policy.CheckCommand(cmdLine); err != nil {
			return appLaunchOutput{}, err
		}
		if workingDir != "" {
			if err := deps.Policy.CheckPath(workingDir, false); err != nil {
				return appLaunchOutput{}, err
			}
		}

		if scheme, hasScheme := extractURIScheme(target); hasScheme {
			switch strings.ToLower(scheme) {
			case "http", "https", "mailto":
				// Permitted URL schemes.
			case "file":
				localPath, err := fileURIToLocalPath(target)
				if err != nil {
					return appLaunchOutput{}, err
				}
				if err := deps.Policy.CheckPath(localPath, false); err != nil {
					return appLaunchOutput{}, err
				}
				target = localPath
			case "shell":
				if runtime.GOOS != "windows" || !uwpAppTarget.MatchString(target) || strings.Contains(target, "..") {
					return appLaunchOutput{}, fmt.Errorf("shell URI target %q is not a valid Windows AppsFolder AppID", target)
				}
				if strings.TrimSpace(in.Args) != "" {
					return appLaunchOutput{}, errors.New("arguments cannot be passed when launching a shell:AppsFolder UWP app")
				}
			default:
				return appLaunchOutput{}, fmt.Errorf("URI scheme %q is not allowed in app_launch", scheme)
			}
		} else {
			if winEnvVarRx.MatchString(target) {
				return appLaunchOutput{}, fmt.Errorf("environment variable expansion in target %q is not allowed", target)
			}
			if looksLikeLocalPath(target) {
				checkTarget := resolveLaunchPath(target, workingDir)
				if err := deps.Policy.CheckPath(checkTarget, false); err != nil {
					return appLaunchOutput{}, err
				}
			} else {
				// Guard against bare filenames resolved relative to working_dir or CWD
				// (e.g. target="secret.txt" when working_dir contains a denied file).
				candidate := resolveLaunchPath(target, workingDir)
				if _, statErr := os.Stat(candidate); statErr == nil {
					if err := deps.Policy.CheckPath(candidate, false); err != nil {
						return appLaunchOutput{}, err
					}
				}
			}
		}

		if err := deps.Platform.LaunchApp(ctx, target, in.Args, workingDir); err != nil {
			return appLaunchOutput{}, err
		}
		return appLaunchOutput{Target: target, Status: "launched"}, nil
	})
}

func sanitizeLaunchTarget(raw string) string {
	s := strings.TrimSpace(raw)
	for len(s) >= 2 && ((s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'')) {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	return s
}

func extractURIScheme(target string) (string, bool) {
	m := uriSchemeRx.FindStringSubmatch(target)
	if len(m) < 2 {
		return "", false
	}
	return m[1], true
}

func fileURIToLocalPath(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid file URI %q: %w", raw, err)
	}
	p := u.Path
	if runtime.GOOS == "windows" {
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return `\\` + u.Host + filepath.FromSlash(p), nil
		}
		// Strip leading slash from /C:/path form.
		if len(p) >= 3 && p[0] == '/' && ((p[1] >= 'a' && p[1] <= 'z') || (p[1] >= 'A' && p[1] <= 'Z')) && p[2] == ':' {
			p = p[1:]
		}
		return filepath.FromSlash(p), nil
	}
	if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
		return "", fmt.Errorf("remote file URI host %q is not supported", u.Host)
	}
	return p, nil
}

func resolveLaunchPath(target, workingDir string) string {
	if filepath.IsAbs(target) || workingDir == "" {
		return target
	}
	return filepath.Join(workingDir, target)
}

func looksLikeLocalPath(target string) bool {
	if strings.ContainsAny(target, `/\`) || strings.HasPrefix(target, ".") {
		return true
	}
	// Windows drive-letter path (e.g. C:foo)
	return len(target) >= 2 && target[1] == ':' && ((target[0] >= 'a' && target[0] <= 'z') || (target[0] >= 'A' && target[0] <= 'Z'))
}

func registerResources(srv *mcp.Server, deps tools.Dependencies) {
	tools.RegisterResource(srv, deps, &mcp.Resource{
		URI:         "host://windows/open",
		Name:        "open-windows",
		Title:       "Open Desktop Windows",
		Description: "Live JSON list of visible top-level windows on the host desktop.",
		MIMEType:    "application/json",
	}, "resource:open_windows", "window_list", func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		wins, err := deps.Platform.ListWindows(ctx, "")
		if err != nil {
			return nil, err
		}
		b, err := json.MarshalIndent(wins, "", "  ")
		if err != nil {
			return nil, err
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{
				{URI: req.Params.URI, MIMEType: "application/json", Text: string(b)},
			},
		}, nil
	})
}
