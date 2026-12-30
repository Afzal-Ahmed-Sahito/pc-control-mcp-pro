package shell

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

type fakeShellPlatform struct {
	platform.Platform
	procs     []platform.ProcessInfo
	killedPID uint32
}

func (f *fakeShellPlatform) ListProcesses(_ context.Context, _ string) ([]platform.ProcessInfo, error) {
	return f.procs, nil
}

func (f *fakeShellPlatform) KillProcess(_ context.Context, pid uint32, _ bool) error {
	f.killedPID = pid
	return nil
}

func newTestShellClient(t *testing.T, mutCfg func(*config.PolicyConfig), cc *tools.CancelController) (*mcp.ClientSession, *fakeShellPlatform, *policy.Engine) {
	t.Helper()
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	if mutCfg != nil {
		mutCfg(&cfg)
	}
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pol.Close() })

	plat := &fakeShellPlatform{
		procs: []platform.ProcessInfo{
			{PID: 100, Name: "alpha"},
			{PID: 200, Name: "beta"},
			{PID: 300, Name: "gamma"},
		},
	}
	reg := tools.NewRegistry()
	t.Cleanup(reg.Close)
	srv := mcp.NewServer(&mcp.Implementation{Name: "shell-test", Version: "1.0.0"}, nil)
	Register(srv, tools.Dependencies{
		Policy:    pol,
		Platform:  plat,
		Cancel:    cc,
		Registry:  reg,
		Transport: "stdio",
	})

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return sess, plat, pol
}

func callShellTool(t *testing.T, sess *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return res
}

func fastShellName() string {
	if runtime.GOOS == "windows" {
		return "cmd"
	}
	return "sh"
}

func TestShellExecBasicAndEscCancel(t *testing.T) {
	cc := tools.NewCancelController(40 * time.Millisecond)
	sess, _, _ := newTestShellClient(t, nil, cc)

	res := callShellTool(t, sess, "shell_exec", map[string]any{
		"command": "echo hello_shell",
		"shell":   fastShellName(),
	})
	if res.IsError {
		t.Fatalf("shell_exec failed: %+v", res)
	}
	var out shellExecOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != 0 || !strings.Contains(out.Stdout, "hello_shell") {
		t.Fatalf("unexpected shell_exec output: %+v", out)
	}

	// Trigger Esc cancellation mid-command and verify ErrUserCancelled is returned (not masked as ExitCode 1).
	sleepCmd := "ping -n 6 127.0.0.1 >nul"
	if runtime.GOOS != "windows" {
		sleepCmd = "sleep 5"
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		cc.Trigger()
	}()
	res = callShellTool(t, sess, "shell_exec", map[string]any{
		"command":     sleepCmd,
		"shell":       fastShellName(),
		"timeout_sec": 10,
	})
	if !res.IsError {
		t.Fatalf("expected Esc cancel to return IsError=true, got %+v", res)
	}
	errText := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(errText, "cancelled by user") {
		t.Fatalf("expected ErrUserCancelled, got %q", errText)
	}
}

func TestLimitedBufferAndTruncateOutputUTF8(t *testing.T) {
	lb := &limitedBuffer{limit: 16}
	_, _ = lb.Write([]byte("0123456789"))
	_, _ = lb.Write([]byte("abcdefghij"))
	if lb.dropped != 4 {
		t.Fatalf("expected 4 dropped bytes, got %d", lb.dropped)
	}
	if !strings.Contains(lb.String(), "0123456789abcdef") {
		t.Fatalf("unexpected limitedBuffer string: %q", lb.String())
	}

	// Multi-byte UTF-8 truncation without spilling.
	arabic := strings.Repeat("السلام", 80)
	trimmed, trunc, spillPath := truncateOutput(arabic, 100, "test", false)
	if !trunc || spillPath != "" {
		t.Fatalf("expected truncated=true spillPath='' got trunc=%v spill=%q", trunc, spillPath)
	}
	if !utf8.ValidString(trimmed) {
		t.Fatalf("truncated output broke UTF-8: %q", trimmed)
	}

	// Spilling creates a readable temp file.
	trimmed2, trunc2, spillPath2 := truncateOutput(arabic, 100, "test", true)
	if !trunc2 || spillPath2 == "" {
		t.Fatalf("expected spill file, got trunc=%v spill=%q", trunc2, spillPath2)
	}
	defer os.Remove(spillPath2)
	if !utf8.ValidString(trimmed2) {
		t.Fatal("spilled truncated output broke UTF-8")
	}
	if raw, err := os.ReadFile(spillPath2); err != nil || string(raw) != arabic {
		t.Fatalf("spill file mismatch: err=%v len=%d", err, len(raw))
	}
}

func TestShellSessionSplitCommandPolicyAndConcurrency(t *testing.T) {
	sess, _, _ := newTestShellClient(t, func(c *config.PolicyConfig) {
		c.Profile = config.ProfileBalanced
	}, nil)

	startRes := callShellTool(t, sess, "shell_session_start", map[string]any{
		"shell": fastShellName(),
	})
	if startRes.IsError {
		t.Fatalf("shell_session_start failed: %+v", startRes)
	}
	var started sessionStartOutput
	if err := json.Unmarshal([]byte(startRes.Content[0].(*mcp.TextContent).Text), &started); err != nil {
		t.Fatal(err)
	}

	// Split-command balanced policy bypass attempt: "disk" + "part" must be blocked on second chunk!
	res1 := callShellTool(t, sess, "shell_session_send", map[string]any{
		"session_id":     started.SessionID,
		"input":          "disk",
		"append_newline": false,
		"wait_ms":        50,
	})
	if res1.IsError {
		t.Fatalf("first benign chunk should not fail: %+v", res1)
	}
	res2 := callShellTool(t, sess, "shell_session_send", map[string]any{
		"session_id":     started.SessionID,
		"input":          "part",
		"append_newline": true,
		"wait_ms":        50,
	})
	if !res2.IsError {
		t.Fatalf("expected split command 'disk'+'part' to be blocked by balanced policy, got %+v", res2)
	}

	// Concurrent send + close must not race under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = sess.CallTool(t.Context(), &mcp.CallToolParams{
			Name: "shell_session_send",
			Arguments: map[string]any{
				"session_id": started.SessionID,
				"input":      "echo hi",
				"wait_ms":    50,
			},
		})
	}()
	go func() {
		defer wg.Done()
		_, _ = sess.CallTool(t.Context(), &mcp.CallToolParams{
			Name:      "shell_session_close",
			Arguments: map[string]any{"session_id": started.SessionID},
		})
	}()
	wg.Wait()
}

func TestSessionManagerReapsExitedSessions(t *testing.T) {
	mgr := newSessionManager()
	now := time.Now()
	for i := 0; i < maxConcurrentSessions; i++ {
		id := "sh_dead_" + string(rune('a'+i))
		mgr.sessions[id] = &interactiveSession{
			id:         id,
			exited:     true,
			exitedAt:   now.Add(-5 * time.Second),
			lastActive: now.Add(-5 * time.Second),
		}
	}
	mgr.mu.Lock()
	reaped := mgr.reapLocked(now, true)
	remaining := len(mgr.sessions)
	mgr.mu.Unlock()
	if len(reaped) != maxConcurrentSessions || remaining != 0 {
		t.Fatalf("expected all %d drained exited sessions reaped, reaped=%d remaining=%d", maxConcurrentSessions, len(reaped), remaining)
	}
}

func TestProcessListAndKillGuards(t *testing.T) {
	sess, plat, _ := newTestShellClient(t, nil, nil)

	res := callShellTool(t, sess, "process_list", map[string]any{"limit": 2})
	if res.IsError {
		t.Fatalf("process_list failed: %+v", res)
	}
	var listOut processListOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &listOut); err != nil {
		t.Fatal(err)
	}
	if listOut.Total != 3 || len(listOut.Processes) != 2 {
		t.Fatalf("unexpected process_list output: %+v", listOut)
	}

	// PID 0 and self PID must be rejected.
	if res := callShellTool(t, sess, "process_kill", map[string]any{"pid": 0}); !res.IsError {
		t.Fatal("expected pid=0 to fail")
	}
	if res := callShellTool(t, sess, "process_kill", map[string]any{"pid": os.Getpid()}); !res.IsError {
		t.Fatal("expected self-PID kill to fail")
	}
	sysPID := 1
	if runtime.GOOS == "windows" {
		sysPID = 4
	}
	if res := callShellTool(t, sess, "process_kill", map[string]any{"pid": sysPID}); !res.IsError {
		t.Fatalf("expected critical system PID %d kill to fail", sysPID)
	}

	// Normal PID succeeds.
	if res := callShellTool(t, sess, "process_kill", map[string]any{"pid": 99999}); res.IsError || plat.killedPID != 99999 {
		t.Fatalf("expected normal process_kill to succeed, res=%+v killed=%d", res, plat.killedPID)
	}

	// Empty process list serializes as [] instead of null.
	plat.procs = nil
	res = callShellTool(t, sess, "process_list", map[string]any{})
	if res.IsError {
		t.Fatalf("process_list empty failed: %+v", res)
	}
	if !strings.Contains(res.Content[0].(*mcp.TextContent).Text, `"processes":[]`) {
		t.Fatalf("expected empty JSON array for processes, got %s", res.Content[0].(*mcp.TextContent).Text)
	}
}

func TestValidateKillPIDPOSIXOverflow(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		for _, bad := range []uint32{0, 1, math.MaxInt32 + 1, 0xFFFFFFFF} {
			if err := validateKillPID(goos, 500, bad); err == nil {
				t.Fatalf("validateKillPID(%s, 500, %d) succeeded, want error", goos, bad)
			}
		}
		if err := validateKillPID(goos, 500, 500); err == nil {
			t.Fatalf("validateKillPID(%s) allowed self PID", goos)
		}
		if err := validateKillPID(goos, 500, 12345); err != nil {
			t.Fatalf("validateKillPID(%s, 500, 12345) failed: %v", goos, err)
		}
	}
	if err := validateKillPID("windows", 500, 4); err == nil {
		t.Fatal("validateKillPID(windows) allowed PID 4")
	}
}

func TestResolveShellRejectsUnknownAndMissingSh(t *testing.T) {
	for _, bad := range []string{"bogus_shell", "fish", "ksh"} {
		if _, _, err := resolveShell(bad, "echo hi"); err == nil {
			t.Fatalf("resolveShell(%q) succeeded, want error", bad)
		}
		if _, _, err := resolveInteractiveShell(bad); err == nil {
			t.Fatalf("resolveInteractiveShell(%q) succeeded, want error", bad)
		}
	}
	if runtime.GOOS == "windows" {
		// With an empty PATH, "sh" is not available on Windows and must return an error.
		t.Setenv("PATH", t.TempDir())
		if _, _, err := resolveShell("sh", "echo hi"); err == nil {
			t.Fatal("expected resolveShell(\"sh\") on Windows without sh on PATH to fail")
		}
		if _, _, err := resolveInteractiveShell("sh"); err == nil {
			t.Fatal("expected resolveInteractiveShell(\"sh\") on Windows without sh on PATH to fail")
		}
	}

	sess, _, _ := newTestShellClient(t, nil, nil)
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "shell_exec",
		Arguments: map[string]any{"command": "echo hi", "shell": "bogus_shell"},
	})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("expected shell_exec with bogus_shell to be rejected")
	}
	res, err = sess.CallTool(t.Context(), &mcp.CallToolParams{
		Name:      "shell_session_start",
		Arguments: map[string]any{"shell": "bogus_shell"},
	})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatal("expected shell_session_start with bogus_shell to be rejected")
	}
}

func waitForPIDFile(t *testing.T, pidFile string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(pidFile)
		if err == nil {
			s := strings.TrimSpace(string(b))
			if pid, pErr := strconv.Atoi(s); pErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for grandchild PID file %s", pidFile)
	return 0
}

func waitForPIDExit(pid int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return true
		}
		time.Sleep(40 * time.Millisecond)
	}
	return !pidAlive(pid)
}

const helperPIDFileEnv = "GEMINI_PC_MCP_HELPER_PIDFILE"

// TestHelperSleepGrandchild is invoked by grandchild process-tree tests via os.Executable()
// so tests spawn a fast (<20ms), deterministic grandchild without PowerShell cold-start flakiness.
func TestHelperSleepGrandchild(t *testing.T) {
	pidFile := strings.TrimSpace(os.Getenv(helperPIDFileEnv))
	if pidFile == "" {
		return
	}
	tmp := pidFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Second)
}

func grandchildSleepCmd(t *testing.T, pidFile string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if runtime.GOOS == "windows" {
		// Use a tiny .cmd wrapper in the test temp dir and invoke it by bare filename
		// (with cwd set to filepath.Dir(pidFile)) so neither cmd /C quote escaping nor
		// spaces in temp/executable paths can ever break execution.
		script := filepath.Join(filepath.Dir(pidFile), filepath.Base(pidFile)+".cmd")
		body := "@echo off\r\n" +
			"set \"" + helperPIDFileEnv + "=" + pidFile + "\"\r\n" +
			"\"" + exe + "\" \"-test.run=^TestHelperSleepGrandchild$\"\r\n"
		if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return "call " + filepath.Base(script)
	}
	q := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	return helperPIDFileEnv + "=" + q(pidFile) + " " + q(exe) + " -test.run='^TestHelperSleepGrandchild$'"
}

func TestShellExecProcessTreeKillOnTimeoutAndCancel(t *testing.T) {
	cc := tools.NewCancelController(40 * time.Millisecond)
	sess, _, _ := newTestShellClient(t, nil, cc)
	dir := t.TempDir()

	// 1. Timeout kills grandchild process tree.
	pidFile1 := filepath.Join(dir, "gc_timeout.pid")
	res := callShellTool(t, sess, "shell_exec", map[string]any{
		"shell":       fastShellName(),
		"cwd":         dir,
		"timeout_sec": 2,
		"command":     grandchildSleepCmd(t, pidFile1),
	})
	if res.IsError {
		t.Fatalf("timeout shell_exec returned unexpected error: %+v", res)
	}
	var out shellExecOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	if !out.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", out)
	}
	gcPID1 := waitForPIDFile(t, pidFile1, 1*time.Second)
	t.Cleanup(func() {
		if p, err := os.FindProcess(gcPID1); err == nil && pidAlive(gcPID1) {
			_ = p.Kill()
		}
	})
	if !waitForPIDExit(gcPID1, 2*time.Second) {
		t.Fatalf("grandchild PID %d survived shell_exec timeout", gcPID1)
	}

	// 2. Context / Esc cancel kills grandchild process tree.
	pidFile2 := filepath.Join(dir, "gc_cancel.pid")
	doneCh := make(chan *mcp.CallToolResult, 1)
	go func() {
		doneCh <- callShellTool(t, sess, "shell_exec", map[string]any{
			"shell":       fastShellName(),
			"cwd":         dir,
			"timeout_sec": 20,
			"command":     grandchildSleepCmd(t, pidFile2),
		})
	}()
	gcPID2 := waitForPIDFile(t, pidFile2, 8*time.Second)
	t.Cleanup(func() {
		if p, err := os.FindProcess(gcPID2); err == nil && pidAlive(gcPID2) {
			_ = p.Kill()
		}
	})
	cc.Trigger()
	res2 := <-doneCh
	if !res2.IsError {
		t.Fatalf("expected Esc cancel error, got %+v", res2)
	}
	if !waitForPIDExit(gcPID2, 2*time.Second) {
		t.Fatalf("grandchild PID %d survived shell_exec cancel", gcPID2)
	}
}

func TestShellSessionCloseKillsGrandchildAndNoGoroutineLeak(t *testing.T) {
	sess, _, _ := newTestShellClient(t, nil, nil)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "session_gc.pid")

	beforeGoroutines := runtime.NumGoroutine()

	startRes := callShellTool(t, sess, "shell_session_start", map[string]any{"shell": fastShellName(), "cwd": dir})
	if startRes.IsError {
		t.Fatalf("shell_session_start failed: %+v", startRes)
	}
	var started sessionStartOutput
	if err := json.Unmarshal([]byte(startRes.Content[0].(*mcp.TextContent).Text), &started); err != nil {
		t.Fatal(err)
	}

	sendRes := callShellTool(t, sess, "shell_session_send", map[string]any{
		"session_id": started.SessionID,
		"input":      grandchildSleepCmd(t, pidFile),
		"wait_ms":    200,
	})
	if sendRes.IsError {
		t.Fatalf("shell_session_send failed: %+v", sendRes)
	}

	gcPID := waitForPIDFile(t, pidFile, 8*time.Second)
	t.Cleanup(func() {
		if p, err := os.FindProcess(gcPID); err == nil && pidAlive(gcPID) {
			_ = p.Kill()
		}
	})
	if !pidAlive(gcPID) {
		t.Fatalf("expected grandchild PID %d to be alive before close", gcPID)
	}

	closeRes := callShellTool(t, sess, "shell_session_close", map[string]any{"session_id": started.SessionID})
	if closeRes.IsError {
		t.Fatalf("shell_session_close failed: %+v", closeRes)
	}

	if !waitForPIDExit(gcPID, 2*time.Second) {
		t.Fatalf("grandchild PID %d survived shell_session_close", gcPID)
	}

	// Verify pump and waiter goroutines exited cleanly without leaking.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() <= beforeGoroutines+1 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > beforeGoroutines+2 {
		t.Fatalf("goroutine leak after shell_session_close: before=%d after=%d", beforeGoroutines, after)
	}
}

func TestShellExecErrWaitDelayPreservesOutputAndExitCode(t *testing.T) {
	sess, _, _ := newTestShellClient(t, nil, nil)
	cmdStr := `echo VISIBLE_BEFORE_BG && start /b ping -n 6 127.0.0.1`
	if runtime.GOOS != "windows" {
		cmdStr = `echo VISIBLE_BEFORE_BG; (sleep 5) &`
	}
	res := callShellTool(t, sess, "shell_exec", map[string]any{
		"shell":       fastShellName(),
		"timeout_sec": 15,
		"command":     cmdStr,
	})
	if res.IsError {
		t.Fatalf("expected ErrWaitDelay to preserve output instead of erroring, got %+v", res)
	}
	var out shellExecOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	if out.ExitCode != 0 {
		t.Fatalf("expected exit_code 0 on ErrWaitDelay, got %d (%+v)", out.ExitCode, out)
	}
	if !strings.Contains(out.Stdout, "VISIBLE_BEFORE_BG") {
		t.Fatalf("expected stdout to contain VISIBLE_BEFORE_BG, got %q", out.Stdout)
	}
	if !strings.Contains(out.Stderr, "wait delay") {
		t.Fatalf("expected stderr to contain wait-delay note, got %q", out.Stderr)
	}
}

func TestSessionManagerCloseAllAndBackgroundReaper(t *testing.T) {
	// 1. Background reaper evicts expired sessions automatically and stops cleanly on closeAll().
	mgr := newSessionManager()
	mgr.startReaper(15 * time.Millisecond)
	sess := &interactiveSession{
		id:         "sh_expired",
		exited:     true,
		exitedAt:   time.Now().Add(-2 * sessionExitedTTL),
		lastActive: time.Now().Add(-2 * sessionExitedTTL),
	}
	sess.buf.WriteString("hello")
	if !sess.hasOutput() {
		t.Fatal("expected hasOutput() == true when buffer non-empty")
	}
	mgr.mu.Lock()
	mgr.sessions[sess.id] = sess
	mgr.mu.Unlock()

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		mgr.mu.Lock()
		n := len(mgr.sessions)
		mgr.mu.Unlock()
		if n == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	mgr.mu.Lock()
	remaining := len(mgr.sessions)
	mgr.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("background reaper did not evict expired session (remaining=%d)", remaining)
	}
	mgr.closeAll()

	// 2. Registry.Close() kills active interactive sessions via registered cleanup.
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	reg := tools.NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "close-test", Version: "1.0.0"}, nil)
	Register(srv, tools.Dependencies{Policy: pol, Platform: &fakeShellPlatform{}, Registry: reg, Transport: "stdio"})

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	startRes := callShellTool(t, cs, "shell_session_start", map[string]any{"shell": fastShellName()})
	if startRes.IsError {
		t.Fatalf("shell_session_start failed: %+v", startRes)
	}
	var started sessionStartOutput
	if err := json.Unmarshal([]byte(startRes.Content[0].(*mcp.TextContent).Text), &started); err != nil {
		t.Fatal(err)
	}

	// Closing registry must close all active sessions so subsequent send sees unknown session.
	reg.Close()
	sendRes := callShellTool(t, cs, "shell_session_send", map[string]any{
		"session_id": started.SessionID,
		"input":      "echo still-alive",
		"wait_ms":    50,
	})
	if !sendRes.IsError {
		t.Fatalf("expected session to be closed after Registry.Close(), got %+v", sendRes)
	}
}

func TestSpillFileCleanupAndStaleSweep(t *testing.T) {
	// 1. Tracked spill files are deleted on cleanupTrackedSpillFiles().
	_, trunc, spillPath := truncateOutput(strings.Repeat("Z", 500), 64, "stdout", true)
	if !trunc || spillPath == "" {
		t.Fatal("expected spill file to be created")
	}
	if _, err := os.Stat(spillPath); err != nil {
		t.Fatalf("spill file missing before cleanup: %v", err)
	}
	cleanupTrackedSpillFiles()
	if _, err := os.Stat(spillPath); !os.IsNotExist(err) {
		t.Fatalf("expected cleanupTrackedSpillFiles to delete %s, stat err=%v", spillPath, err)
	}

	// 2. sweepStaleSpillFiles removes only stale gemini-pc-mcp-{stdout,stderr,session}-*.log files.
	dir := t.TempDir()
	stale := filepath.Join(dir, "gemini-pc-mcp-stdout-old.log")
	staleSession := filepath.Join(dir, "gemini-pc-mcp-session-old.log")
	fresh := filepath.Join(dir, "gemini-pc-mcp-stdout-new.log")
	other := filepath.Join(dir, "unrelated-old.log")
	for _, p := range []string{stale, staleSession, fresh, other} {
		if err := os.WriteFile(p, []byte("log"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(stale, oldTime, oldTime)
	_ = os.Chtimes(staleSession, oldTime, oldTime)
	_ = os.Chtimes(other, oldTime, oldTime)

	sweepStaleSpillFiles(dir, 30*time.Minute)

	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("expected stale spill log to be swept, err=%v", err)
	}
	if _, err := os.Stat(staleSession); !os.IsNotExist(err) {
		t.Fatalf("expected stale legacy session spill log to be swept, err=%v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh spill log should be kept, err=%v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("unrelated file should be untouched, err=%v", err)
	}
}
