package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/auth"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

func TestCmdInitCreateAndForce(t *testing.T) {
	target := filepath.Join(t.TempDir(), "config.yaml")
	if err := cmdInit([]string{"--output", target}); err != nil {
		t.Fatalf("cmdInit create: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("expected config file to exist: %v", err)
	}
	// Second call without --force must fail.
	if err := cmdInit([]string{"--output", target}); err == nil {
		t.Fatal("expected error when overwriting existing config without --force")
	}
	// With --force must succeed.
	if err := cmdInit([]string{"--output", target, "--force"}); err != nil {
		t.Fatalf("cmdInit --force: %v", err)
	}
}

func TestRevokeViaRunningDaemon(t *testing.T) {
	var gotHeader string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/revoke" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		gotHeader = r.Header.Get("X-Requested-With")
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	addr := strings.TrimPrefix(ts.URL, "http://")
	handled, err := revokeViaRunningDaemon(addr)
	if !handled || err != nil {
		t.Fatalf("revokeViaRunningDaemon = (%v, %v), want (true, nil)", handled, err)
	}
	if gotHeader != "pc-control-mcp-pro" {
		t.Fatalf("X-Requested-With = %q, want pc-control-mcp-pro", gotHeader)
	}

	// Non-200 response from daemon surfaces as an error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	handled, err = revokeViaRunningDaemon(strings.TrimPrefix(errSrv.URL, "http://"))
	if !handled || err == nil {
		t.Fatalf("expected (true, error) for 500 daemon response, got (%v, %v)", handled, err)
	}

	// Unreachable daemon returns handled=false so CLI falls back to file revocation.
	ts.Close()
	handled, err = revokeViaRunningDaemon(addr)
	if handled || err != nil {
		t.Fatalf("expected (false, nil) for stopped daemon, got (%v, %v)", handled, err)
	}
}

func TestSwappableHandler(t *testing.T) {
	var sh swappableHandler
	w := httptest.NewRecorder()
	sh.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("before Set: status=%d, want 503", w.Code)
	}

	sh.Set(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	}))
	w2 := httptest.NewRecorder()
	sh.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w2.Code != http.StatusOK || w2.Body.String() != "ready" {
		t.Fatalf("after Set: status=%d body=%q", w2.Code, w2.Body.String())
	}
}

func TestWriteUsageTailscaleAndNoEmDash(t *testing.T) {
	var buf bytes.Buffer
	writeUsage(&buf)
	out := buf.String()
	if !strings.Contains(out, "--tunnel tailscale") {
		t.Fatalf("expected --tunnel tailscale in usage:\n%s", out)
	}
	if strings.Contains(out, "--tunnel ngrok") {
		t.Fatalf("usage should not recommend --tunnel ngrok:\n%s", out)
	}
	if strings.ContainsAny(out, "\u2014\u2013") {
		t.Fatalf("usage must not contain em or en dashes:\n%s", out)
	}
}

func TestCmdInitWritesCommentedYAMLAndRejectsPositionalArgs(t *testing.T) {
	target := filepath.Join(t.TempDir(), "init-config.yaml")
	if err := cmdInit([]string{"--output", target}); err != nil {
		t.Fatalf("cmdInit: %v", err)
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if !strings.Contains(text, "# pc-control-mcp-pro configuration") {
		t.Fatalf("expected commented YAML from cmdInit, got:\n%s", text)
	}
	if strings.Contains(text, "tray_enabled: null") || !strings.Contains(text, "tray_enabled: false") {
		t.Fatalf("expected tray_enabled: false (never null), got:\n%s", text)
	}
	if _, err := config.Load(target); err != nil {
		t.Fatalf("config.Load on cmdInit output failed: %v", err)
	}

	if err := cmdInit([]string{"--help"}); err != nil {
		t.Fatalf("cmdInit --help = %v, want nil", err)
	}
	if err := cmdInit([]string{"extra-arg"}); err == nil {
		t.Fatal("expected cmdInit to reject unexpected positional args")
	}
}

func TestSubcommandHelpAndPositionalArgs(t *testing.T) {
	// BUG-L8: --help must return nil (exit 0) across all subcommands.
	for _, tc := range []struct {
		name string
		fn   func([]string) error
	}{
		{"start", cmdStart},
		{"init", cmdInit},
		{"doctor", cmdDoctor},
		{"revoke", cmdRevoke},
	} {
		if err := tc.fn([]string{"--help"}); err != nil {
			t.Errorf("%s --help returned error: %v", tc.name, err)
		}
		// BUG-L15: unexpected positional args must fail.
		if err := tc.fn([]string{"unexpected-positional"}); err == nil {
			t.Errorf("%s accepted unexpected positional arg", tc.name)
		}
	}

	// cmdStart rejects unsupported transport and missing explicit config.
	if err := cmdStart([]string{"--config", filepath.Join(t.TempDir(), "missing.yaml")}); err == nil {
		t.Fatal("expected cmdStart to fail on missing explicit --config")
	}
	cfgPath := filepath.Join(t.TempDir(), "c.yaml")
	if err := config.SaveDefaultTemplate(cfgPath); err != nil {
		t.Fatal(err)
	}
	if err := cmdStart([]string{"--config", cfgPath, "--transport", "bogus"}); err == nil || !strings.Contains(err.Error(), "unsupported --transport") {
		t.Fatalf("expected unsupported transport error, got %v", err)
	}
}

func TestCmdRevokeValidationAndCorruptStateRecovery(t *testing.T) {
	// BUG-L10: invalid --host and --port rejected before calling daemon.
	for _, args := range [][]string{
		{"--host", "0.0.0.0"},
		{"--host", "example.com"},
		{"--port", "0"},
		{"--port", "-5"},
		{"--port", "70000"},
	} {
		if err := cmdRevoke(args); err == nil {
			t.Errorf("cmdRevoke(%v) unexpectedly succeeded", args)
		}
	}

	// Pick an unused loopback port so revokeViaRunningDaemon does not hit any live daemon.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unusedPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	// BUG-M9 + IMP-8: corrupt oauth_state.dat in isolated auth.data_dir is quarantined and reset cleanly.
	dataDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dataDir, "oauth_state.dat")
	if err := os.WriteFile(statePath, []byte("corrupted-oauth-state-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(t.TempDir(), "cfg.yaml")
	cfg := config.DefaultConfig()
	cfg.Server.Port = unusedPort
	cfg.Auth.DataDir = dataDir
	cfg.Policy.AuditLogPath = filepath.Join(dataDir, "audit.jsonl")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	// cmdStart fails with actionable message containing exact path and revoke command.
	startErr := cmdStart([]string{"--config", cfgPath, "--no-overlay"})
	if startErr == nil {
		t.Fatal("expected cmdStart to fail on corrupt oauth_state.dat")
	}
	if !strings.Contains(startErr.Error(), statePath) || !strings.Contains(startErr.Error(), "pc-control-mcp-pro revoke") {
		t.Fatalf("cmdStart error missing path or revoke guidance: %v", startErr)
	}

	// cmdRevoke recovers by quarantining the corrupt file and creating a clean store.
	if err := cmdRevoke([]string{"--config", cfgPath}); err != nil {
		t.Fatalf("cmdRevoke on corrupt store: %v", err)
	}
	st, err := auth.NewStore(statePath)
	if err != nil {
		t.Fatalf("NewStore after cmdRevoke recovery: %v", err)
	}
	c, a, r := st.Stats()
	if c != 0 || a != 0 || r != 0 {
		t.Fatalf("expected empty store after recovery, got (%d,%d,%d)", c, a, r)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	foundQuarantine := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "oauth_state.dat.corrupt-") {
			foundQuarantine = true
		}
	}
	if !foundQuarantine {
		t.Fatalf("expected quarantined oauth_state.dat.corrupt-* backup in %s", dataDir)
	}
}

func TestRunDoctorExitCodesAndPlatformHonesty(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "doctor-state")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(t.TempDir(), "doctor.yaml")
	cfg := config.DefaultConfig()
	cfg.Auth.DataDir = dataDir
	cfg.Policy.AuditLogPath = filepath.Join(dataDir, "audit.jsonl")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}

	// 1. Healthy run returns nil, reports config file path and OCR status.
	var buf bytes.Buffer
	if err := runDoctor([]string{"--config", cfgPath}, &buf, "windows"); err != nil {
		t.Fatalf("runDoctor healthy: %v\n%s", err, buf.String())
	}
	out := buf.String()
	if !strings.Contains(out, "loaded from "+cfgPath) {
		t.Fatalf("expected config source path in doctor output:\n%s", out)
	}
	if !strings.Contains(out, "Optional OCR") {
		t.Fatalf("expected OCR status in doctor output:\n%s", out)
	}
	if !strings.Contains(out, "[OK]   OAuth store:") {
		t.Fatalf("expected OAuth store OK in doctor output:\n%s", out)
	}

	// 2. Built-in defaults reported when no config file exists.
	tmpAppData := t.TempDir()
	t.Setenv("LOCALAPPDATA", tmpAppData)
	t.Setenv("XDG_CONFIG_HOME", tmpAppData)
	t.Setenv("HOME", tmpAppData)
	var defBuf bytes.Buffer
	if err := runDoctor(nil, &defBuf, "windows"); err != nil {
		t.Fatalf("runDoctor defaults: %v\n%s", err, defBuf.String())
	}
	if !strings.Contains(defBuf.String(), "built-in defaults") {
		t.Fatalf("expected built-in defaults in doctor output:\n%s", defBuf.String())
	}

	// 3. Missing explicit --config produces [FAIL] and non-zero error.
	var failCfgBuf bytes.Buffer
	if err := runDoctor([]string{"--config", filepath.Join(t.TempDir(), "missing.yaml")}, &failCfgBuf, "windows"); err == nil {
		t.Fatalf("expected runDoctor to fail on missing config:\n%s", failCfgBuf.String())
	}
	if !strings.Contains(failCfgBuf.String(), "[FAIL] Config:") {
		t.Fatalf("expected [FAIL] Config in doctor output:\n%s", failCfgBuf.String())
	}

	// 4. Corrupt oauth_state.dat produces [FAIL] OAuth store and non-zero error.
	if err := os.WriteFile(filepath.Join(dataDir, "oauth_state.dat"), []byte("bad-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	var failStoreBuf bytes.Buffer
	if err := runDoctor([]string{"--config", cfgPath}, &failStoreBuf, "windows"); err == nil {
		t.Fatalf("expected runDoctor to fail on corrupt oauth_state.dat:\n%s", failStoreBuf.String())
	}
	if !strings.Contains(failStoreBuf.String(), "[FAIL] OAuth store:") {
		t.Fatalf("expected [FAIL] OAuth store in doctor output:\n%s", failStoreBuf.String())
	}

	// 5. macOS (darwin) reports stubbed warning instead of false-positive DPI OK, and uses Unix shells.
	if err := os.Remove(filepath.Join(dataDir, "oauth_state.dat")); err != nil {
		t.Fatal(err)
	}
	var macBuf bytes.Buffer
	if err := runDoctor([]string{"--config", cfgPath}, &macBuf, "darwin"); err != nil {
		t.Fatalf("runDoctor darwin: %v\n%s", err, macBuf.String())
	}
	macOut := macBuf.String()
	if !strings.Contains(macOut, "[WARN] macOS backend is currently stubbed (shell/fs only; GUI/window tools unsupported)") {
		t.Fatalf("expected macOS stub warning in doctor output:\n%s", macOut)
	}
	if strings.Contains(macOut, "[OK]   DPI awareness initialized") {
		t.Fatalf("macOS doctor must not report false-positive DPI OK:\n%s", macOut)
	}
	shells := doctorShellBins("darwin")
	if len(shells) == 0 || shells[0] != "sh" {
		t.Fatalf("unexpected darwin shell list: %v", shells)
	}
}

func TestGracefulShutdownCancelsInFlightAndRunsCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cancelCtrl := tools.NewCancelController(3500 * time.Millisecond)
	reg := tools.NewRegistry()
	var cleaned atomic.Bool
	reg.RegisterCleanup(func() { cleaned.Store(true) })

	started := make(chan struct{})
	toolCancelled := make(chan struct{})

	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		callCtx, done, err := cancelCtrl.Begin(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		defer done()
		close(started)
		<-callCtx.Done()
		close(toolCancelled)
		w.WriteHeader(http.StatusRequestTimeout)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	httpSrv := &http.Server{
		Handler:     mux,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("slow request did not start in time")
	}

	shutdownStart := time.Now()
	cancel()
	if err := waitForHTTPShutdown(ctx, errCh, httpSrv, cancelCtrl, reg); err != nil {
		t.Fatalf("waitForHTTPShutdown returned error: %v", err)
	}
	elapsed := time.Since(shutdownStart)
	if elapsed > 2*time.Second {
		t.Fatalf("graceful shutdown took too long (%v), expected < 2s", elapsed)
	}
	select {
	case <-toolCancelled:
	case <-time.After(time.Second):
		t.Fatal("in-flight tool context was not cancelled on shutdown")
	}
	if !cleaned.Load() {
		t.Fatal("Registry.Close cleanup hook did not run on shutdown")
	}
	<-reqDone
}
