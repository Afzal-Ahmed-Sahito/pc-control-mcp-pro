package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadExampleConfig(t *testing.T) {
	examplePath := filepath.Join("..", "..", "config.example.yaml")
	cfg, err := Load(examplePath)
	if err != nil {
		t.Fatalf("Load(%s): %v", examplePath, err)
	}
	if cfg.Server.Host != "127.0.0.1" || cfg.Server.Port != 8765 {
		t.Fatalf("unexpected server config: %+v", cfg.Server)
	}
	if cfg.UI.BorderColor != "#1D6BF3" {
		t.Fatalf("expected unified default BorderColor #1D6BF3, got %q", cfg.UI.BorderColor)
	}
	def := DefaultConfig()
	if cfg.UI.SmoothMouseActive() != def.UI.SmoothMouseActive() ||
		cfg.UI.HumanAutoYieldActive() != def.UI.HumanAutoYieldActive() ||
		cfg.UI.HideOverlayInCapture != def.UI.HideOverlayInCapture {
		t.Fatalf("config.example.yaml UI defaults drifted from DefaultConfig(): example=(smooth=%v yield=%v hide=%v) default=(smooth=%v yield=%v hide=%v)",
			cfg.UI.SmoothMouseActive(), cfg.UI.HumanAutoYieldActive(), cfg.UI.HideOverlayInCapture,
			def.UI.SmoothMouseActive(), def.UI.HumanAutoYieldActive(), def.UI.HideOverlayInCapture)
	}
}

func TestLoadMissingExplicitPathFails(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist.yaml")
	if _, err := Load(missing); err == nil {
		t.Fatal("expected error when explicit --config file does not exist")
	}
}

func TestLoadUnknownFieldRejected(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.yaml")
	content := "policy:\n  denied_path:\n    - /secret\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("expected unknown YAML field to be rejected")
	}
}

func TestLoadEmptyFileUsesDefaults(t *testing.T) {
	p := filepath.Join(t.TempDir(), "empty.yaml")
	if err := os.WriteFile(p, []byte("# comment only\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load empty yaml: %v", err)
	}
	if cfg.UI.BorderColor != "#1D6BF3" {
		t.Fatalf("BorderColor = %q, want #1D6BF3", cfg.UI.BorderColor)
	}
	if !cfg.UI.OverlayActive() || cfg.UI.SmoothMouseActive() || !cfg.UI.HumanAutoYieldActive() || !cfg.UI.HideOverlayInCapture || cfg.UI.TrayActive() {
		t.Fatalf("unexpected UI defaults: overlay=%v smooth=%v yield=%v hide=%v tray=%v",
			cfg.UI.OverlayActive(), cfg.UI.SmoothMouseActive(), cfg.UI.HumanAutoYieldActive(), cfg.UI.HideOverlayInCapture, cfg.UI.TrayActive())
	}
}

func TestLoadEnvOverridesAndInvalidPort(t *testing.T) {
	p := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := Save(p, DefaultConfig()); err != nil {
		t.Fatalf("Save: %v", err)
	}

	t.Setenv("GEMINI_PC_MCP_HOST", "localhost")
	t.Setenv("GEMINI_PC_MCP_PORT", "9090")
	t.Setenv("GEMINI_PC_MCP_PUBLIC_URL", "https://pc.example.com/")
	t.Setenv("GEMINI_PC_MCP_TUNNEL", "cloudflared")
	t.Setenv("GEMINI_PC_MCP_PASSPHRASE", "secret-pass")
	t.Setenv("GEMINI_PC_MCP_PROFILE", "readonly")

	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load with env: %v", err)
	}
	if cfg.Server.Host != "localhost" || cfg.Server.Port != 9090 || cfg.Server.PublicURL != "https://pc.example.com" ||
		cfg.Tunnel.Provider != "cloudflared" || cfg.Auth.Passphrase != "secret-pass" || cfg.Policy.Profile != ProfileReadOnly {
		t.Fatalf("unexpected env-overridden config: %+v", cfg)
	}

	t.Setenv("GEMINI_PC_MCP_PORT", "not-a-number")
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "GEMINI_PC_MCP_PORT") {
		t.Fatalf("expected invalid GEMINI_PC_MCP_PORT error, got %v", err)
	}
}

func TestValidateConstraints(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "::1", "[::1]", "127.0.0.2"} {
		cfg := DefaultConfig()
		cfg.Server.Host = host
		if err := cfg.Validate(); err != nil {
			t.Errorf("expected loopback host %q to pass, got %v", host, err)
		}
	}
	for _, host := range []string{"0.0.0.0", "::", "192.168.1.5", "example.com", ""} {
		cfg := DefaultConfig()
		cfg.Server.Host = host
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected non-loopback host %q to fail validation", host)
		}
	}

	for _, dom := range []string{"my-pc.ngrok-free.app", "sub.example.com", ""} {
		cfg := DefaultConfig()
		cfg.Tunnel.NgrokDomain = dom
		if err := cfg.Validate(); err != nil {
			t.Errorf("expected ngrok_domain %q to pass, got %v", dom, err)
		}
	}
	for _, dom := range []string{"--config=evil", "-flag", "bad domain", "a..b", "bad/path"} {
		cfg := DefaultConfig()
		cfg.Tunnel.NgrokDomain = dom
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected invalid ngrok_domain %q to fail validation", dom)
		}
	}

	for _, u := range []string{"https://my-pc.ts.net", "http://127.0.0.1:8765", ""} {
		cfg := DefaultConfig()
		cfg.Server.PublicURL = u
		if err := cfg.Validate(); err != nil {
			t.Errorf("expected public_url %q to pass, got %v", u, err)
		}
	}
	for _, u := range []string{"javascript:alert(1)", "https://user:pass@host", "https://host?q=1", "https://host#frag", "ftp://host"} {
		cfg := DefaultConfig()
		cfg.Server.PublicURL = u
		if err := cfg.Validate(); err == nil {
			t.Errorf("expected invalid public_url %q to fail validation", u)
		}
	}

	badCases := []func(*Config){
		func(c *Config) { c.Server.Port = 0 },
		func(c *Config) { c.Server.Port = 70000 },
		func(c *Config) { c.Tunnel.Provider = "invalid" },
		func(c *Config) { c.Policy.Profile = "admin" },
		func(c *Config) { c.Auth.AccessTokenTTL = "-5m" },
		func(c *Config) { c.Auth.RefreshTokenTTL = "0s" },
		func(c *Config) { c.Policy.RateLimitPerMin = -1 },
		func(c *Config) { c.UI.OverlayMode = "none" },
	}
	for i, mutate := range badCases {
		cfg := DefaultConfig()
		mutate(cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("badCase[%d] unexpectedly passed Validate", i)
		}
	}
}

func TestListenAddrFormatting(t *testing.T) {
	tests := []struct {
		host string
		port int
		want string
	}{
		{"127.0.0.1", 8765, "127.0.0.1:8765"},
		{"localhost", 9000, "localhost:9000"},
		{"::1", 8765, "[::1]:8765"},
		{"[::1]", 8765, "[::1]:8765"},
	}
	for _, tc := range tests {
		cfg := DefaultConfig()
		cfg.Server.Host = tc.host
		cfg.Server.Port = tc.port
		if got := cfg.ListenAddr(); got != tc.want {
			t.Errorf("ListenAddr(%q, %d) = %q, want %q", tc.host, tc.port, got, tc.want)
		}
	}
}

func TestDefaultConfigTrayEnabledNonNilAndTemplateYAML(t *testing.T) {
	cfg := DefaultConfig()
	if cfg.UI.TrayEnabled == nil {
		t.Fatal("DefaultConfig().UI.TrayEnabled must not be nil")
	}
	if *cfg.UI.TrayEnabled {
		t.Fatal("DefaultConfig().UI.TrayEnabled should default to false")
	}

	rawPath := filepath.Join(t.TempDir(), "marshaled.yaml")
	if err := Save(rawPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	marshaled, err := os.ReadFile(rawPath)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(marshaled), "tray_enabled: null") {
		t.Fatalf("Save emitted tray_enabled: null:\n%s", string(marshaled))
	}

	tplPath := filepath.Join(t.TempDir(), "nested", "config.yaml")
	if err := SaveDefaultTemplate(tplPath); err != nil {
		t.Fatalf("SaveDefaultTemplate: %v", err)
	}
	tplBytes, err := os.ReadFile(tplPath)
	if err != nil {
		t.Fatalf("ReadFile template: %v", err)
	}
	tpl := string(tplBytes)
	if !strings.Contains(tpl, "# pc-control-mcp-pro configuration") ||
		!strings.Contains(tpl, "tray_enabled: false") ||
		!strings.Contains(tpl, "smooth_mouse: false") ||
		!strings.Contains(tpl, "human_auto_yield: true") ||
		!strings.Contains(tpl, "hide_overlay_in_capture: true") ||
		!strings.Contains(tpl, `data_dir: ""`) {
		t.Fatalf("unexpected DefaultYAML template:\n%s", tpl)
	}
	if strings.ContainsAny(tpl, "\u2014\u2013") {
		t.Fatal("DefaultYAML template must not contain em/en dashes")
	}
	loaded, from, err := LoadWithSource(tplPath)
	if err != nil {
		t.Fatalf("LoadWithSource(template): %v", err)
	}
	if from != tplPath {
		t.Fatalf("loadedFrom = %q, want %q", from, tplPath)
	}
	if loaded.UI.TrayEnabled == nil || *loaded.UI.TrayEnabled {
		t.Fatalf("expected TrayEnabled=false from template, got %v", loaded.UI.TrayEnabled)
	}
}

func TestAuthDataDirAndEnvOverride(t *testing.T) {
	customDir := filepath.Join(t.TempDir(), "isolated-state")
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	yamlBody := "auth:\n  data_dir: " + `"` + filepath.ToSlash(customDir) + `"` + "\n"
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load with auth.data_dir: %v", err)
	}
	gotDir, err := cfg.ResolveDataDir()
	if err != nil {
		t.Fatalf("ResolveDataDir: %v", err)
	}
	if gotDir != filepath.Clean(customDir) {
		t.Fatalf("ResolveDataDir() = %q, want %q", gotDir, filepath.Clean(customDir))
	}
	wantAudit := filepath.Join(filepath.Clean(customDir), "audit.jsonl")
	if cfg.Policy.AuditLogPath != wantAudit {
		t.Fatalf("AuditLogPath = %q, want %q", cfg.Policy.AuditLogPath, wantAudit)
	}

	// Env override takes precedence over YAML auth.data_dir.
	envDir := filepath.Join(t.TempDir(), "env-state")
	t.Setenv("GEMINI_PC_MCP_DATA_DIR", envDir)
	cfg2, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load with GEMINI_PC_MCP_DATA_DIR: %v", err)
	}
	gotDir2, err := cfg2.ResolveDataDir()
	if err != nil || gotDir2 != filepath.Clean(envDir) {
		t.Fatalf("ResolveDataDir() with env = (%q, %v), want %q", gotDir2, err, filepath.Clean(envDir))
	}

	// Validation rejects invalid auth.data_dir values.
	regularFile := filepath.Join(t.TempDir(), "not-a-dir.txt")
	if err := os.WriteFile(regularFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"bad\x00dir",
		"bad\ndir",
		`\\.\CON`,
		"//./CON",
		regularFile,
	} {
		c := DefaultConfig()
		c.Auth.DataDir = bad
		if err := c.Validate(); err == nil {
			t.Errorf("expected invalid auth.data_dir %q to fail Validate", bad)
		}
	}
}

func TestDataDirDefaultConfigPathAndLoadWithSource(t *testing.T) {
	tmpAppData := t.TempDir()
	t.Setenv("LOCALAPPDATA", tmpAppData)
	t.Setenv("XDG_CONFIG_HOME", tmpAppData)
	t.Setenv("HOME", tmpAppData)

	dir, err := DataDir()
	if err != nil || !strings.HasSuffix(dir, AppName) {
		t.Fatalf("DataDir() = (%q, %v)", dir, err)
	}
	defPath, err := DefaultConfigPath()
	if err != nil || filepath.Base(defPath) != "config.yaml" {
		t.Fatalf("DefaultConfigPath() = (%q, %v)", defPath, err)
	}

	// No default file yet -> built-in defaults (loadedFrom == "").
	cfg, from, err := LoadWithSource("")
	if err != nil {
		t.Fatalf("LoadWithSource empty: %v", err)
	}
	if from != "" {
		t.Fatalf("expected empty loadedFrom when no config file exists, got %q", from)
	}
	if cfg.Server.Port != 8765 {
		t.Fatalf("unexpected default port: %d", cfg.Server.Port)
	}

	// After writing default file, LoadWithSource("") discovers it.
	if err := SaveDefaultTemplate(defPath); err != nil {
		t.Fatal(err)
	}
	_, from2, err := LoadWithSource("")
	if err != nil {
		t.Fatalf("LoadWithSource default file: %v", err)
	}
	if from2 != defPath {
		t.Fatalf("loadedFrom = %q, want %q", from2, defPath)
	}

	// Verify IsLoopbackHost handles IPv4 loopback range and expanded IPv6 loopback.
	for _, okHost := range []string{"127.0.0.1", "127.0.0.2", "127.255.255.254", "localhost", "::1", "[::1]", "[0:0:0:0:0:0:0:1]"} {
		if !IsLoopbackHost(okHost) {
			t.Errorf("IsLoopbackHost(%q) = false, want true", okHost)
		}
	}
	for _, badHost := range []string{"0.0.0.0", "::", "192.168.1.1", "example.com", ""} {
		if IsLoopbackHost(badHost) {
			t.Errorf("IsLoopbackHost(%q) = true, want false", badHost)
		}
	}
}
