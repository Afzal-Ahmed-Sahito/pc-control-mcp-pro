package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/auth"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/overlay"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/server"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/tray"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/tunnel"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var err error
	switch os.Args[1] {
	case "start":
		err = cmdStart(os.Args[2:])
	case "init":
		err = cmdInit(os.Args[2:])
	case "doctor":
		err = cmdDoctor(os.Args[2:])
	case "revoke":
		err = cmdRevoke(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Printf("pc-control-mcp-pro %s (%s/%s, %s)\n", server.Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
		return
	case "help", "-h", "--help":
		printUsage()
		return
	default:
		fmt.Fprintf(os.Stderr, "Unknown command %q\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	writeUsage(os.Stdout)
}

func writeUsage(w io.Writer) {
	fmt.Fprint(w, `pc-control-mcp-pro: Supercharged Computer-Use MCP Server for Gemini, Claude, Antigravity, and MCP Clients

Usage:
  pc-control-mcp-pro <command> [flags]

Commands:
  start      Start the MCP server (Streamable HTTP + OAuth 2.1, or local stdio)
  init       Generate a default config.yaml file
  doctor     Run diagnostics (OS, desktop session, shell, tunnels, config)
  revoke     Revoke all paired OAuth clients and active tokens
  version    Print version information

Quickstart (Gemini Web / Mobile App):
  pc-control-mcp-pro start --tunnel tailscale

Quickstart (Local Stdio: Gemini CLI / Claude Desktop / Cursor / Antigravity):
  pc-control-mcp-pro start --transport stdio
`)
}

func cmdStart(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to config.yaml")
	transport := fs.String("transport", "http", "Transport mode: http (Gemini App / remote) or stdio (local CLI/IDE)")
	host := fs.String("host", "", "Local bind host (default 127.0.0.1)")
	port := fs.Int("port", 0, "Local listen port (default 8765)")
	tunnelProv := fs.String("tunnel", "", "HTTPS tunnel provider: none, ngrok, cloudflared, or tailscale")
	ngrokDomain := fs.String("ngrok-domain", "", "Optional static ngrok domain")
	publicURL := fs.String("public-url", "", "External HTTPS base URL (when using your own tunnel/proxy)")
	profile := fs.String("profile", "", "Permission profile: full, balanced, or readonly")
	passphrase := fs.String("passphrase", "", "Optional consent passphrase (overrides random Pairing PIN; prefer PC_CONTROL_MCP_PASSPHRASE or config.yaml to avoid CLI exposure)")
	noOverlay := fs.Bool("no-overlay", false, "Disable the glowing screen-edge overlay (physical Esc brake stays active during tool calls)")
	noSmoothMouse := fs.Bool("no-smooth-mouse", false, "Disable smooth eased mouse animation (teleport cursor instantly)")
	autoYield := fs.Bool("auto-yield", false, "Automatically yield AI input when the user physically moves the mouse")
	enableTray := fs.Bool("tray", false, "Show system tray controls when supported by the platform")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments for start: %s", strings.Join(fs.Args(), " "))
	}

	portFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			portFlagSet = true
		}
	})

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *host != "" {
		cfg.Server.Host = *host
	}
	if portFlagSet {
		cfg.Server.Port = *port
	}
	if *tunnelProv != "" {
		cfg.Tunnel.Provider = strings.ToLower(strings.TrimSpace(*tunnelProv))
	}
	if *ngrokDomain != "" {
		cfg.Tunnel.NgrokDomain = *ngrokDomain
	}
	if *publicURL != "" {
		cfg.Server.PublicURL = strings.TrimRight(strings.TrimSpace(*publicURL), "/")
	}
	if *profile != "" {
		cfg.Policy.Profile = strings.ToLower(strings.TrimSpace(*profile))
	}
	if *passphrase != "" {
		cfg.Auth.Passphrase = *passphrase
	}
	if *noOverlay {
		f := false
		cfg.UI.OverlayEnabled = &f
	}
	if *noSmoothMouse {
		f := false
		cfg.UI.SmoothMouse = &f
	}
	if *autoYield {
		t := true
		cfg.UI.HumanAutoYield = &t
	}
	if *enableTray {
		t := true
		cfg.UI.TrayEnabled = &t
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	plat := platform.New()
	defer plat.Close()
	_ = plat.InitDPI()
	plat.SetSmoothMouse(cfg.UI.SmoothMouseActive())
	plat.SetHumanAutoYield(cfg.UI.HumanAutoYieldActive())

	pol, err := policy.New(cfg.Policy)
	if err != nil {
		return err
	}
	defer pol.Close()

	cancelCtrl := tools.NewCancelController(3500 * time.Millisecond)

	ov := overlay.New(overlay.Options{
		Enabled:         cfg.UI.OverlayActive(),
		HideInCapture:   cfg.UI.HideOverlayInCapture,
		BorderColorHex:  cfg.UI.BorderColor,
		BorderThickness: cfg.UI.BorderThickness,
		IdleHideAfter:   time.Duration(cfg.UI.IdleHideSec) * time.Second,
		OnCancel: func() {
			cancelCtrl.Trigger()
		},
		IsActive: cancelCtrl.HasActive,
	})
	defer ov.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mode := strings.ToLower(strings.TrimSpace(*transport))
	reg := tools.NewRegistry()
	defer reg.Close()

	dataDirForDeps, _ := cfg.ResolveDataDir()
	buildMCPServer := func(pubURL string) *mcp.Server {
		return server.NewMCPServer(tools.Dependencies{
			Policy:    pol,
			Platform:  plat,
			Transport: mode,
			PublicURL: pubURL,
			DataDir:   dataDirForDeps,
			Cancel:    cancelCtrl,
			Registry:  reg,
			OnActivity: func(toolName, label string) {
				if toolName == "notify" {
					// Notifications typically signal the end of a task; drop the border right away.
					ov.Hide()
					return
				}
				if cfg.UI.OverlayMode == "all" || tools.IsGUITool(toolName) {
					ov.Pulse(label)
				} else {
					// Keep an already-active GUI overlay alive across mid-task shell/window lookups,
					// while keeping pure background tasks completely invisible.
					ov.Extend(label)
				}
			},
		})
	}

	if mode == "stdio" {
		mcpSrv := buildMCPServer(cfg.Server.PublicURL)
		if w, ok := plat.(interface{ Warmup() }); ok {
			w.Warmup()
		}
		err := server.RunStdio(ctx, mcpSrv)
		cancelCtrl.CancelActive()
		reg.Close()
		return err
	}
	if mode != "http" {
		return fmt.Errorf("unsupported --transport %q: must be http or stdio", mode)
	}

	dataDir, err := cfg.ResolveDataDir()
	if err != nil {
		return err
	}
	statePath := filepath.Join(dataDir, "oauth_state.dat")
	authStore, err := auth.NewStore(statePath)
	if err != nil {
		if errors.Is(err, auth.ErrCorruptState) {
			return fmt.Errorf("OAuth state at %s is unreadable or corrupted (%w); run `pc-control-mcp-pro revoke` to reset it", statePath, err)
		}
		return fmt.Errorf("load OAuth state at %s: %w", statePath, err)
	}
	authSrv, err := auth.NewServer(auth.Options{
		Config:        cfg.Auth,
		PolicyProfile: cfg.Policy.Profile,
		PublicURL:     cfg.Server.PublicURL,
		Store:         authStore,
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", cfg.ListenAddr())
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr(), err)
	}
	if w, ok := plat.(interface{ Warmup() }); ok {
		w.Warmup()
	}

	liveHandler := &swappableHandler{}
	httpSrv := &http.Server{
		Handler:           liveHandler,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	if cfg.Tunnel.Provider != "none" {
		fmt.Printf("Starting %s tunnel to %s...\n", cfg.Tunnel.Provider, ln.Addr().String())
		t, tErr := tunnel.Start(ctx, tunnel.Options{
			Provider:    cfg.Tunnel.Provider,
			LocalAddr:   ln.Addr().String(),
			NgrokDomain: cfg.Tunnel.NgrokDomain,
		})
		if tErr != nil {
			_ = httpSrv.Close()
			return tErr
		}
		defer t.Close()
		if cfg.Server.PublicURL == "" && t.PublicURL() != "" {
			cfg.Server.PublicURL = t.PublicURL()
			authSrv.SetPublicURL(t.PublicURL())
		}
	}

	// Construct the MCP server after tunnel discovery so Implementation.Icons
	// includes the live HTTPS /icon.png and /icon.svg URLs.
	mcpSrv := buildMCPServer(authSrv.PublicURL())
	liveHandler.Set(server.NewHTTPHandler(mcpSrv, authSrv, pol, server.HTTPHandlerOptions{
		OnPause: func(paused bool) {
			if paused {
				cancelCtrl.CancelActive()
			}
		},
	}))

	printBanner(cfg, ln.Addr().String(), authSrv)

	if cfg.UI.TrayActive() {
		dashURL := fmt.Sprintf("http://%s/ui", ln.Addr().String())
		trayIcon := tray.New(tray.Callbacks{
			IsPaused: pol.Paused,
			TogglePause: func() bool {
				next := !pol.Paused()
				pol.SetPaused(next)
				if next {
					cancelCtrl.CancelActive()
				}
				return next
			},
			OpenDashboard: func() {
				_ = plat.LaunchApp(context.Background(), dashURL, "", "")
			},
			CopyMCPURL: func() {
				u := authSrv.PublicURL()
				if u != "" {
					u += "/mcp"
				} else {
					u = fmt.Sprintf("http://%s/mcp", ln.Addr().String())
				}
				_ = plat.ClipboardSet(context.Background(), u)
			},
			CopyPIN: func() {
				pin, isPass := authSrv.PairingSecret()
				if !isPass && pin != "" {
					_ = plat.ClipboardSet(context.Background(), pin)
				}
			},
			Quit: stop,
		})
		defer trayIcon.Close()
	}

	return waitForHTTPShutdown(ctx, errCh, httpSrv, cancelCtrl, reg)
}

func waitForHTTPShutdown(ctx context.Context, errCh <-chan error, httpSrv *http.Server, cancelCtrl *tools.CancelController, reg *tools.Registry) error {
	select {
	case <-ctx.Done():
		fmt.Println("\nShutting down pc-control-mcp-pro...")
		if cancelCtrl != nil {
			cancelCtrl.CancelActive()
		}
		if reg != nil {
			reg.Close()
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			_ = httpSrv.Close()
			return err
		}
		return nil
	case serveErr := <-errCh:
		return serveErr
	}
}

type swappableHandler struct {
	h atomic.Pointer[http.Handler]
}

func (s *swappableHandler) Set(h http.Handler) {
	s.h.Store(&h)
}

func (s *swappableHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p := s.h.Load(); p != nil {
		(*p).ServeHTTP(w, r)
		return
	}
	http.Error(w, "server starting", http.StatusServiceUnavailable)
}

func printBanner(cfg *config.Config, listenAddr string, authSrv *auth.Server) {
	pub := authSrv.PublicURL()
	pin, isPass := authSrv.PairingSecret()

	fmt.Println()
	fmt.Printf("  pc-control-mcp-pro %s is running\n", server.Version)
	fmt.Println("  ──────────────────────────────────────────────────────────")
	fmt.Printf("  Policy Profile  : %s\n", cfg.Policy.Profile)
	fmt.Printf("  Local Dashboard : http://%s/ui\n", listenAddr)
	if pub != "" {
		fmt.Printf("  Public MCP URL  : %s/mcp\n", pub)
	} else {
		fmt.Printf("  Local MCP URL   : http://%s/mcp (expose via HTTPS tunnel for Gemini App)\n", listenAddr)
	}
	if isPass {
		fmt.Println("  Auth Gate       : Custom passphrase (from config/flag)")
	} else {
		fmt.Printf("  Pairing PIN     : %s  (enter on OAuth consent page)\n", pin)
	}
	if cfg.Policy.AuditLogPath != "" {
		fmt.Printf("  Audit Log       : %s\n", cfg.Policy.AuditLogPath)
	}
	fmt.Println("  ──────────────────────────────────────────────────────────")
	if pub != "" {
		fmt.Println("  In Gemini (gemini.google.com): Settings -> Connected Apps -> Custom apps")
		fmt.Printf("  Paste: %s/mcp\n", pub)
	}
	fmt.Println("  Press Ctrl+C to stop (instant kill-switch).")
	fmt.Println()
}

func cmdInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	output := fs.String("output", "", "Output config path (default: per-user application config directory)")
	force := fs.Bool("force", false, "Overwrite existing config file")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments for init: %s", strings.Join(fs.Args(), " "))
	}

	target := *output
	if target == "" {
		p, err := config.DefaultConfigPath()
		if err != nil {
			return err
		}
		target = p
	}
	if !*force {
		if _, err := os.Stat(target); err == nil {
			return fmt.Errorf("config already exists at %s (pass --force to overwrite)", target)
		}
	}
	if err := config.SaveDefaultTemplate(target); err != nil {
		return err
	}
	fmt.Printf("Created default configuration at %s\n", target)
	return nil
}

func doctorShellBins(goos string) []string {
	if goos == "windows" {
		return []string{"pwsh", "powershell.exe", "cmd.exe"}
	}
	return []string{"sh", "bash", "zsh", "pwsh"}
}

func doctorDesktopCheck(goos string, plat platform.Platform, out io.Writer) {
	if goos == "darwin" {
		fmt.Fprintln(out, "[WARN] macOS backend is currently stubbed (shell/fs only; GUI/window tools unsupported)")
		return
	}
	if err := plat.InitDPI(); err != nil {
		if goos == "linux" {
			fmt.Fprintf(out, "[WARN] X11 desktop session: %v\n", err)
		} else {
			fmt.Fprintf(out, "[WARN] DPI awareness: %v\n", err)
		}
		return
	}
	if goos == "linux" {
		displays, err := plat.ListDisplays(context.Background())
		if err != nil {
			fmt.Fprintf(out, "[WARN] X11 displays: %v\n", err)
		} else {
			fmt.Fprintf(out, "[OK]   X11 desktop session (%d display(s))\n", len(displays))
		}
		return
	}
	fmt.Fprintln(out, "[OK]   DPI awareness initialized")
}

func cmdDoctor(args []string) error {
	return runDoctor(args, os.Stdout, runtime.GOOS)
}

func runDoctor(args []string, out io.Writer, goos string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(out)
	cfgPath := fs.String("config", "", "Path to config.yaml")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments for doctor: %s", strings.Join(fs.Args(), " "))
	}

	failures := 0
	fmt.Fprintf(out, "pc-control-mcp-pro doctor (%s/%s)\n", goos, runtime.GOARCH)
	fmt.Fprintln(out, "----------------------------------------")

	plat := platform.New()
	defer plat.Close()
	doctorDesktopCheck(goos, plat, out)

	info, err := plat.SystemInfo(context.Background())
	if err != nil {
		fmt.Fprintf(out, "[FAIL] System info: %v\n", err)
		failures++
	} else {
		fmt.Fprintf(out, "[OK]   Host: %s (%d CPUs, %d MB RAM)\n", info.Hostname, info.NumCPU, info.TotalMemoryMB)
	}

	if _, err := plat.ClipboardGet(context.Background()); err != nil {
		fmt.Fprintf(out, "[WARN] Clipboard access: %v\n", err)
	} else {
		fmt.Fprintln(out, "[OK]   Clipboard accessible")
	}

	for _, shellBin := range doctorShellBins(goos) {
		if p, err := exec.LookPath(shellBin); err == nil {
			fmt.Fprintf(out, "[OK]   Shell available: %s (%s)\n", shellBin, p)
		}
	}

	foundTunnel := false
	for _, tBin := range []string{"ngrok", "cloudflared", "tailscale"} {
		if p, err := tunnel.FindBinary(tBin); err == nil {
			fmt.Fprintf(out, "[OK]   Tunnel available: %s (%s)\n", tBin, p)
			foundTunnel = true
		}
	}
	if !foundTunnel {
		fmt.Fprintln(out, "[WARN] No tunnel CLI found (install tailscale, cloudflared, or ngrok for remote Gemini App access)")
	}

	if goos == "windows" {
		fmt.Fprintln(out, "[OK]   Optional OCR available: Windows WinRT OCR (built-in Windows.Media.Ocr via PowerShell bridge)")
	} else if p, err := exec.LookPath("tesseract"); err == nil {
		fmt.Fprintf(out, "[OK]   Optional OCR available: tesseract (%s)\n", p)
	} else {
		fmt.Fprintln(out, "[INFO] Optional OCR: tesseract not found in PATH (ocr_click / screen_capture ocr=true on Linux requires tesseract)")
	}

	cfg, loadedFrom, err := config.LoadWithSource(*cfgPath)
	if err != nil {
		fmt.Fprintf(out, "[FAIL] Config: %v\n", err)
		failures++
	} else if loadedFrom != "" {
		fmt.Fprintf(out, "[OK]   Config valid (loaded from %s; profile=%s, listen=%s)\n", loadedFrom, cfg.Policy.Profile, cfg.ListenAddr())
	} else {
		fmt.Fprintf(out, "[OK]   Config valid (built-in defaults; profile=%s, listen=%s)\n", cfg.Policy.Profile, cfg.ListenAddr())
	}

	var dataDir string
	if cfg != nil {
		dataDir, err = cfg.ResolveDataDir()
	} else {
		dataDir, err = config.DataDir()
	}
	if err != nil {
		fmt.Fprintf(out, "[FAIL] OAuth store: %v\n", err)
		failures++
	} else {
		statePath := filepath.Join(dataDir, "oauth_state.dat")
		if st, stErr := auth.NewStore(statePath); stErr != nil {
			fmt.Fprintf(out, "[FAIL] OAuth store: %v\n", stErr)
			failures++
		} else {
			c, a, r := st.Stats()
			fmt.Fprintf(out, "[OK]   OAuth store: %d clients, %d access tokens, %d refresh tokens\n", c, a, r)
		}
	}

	if failures > 0 {
		return fmt.Errorf("doctor found %d failing check(s)", failures)
	}
	return nil
}

func revokeViaRunningDaemon(listenAddr string) (handled bool, err error) {
	client := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequest(http.MethodPost, "http://"+listenAddr+"/api/revoke", nil)
	if err != nil {
		return false, nil
	}
	req.Header.Set("X-Requested-With", "pc-control-mcp-pro")
	resp, err := client.Do(req)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return true, fmt.Errorf("running daemon returned HTTP %d on /api/revoke", resp.StatusCode)
	}
	return true, nil
}

func cmdRevoke(args []string) error {
	fs := flag.NewFlagSet("revoke", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "Path to config.yaml")
	host := fs.String("host", "", "Local bind host of running daemon (default from config)")
	port := fs.Int("port", 0, "Local listen port of running daemon (default from config)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments for revoke: %s", strings.Join(fs.Args(), " "))
	}

	portFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "port" {
			portFlagSet = true
		}
	})

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		if *cfgPath != "" {
			return err
		}
		cfg = config.DefaultConfig()
	}
	if *host != "" {
		cfg.Server.Host = strings.TrimSpace(*host)
	}
	if portFlagSet {
		cfg.Server.Port = *port
	}
	if !config.IsLoopbackHost(cfg.Server.Host) {
		return fmt.Errorf("invalid --host %q: must be a loopback address (127.0.0.1, localhost, or ::1)", cfg.Server.Host)
	}
	if cfg.Server.Port < 1 || cfg.Server.Port > 65535 {
		return fmt.Errorf("invalid --port %d: must be 1-65535", cfg.Server.Port)
	}

	if handled, err := revokeViaRunningDaemon(cfg.ListenAddr()); handled {
		if err != nil {
			return err
		}
		fmt.Println("All OAuth tokens and dynamically registered clients have been revoked (active daemon updated).")
		return nil
	}

	dir, err := cfg.ResolveDataDir()
	if err != nil {
		return err
	}
	statePath := filepath.Join(dir, "oauth_state.dat")
	st, err := auth.NewStore(statePath)
	if err != nil {
		if !errors.Is(err, auth.ErrCorruptState) {
			return err
		}
		backupPath := fmt.Sprintf("%s.corrupt-%d", statePath, time.Now().Unix())
		if renErr := os.Rename(statePath, backupPath); renErr == nil {
			fmt.Fprintf(os.Stderr, "Warning: OAuth state at %s was corrupted (%v); quarantined to %s and resetting store.\n", statePath, err, backupPath)
		} else {
			if remErr := os.Remove(statePath); remErr != nil && !errors.Is(remErr, os.ErrNotExist) {
				return fmt.Errorf("remove corrupt OAuth state %s: %w", statePath, remErr)
			}
			fmt.Fprintf(os.Stderr, "Warning: OAuth state at %s was corrupted (%v); removed and resetting store.\n", statePath, err)
		}
		st, err = auth.NewStore(statePath)
		if err != nil {
			return err
		}
	}
	if err := st.RevokeAll(); err != nil {
		return err
	}
	fmt.Println("All OAuth tokens and dynamically registered clients have been revoked.")
	return nil
}
