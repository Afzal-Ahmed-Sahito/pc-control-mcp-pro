package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	AppName = "pc-control-mcp-pro"

	ProfileFull     = "full"
	ProfileBalanced = "balanced"
	ProfileReadOnly = "readonly"
)

// Config holds all runtime configuration for pc-control-mcp-pro.
type Config struct {
	Server ServerConfig `yaml:"server"`
	Tunnel TunnelConfig `yaml:"tunnel"`
	Auth   AuthConfig   `yaml:"auth"`
	Policy PolicyConfig `yaml:"policy"`
	UI     UIConfig     `yaml:"ui"`
}

// UIConfig configures optional desktop overlay, system tray, smooth mouse animation, and human auto-yield.
type UIConfig struct {
	OverlayEnabled       *bool  `yaml:"overlay_enabled"`
	OverlayMode          string `yaml:"overlay_mode"` // "gui" (default) or "all"
	HideOverlayInCapture bool   `yaml:"hide_overlay_in_capture"`
	SmoothMouse          *bool  `yaml:"smooth_mouse"`
	HumanAutoYield       *bool  `yaml:"human_auto_yield"`
	TrayEnabled          *bool  `yaml:"tray_enabled"`
	BorderColor          string `yaml:"border_color"`
	BorderThickness      int    `yaml:"border_thickness"`
	IdleHideSec          int    `yaml:"idle_hide_sec"`
}

// HumanAutoYieldActive returns whether manual physical mouse movement pauses AI input (defaults true).
func (u UIConfig) HumanAutoYieldActive() bool {
	if u.HumanAutoYield == nil {
		return true
	}
	return *u.HumanAutoYield
}

// TrayActive returns whether the system tray icon is enabled (defaults false unless --tray or config).
func (u UIConfig) TrayActive() bool {
	if u.TrayEnabled == nil {
		return false
	}
	return *u.TrayEnabled
}

// OverlayActive returns whether the visual screen-edge overlay is enabled (defaults true).
func (u UIConfig) OverlayActive() bool {
	if u.OverlayEnabled == nil {
		return true
	}
	return *u.OverlayEnabled
}

// SmoothMouseActive returns whether smooth eased cursor movement is enabled (defaults false for maximum speed).
func (u UIConfig) SmoothMouseActive() bool {
	if u.SmoothMouse == nil {
		return false
	}
	return *u.SmoothMouse
}

// ServerConfig configures the local HTTP listener and external base URL.
type ServerConfig struct {
	Host      string `yaml:"host"`
	Port      int    `yaml:"port"`
	PublicURL string `yaml:"public_url"`
}

// TunnelConfig configures optional automatic HTTPS tunnel launching.
type TunnelConfig struct {
	Provider    string `yaml:"provider"`     // "none", "ngrok", "cloudflared", "tailscale"
	NgrokDomain string `yaml:"ngrok_domain"` // optional custom/static ngrok domain
}

// AuthConfig configures the embedded OAuth 2.1 server.
type AuthConfig struct {
	Passphrase         string `yaml:"passphrase"`
	AccessTokenTTL     string `yaml:"access_token_ttl"`
	RefreshTokenTTL    string `yaml:"refresh_token_ttl"`
	AllowDCR           bool   `yaml:"allow_dcr"`
	StaticClientID     string `yaml:"static_client_id"`
	StaticClientSecret string `yaml:"static_client_secret"`
	DataDir            string `yaml:"data_dir"`
}

// PolicyConfig configures safety guardrails, limits, and auditing.
type PolicyConfig struct {
	Profile                string   `yaml:"profile"`
	RateLimitPerMin        int      `yaml:"rate_limit_per_min"`
	DefaultShellTimeoutSec int      `yaml:"default_shell_timeout_sec"`
	MaxOutputBytes         int      `yaml:"max_output_bytes"`
	DisabledTools          []string `yaml:"disabled_tools"`
	AllowedPaths           []string `yaml:"allowed_paths"`
	DeniedPaths            []string `yaml:"denied_paths"`
	AuditLogPath           string   `yaml:"audit_log_path"`
}

// DataDir returns the platform-appropriate application data directory.
func DataDir() (string, error) {
	if runtime.GOOS == "windows" {
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			return filepath.Join(localAppData, AppName), nil
		}
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(cfgDir, AppName), nil
}

// DefaultConfigPath returns the default config.yaml path.
func DefaultConfigPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.yaml"), nil
}

// DefaultConfig returns sensible production defaults with full control enabled.
func DefaultConfig() *Config {
	t := true
	f := false
	return &Config{
		Server: ServerConfig{
			Host: "127.0.0.1",
			Port: 8765,
		},
		Tunnel: TunnelConfig{
			Provider: "none",
		},
		Auth: AuthConfig{
			AccessTokenTTL:  "15m",
			RefreshTokenTTL: "720h",
			AllowDCR:        true,
		},
		Policy: PolicyConfig{
			Profile:                ProfileFull,
			RateLimitPerMin:        120,
			DefaultShellTimeoutSec: 60,
			MaxOutputBytes:         32768,
		},
		UI: UIConfig{
			OverlayEnabled:       &t,
			OverlayMode:          "gui",
			HideOverlayInCapture: true,
			SmoothMouse:          &f,
			HumanAutoYield:       &t,
			TrayEnabled:          &f,
			BorderColor:          "#1D6BF3",
			BorderThickness:      10,
			IdleHideSec:          7,
		},
	}
}

// ResolveDataDir returns the configured auth.data_dir when set, or the default platform DataDir.
func (c *Config) ResolveDataDir() (string, error) {
	if c != nil {
		if custom := strings.TrimSpace(c.Auth.DataDir); custom != "" {
			return filepath.Clean(custom), nil
		}
	}
	return DataDir()
}

// Load reads configuration from path (if it exists), applies defaults and env overrides, and validates it.
// When path is explicitly specified and does not exist, Load returns an error instead of falling back to defaults.
func Load(path string) (*Config, error) {
	cfg, _, err := LoadWithSource(path)
	return cfg, err
}

// LoadWithSource reads configuration like Load and also returns the file path that was loaded
// (or empty string when built-in defaults were used).
func LoadWithSource(path string) (*Config, string, error) {
	cfg := DefaultConfig()
	loadedFrom := ""

	explicitPath := strings.TrimSpace(path) != ""
	if !explicitPath {
		defaultPath, err := DefaultConfigPath()
		if err == nil {
			if _, statErr := os.Stat(defaultPath); statErr == nil {
				path = defaultPath
			}
		}
	}

	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			if explicitPath || !errors.Is(err, os.ErrNotExist) {
				return nil, "", fmt.Errorf("read config %q: %w", path, err)
			}
		} else {
			loadedFrom = path
			if len(bytes.TrimSpace(data)) > 0 {
				dec := yaml.NewDecoder(bytes.NewReader(data))
				dec.KnownFields(true)
				if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
					return nil, "", fmt.Errorf("parse config %q: %w", path, err)
				}
			}
		}
	}

	if err := cfg.applyEnvOverrides(); err != nil {
		return nil, "", err
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, "", err
	}
	return cfg, loadedFrom, nil
}

// DefaultYAML returns a clean, commented default config.yaml template matching DefaultConfig.
func DefaultYAML() string {
	return `# pc-control-mcp-pro configuration
# Copy to %LOCALAPPDATA%\pc-control-mcp-pro\config.yaml on Windows
# or ~/.config/pc-control-mcp-pro/config.yaml on Linux (or pass --config path/to/config.yaml)

server:
  # Local bind address. Always keep on loopback (127.0.0.1) and expose via an HTTPS tunnel.
  host: "127.0.0.1"
  port: 8765
  # Optional fixed public HTTPS URL (e.g., from a permanent Cloudflare Tunnel or reverse proxy).
  # Leave empty when using --tunnel tailscale, --tunnel ngrok, or --tunnel cloudflared (auto-detected).
  public_url: ""

tunnel:
  # Auto-launch tunnel provider: "none", "ngrok", "cloudflared", or "tailscale"
  provider: "none"
  # Optional fixed ngrok domain (e.g., "my-pc.ngrok-free.app") if you have one claimed.
  ngrok_domain: ""

auth:
  # Optional persistent passphrase required on the OAuth consent page.
  # If empty, a fresh random 6-digit Pairing PIN is generated on every start.
  passphrase: ""
  # Access token lifetime (short-lived, automatically refreshed via rotating refresh tokens)
  access_token_ttl: "15m"
  # Refresh token lifetime
  refresh_token_ttl: "720h"
  # Allow RFC 7591 Dynamic Client Registration (required for Gemini web/mobile Connected Apps)
  allow_dcr: true
  # Optional static OAuth client credentials (if using Gemini's Advanced OAuth fields)
  static_client_id: ""
  static_client_secret: ""
  # Optional custom state directory for oauth_state.dat and default audit.jsonl (or PC_CONTROL_MCP_DATA_DIR)
  data_dir: ""

policy:
  # Permission profile: "full" | "balanced" | "readonly"
  # "full" is the built-in default for complete personal automation; use "balanced" for safer everyday use.
  profile: "full"
  # Maximum tool calls per minute (0 = unlimited)
  rate_limit_per_min: 120
  # Default shell command timeout in seconds
  default_shell_timeout_sec: 60
  # Maximum shell output bytes returned inline before truncating and spilling to a temp file
  max_output_bytes: 32768
  # Optional list of disabled tool names
  disabled_tools: []
  # Optional path restrictions (empty = unrestricted in "full" profile)
  allowed_paths: []
  denied_paths: []
  # Audit log path (empty = default audit.jsonl inside data directory)
  audit_log_path: ""

ui:
  # Show a glowing click-through screen border while an MCP client controls your PC
  overlay_enabled: true
  # When to show the overlay: "gui" (only during screen/mouse/keyboard/UI tools, default) or "all" (every tool call)
  overlay_mode: "gui"
  # Hide the glowing inset border and status bar from screenshots and screen recordings (default true)
  hide_overlay_in_capture: true
  # Smoothly animate mouse movement instead of teleporting the cursor (default false for maximum speed)
  smooth_mouse: false
  # Automatically yield control if the user physically moves the mouse (>45 px) during AI input (default true)
  human_auto_yield: true
  # Show a Windows system tray icon in the taskbar (or pass --tray)
  tray_enabled: false
  # Hex color for the glowing inset border (default cobalt blue)
  border_color: "#1D6BF3"
  # Glow edge thickness setting (effective range 7 to 14; clamped internally to 28 to 56 px)
  border_thickness: 10
  # Seconds of inactivity before automatically hiding the overlay
  idle_hide_sec: 7
`
}

// SaveDefaultTemplate writes the commented default config.yaml template to path.
func SaveDefaultTemplate(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	if err := os.WriteFile(path, []byte(DefaultYAML()), 0o600); err != nil {
		return fmt.Errorf("write config %q: %w", path, err)
	}
	return nil
}

// Save writes cfg as YAML to path, creating parent directories if needed.
func Save(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("write config %q: %w", path, err)
	}
	return nil
}

func firstEnv(primary, fallback string) (string, string) {
	if v := strings.TrimSpace(os.Getenv(primary)); v != "" {
		return v, primary
	}
	if v := strings.TrimSpace(os.Getenv(fallback)); v != "" {
		return v, fallback
	}
	return "", ""
}

func (c *Config) applyEnvOverrides() error {
	if v, _ := firstEnv("PC_CONTROL_MCP_HOST", "GEMINI_PC_MCP_HOST"); v != "" {
		c.Server.Host = v
	}
	if v, name := firstEnv("PC_CONTROL_MCP_PORT", "GEMINI_PC_MCP_PORT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("invalid %s %q: must be an integer", name, v)
		}
		c.Server.Port = p
	}
	if v, _ := firstEnv("PC_CONTROL_MCP_PUBLIC_URL", "GEMINI_PC_MCP_PUBLIC_URL"); v != "" {
		c.Server.PublicURL = v
	}
	if v, _ := firstEnv("PC_CONTROL_MCP_TUNNEL", "GEMINI_PC_MCP_TUNNEL"); v != "" {
		c.Tunnel.Provider = v
	}
	if v, _ := firstEnv("PC_CONTROL_MCP_PASSPHRASE", "GEMINI_PC_MCP_PASSPHRASE"); v != "" {
		c.Auth.Passphrase = v
	}
	if v, _ := firstEnv("PC_CONTROL_MCP_PROFILE", "GEMINI_PC_MCP_PROFILE"); v != "" {
		c.Policy.Profile = v
	}
	if v, _ := firstEnv("PC_CONTROL_MCP_DATA_DIR", "GEMINI_PC_MCP_DATA_DIR"); v != "" {
		c.Auth.DataDir = v
	}
	return nil
}

func (c *Config) applyDefaults() {
	c.Server.Host = strings.TrimSpace(c.Server.Host)
	if c.Server.Host == "" {
		c.Server.Host = "127.0.0.1"
	}
	if c.Server.Port == 0 {
		c.Server.Port = 8765
	}
	c.Server.PublicURL = strings.TrimRight(strings.TrimSpace(c.Server.PublicURL), "/")
	c.Tunnel.NgrokDomain = strings.TrimSpace(c.Tunnel.NgrokDomain)
	if c.Tunnel.Provider == "" {
		c.Tunnel.Provider = "none"
	}
	c.Tunnel.Provider = strings.ToLower(strings.TrimSpace(c.Tunnel.Provider))
	if c.Auth.AccessTokenTTL == "" {
		c.Auth.AccessTokenTTL = "15m"
	}
	if c.Auth.RefreshTokenTTL == "" {
		c.Auth.RefreshTokenTTL = "720h"
	}
	c.Auth.DataDir = strings.TrimSpace(c.Auth.DataDir)
	if c.Policy.Profile == "" {
		c.Policy.Profile = ProfileFull
	}
	c.Policy.Profile = strings.ToLower(strings.TrimSpace(c.Policy.Profile))
	if c.Policy.DefaultShellTimeoutSec <= 0 {
		c.Policy.DefaultShellTimeoutSec = 60
	}
	if c.Policy.MaxOutputBytes <= 0 {
		c.Policy.MaxOutputBytes = 32768
	}
	if c.Policy.AuditLogPath == "" {
		if dir, err := c.ResolveDataDir(); err == nil {
			c.Policy.AuditLogPath = filepath.Join(dir, "audit.jsonl")
		}
	}
	if c.UI.OverlayMode == "" {
		c.UI.OverlayMode = "gui"
	}
	c.UI.OverlayMode = strings.ToLower(strings.TrimSpace(c.UI.OverlayMode))
	if c.UI.BorderColor == "" {
		c.UI.BorderColor = "#1D6BF3"
	}
	if c.UI.BorderThickness <= 0 {
		c.UI.BorderThickness = 10
	}
	if c.UI.IdleHideSec <= 0 {
		c.UI.IdleHideSec = 7
	}
}

var ngrokDomainRx = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)

// IsLoopbackHost reports whether raw is a loopback hostname or IP address.
func IsLoopbackHost(raw string) bool {
	h := strings.ToLower(strings.Trim(strings.TrimSpace(raw), "[]"))
	if h == "localhost" || h == "127.0.0.1" || h == "::1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func validateDataDir(raw string) error {
	if strings.ContainsAny(raw, "\x00\r\n") {
		return fmt.Errorf("invalid auth.data_dir %q: contains control characters", raw)
	}
	if strings.HasPrefix(raw, `\\.\`) || strings.HasPrefix(raw, "//./") {
		return fmt.Errorf("invalid auth.data_dir %q: device paths are not allowed", raw)
	}
	if _, err := filepath.Abs(raw); err != nil {
		return fmt.Errorf("invalid auth.data_dir %q: %w", raw, err)
	}
	if info, err := os.Stat(raw); err == nil && !info.IsDir() {
		return fmt.Errorf("invalid auth.data_dir %q: path exists and is not a directory", raw)
	}
	return nil
}

// Validate checks configuration values for safety and correctness.
func (c *Config) Validate() error {
	if !IsLoopbackHost(c.Server.Host) {
		return fmt.Errorf("invalid server.host %q: must be a loopback address (127.0.0.1, localhost, or ::1)", c.Server.Host)
	}
	if c.Server.Port < 1 || c.Server.Port > 65535 {
		return fmt.Errorf("invalid server.port %d: must be 1-65535", c.Server.Port)
	}
	if c.Server.PublicURL != "" {
		u, err := url.Parse(c.Server.PublicURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("invalid server.public_url %q: must be a clean http(s) base URL", c.Server.PublicURL)
		}
	}
	switch c.Tunnel.Provider {
	case "none", "ngrok", "cloudflared", "tailscale":
	default:
		return fmt.Errorf("invalid tunnel.provider %q: must be none, ngrok, cloudflared, or tailscale", c.Tunnel.Provider)
	}
	if c.Tunnel.NgrokDomain != "" {
		if len(c.Tunnel.NgrokDomain) > 253 || !ngrokDomainRx.MatchString(c.Tunnel.NgrokDomain) {
			return fmt.Errorf("invalid tunnel.ngrok_domain %q: must be a valid hostname", c.Tunnel.NgrokDomain)
		}
	}
	switch c.Policy.Profile {
	case ProfileFull, ProfileBalanced, ProfileReadOnly:
	default:
		return fmt.Errorf("invalid policy.profile %q: must be full, balanced, or readonly", c.Policy.Profile)
	}
	if _, err := c.AccessTokenDuration(); err != nil {
		return fmt.Errorf("invalid auth.access_token_ttl: %w", err)
	}
	if _, err := c.RefreshTokenDuration(); err != nil {
		return fmt.Errorf("invalid auth.refresh_token_ttl: %w", err)
	}
	if c.Auth.DataDir != "" {
		if err := validateDataDir(c.Auth.DataDir); err != nil {
			return err
		}
	}
	if c.Policy.RateLimitPerMin < 0 {
		return fmt.Errorf("invalid policy.rate_limit_per_min %d: must be >= 0", c.Policy.RateLimitPerMin)
	}
	switch c.UI.OverlayMode {
	case "gui", "all":
	default:
		return fmt.Errorf("invalid ui.overlay_mode %q: must be gui or all", c.UI.OverlayMode)
	}
	return nil
}

// AccessTokenDuration parses auth.access_token_ttl.
func (c *Config) AccessTokenDuration() (time.Duration, error) {
	d, err := time.ParseDuration(c.Auth.AccessTokenTTL)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("must be a positive duration (got %q)", c.Auth.AccessTokenTTL)
	}
	return d, nil
}

// RefreshTokenDuration parses auth.refresh_token_ttl.
func (c *Config) RefreshTokenDuration() (time.Duration, error) {
	d, err := time.ParseDuration(c.Auth.RefreshTokenTTL)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("must be a positive duration (got %q)", c.Auth.RefreshTokenTTL)
	}
	return d, nil
}

// ListenAddr returns host:port properly formatted for IPv4, hostnames, and IPv6.
func (c *Config) ListenAddr() string {
	host := strings.Trim(strings.TrimSpace(c.Server.Host), "[]")
	return net.JoinHostPort(host, strconv.Itoa(c.Server.Port))
}
