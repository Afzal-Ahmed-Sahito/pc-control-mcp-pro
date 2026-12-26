package tunnel

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestStartNoneAndUnsupported(t *testing.T) {
	for _, prov := range []string{"", "none", "NONE"} {
		tun, err := Start(context.Background(), Options{Provider: prov})
		if err != nil {
			t.Fatalf("Start(%q): %v", prov, err)
		}
		if tun.Provider() != "none" || tun.PublicURL() != "" {
			t.Fatalf("unexpected noop tunnel: provider=%q url=%q", tun.Provider(), tun.PublicURL())
		}
		if err := tun.Close(); err != nil {
			t.Fatalf("noop Close: %v", err)
		}
	}

	if _, err := Start(context.Background(), Options{Provider: "bogus"}); err == nil {
		t.Fatal("expected error for unsupported provider")
	}
}

func TestNgrokDomainFlagInjectionRejected(t *testing.T) {
	for _, bad := range []string{"--config=evil.yml", "-flag", "bad domain.ngrok.app"} {
		if _, err := Start(context.Background(), Options{
			Provider:    "ngrok",
			LocalAddr:   "127.0.0.1:8765",
			NgrokDomain: bad,
		}); err == nil {
			t.Errorf("expected invalid ngrok domain %q to be rejected", bad)
		}
	}
}

func TestNgrokAddrMatches(t *testing.T) {
	good := [][2]string{
		{"http://127.0.0.1:8765", "127.0.0.1:8765"},
		{"127.0.0.1:8765", "127.0.0.1:8765"},
		{"http://localhost:8765/", "127.0.0.1:8765"},
		{"http://[::1]:8765", "127.0.0.1:8765"},
		{"http://127.0.0.1:8765", "[::1]:8765"},
	}
	for _, pair := range good {
		if !ngrokAddrMatches(pair[0], pair[1]) {
			t.Errorf("expected ngrokAddrMatches(%q, %q) = true", pair[0], pair[1])
		}
	}
	bad := [][2]string{
		{"http://localhost:8001", "127.0.0.1:8765"},
		{"http://192.168.1.10:8765", "127.0.0.1:8765"},
		{"not-an-addr", "127.0.0.1:8765"},
		{"", "127.0.0.1:8765"},
	}
	for _, pair := range bad {
		if ngrokAddrMatches(pair[0], pair[1]) {
			t.Errorf("expected ngrokAddrMatches(%q, %q) = false", pair[0], pair[1])
		}
	}
}

func TestParseNgrokLogLine(t *testing.T) {
	u, e := parseNgrokLogLine(`{"lvl":"info","msg":"started tunnel","url":"https://abc.ngrok-free.app/"}`)
	if u != "https://abc.ngrok-free.app" || e != "" {
		t.Fatalf("got url=%q err=%q", u, e)
	}
	u, e = parseNgrokLogLine(`{"lvl":"eror","err":"authentication failed"}`)
	if u != "" || e != "authentication failed" {
		t.Fatalf("got url=%q err=%q", u, e)
	}
	u, e = parseNgrokLogLine(`{"lvl":"crit","msg":"session closed"}`)
	if u != "" || e != "session closed" {
		t.Fatalf("got url=%q err=%q", u, e)
	}
	u, e = parseNgrokLogLine(`not json`)
	if u != "" || e != "" {
		t.Fatalf("expected empty for non-json, got url=%q err=%q", u, e)
	}
}

func TestTunnelRegexPatterns(t *testing.T) {
	if m := tryCloudflareRx.FindString("INF |  https://foo-bar-123.trycloudflare.com  |"); m != "https://foo-bar-123.trycloudflare.com" {
		t.Fatalf("tryCloudflareRx mismatch: %q", m)
	}
	if m := tsURLRx.FindString("Available on https://my-pc.tail1234.ts.net."); m != "https://my-pc.tail1234.ts.net" {
		t.Fatalf("tsURLRx mismatch: %q", m)
	}
	if m := tsActivateRx.FindString("Visit https://login.tailscale.com/f/funnel?node=abc to enable"); m != "https://login.tailscale.com/f/funnel?node=abc" {
		t.Fatalf("tsActivateRx mismatch: %q", m)
	}
}

func TestScanAndDrainLargeLines(t *testing.T) {
	// Line > 64KB (default bufio.Scanner limit) but < 1MB must be scanned cleanly.
	bigLine := strings.Repeat("a", 200*1024)
	var seen []string
	scanAndDrain(strings.NewReader(bigLine+"\nsecond\n"), func(line string) {
		seen = append(seen, line)
	})
	if len(seen) != 2 || len(seen[0]) != 200*1024 || seen[1] != "second" {
		t.Fatalf("unexpected scanned lines: count=%d firstLen=%d", len(seen), len(seen[0]))
	}

	// Line > 1MB must still drain the underlying reader to EOF so child pipes cannot deadlock.
	oversized := bytes.NewReader(append(bytes.Repeat([]byte("x"), 2*1024*1024), '\n'))
	scanAndDrain(oversized, func(string) {})
	if oversized.Len() != 0 {
		t.Fatalf("reader was not drained to EOF: %d bytes left", oversized.Len())
	}
}

func TestProcTunnelEarlyExitAndIdempotentClose(t *testing.T) {
	procCtx, cancel := context.WithCancel(context.Background())
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(procCtx, "cmd.exe", "/c", "exit", "1")
	} else {
		cmd = exec.CommandContext(procCtx, "sh", "-c", "exit 1")
	}
	configureTunnelCmd(cmd)
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("cmd.Start: %v", err)
	}
	pt := newProcTunnel("test", cmd, cancel)
	select {
	case <-pt.waitDone:
	case <-time.After(5 * time.Second):
		_ = pt.Close()
		t.Fatal("waitDone did not close after process exited")
	}
	if pt.waitErr == nil {
		t.Fatal("expected non-nil waitErr from exit 1")
	}
	// Close must be safe and idempotent even after waitDone already closed.
	_ = pt.Close()
	if err := pt.Close(); err != nil {
		t.Fatalf("second Close should return nil, got %v", err)
	}
}

func TestProcTunnelReadsPipesBeforeWait(t *testing.T) {
	procCtx, cancel := context.WithCancel(context.Background())
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(procCtx, "cmd.exe", "/c", "echo stdout-before-exit & echo stderr-before-exit 1>&2 & exit 1")
	} else {
		cmd = exec.CommandContext(procCtx, "sh", "-c", "echo stdout-before-exit; echo stderr-before-exit >&2; exit 1")
	}
	configureTunnelCmd(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatalf("StdoutPipe: %v", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		cancel()
		t.Fatalf("StderrPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("cmd.Start: %v", err)
	}

	outCh := make(chan string, 4)
	errCh := make(chan string, 4)
	pt := newProcTunnel(
		"test",
		cmd,
		cancel,
		func() {
			scanAndDrain(stdout, func(line string) {
				outCh <- strings.TrimSpace(line)
			})
		},
		func() {
			scanAndDrain(stderr, func(line string) {
				errCh <- strings.TrimSpace(line)
			})
		},
	)
	defer pt.Close()

	select {
	case <-pt.waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for process exit")
	}
	if pt.waitErr == nil {
		t.Fatal("expected non-nil waitErr from exit 1")
	}
	// Both stdout and stderr must already have been fully drained before waitDone closed.
	close(outCh)
	close(errCh)
	var gotOut, gotErr bool
	for line := range outCh {
		if strings.Contains(line, "stdout-before-exit") {
			gotOut = true
		}
	}
	for line := range errCh {
		if strings.Contains(line, "stderr-before-exit") {
			gotErr = true
		}
	}
	if !gotOut || !gotErr {
		t.Fatalf("missing pipe output before waitDone: gotOut=%v gotErr=%v", gotOut, gotErr)
	}
}

func TestFindBinary(t *testing.T) {
	if _, err := FindBinary("definitely-missing-tunnel-cli-xyz-9999"); err == nil {
		t.Fatal("expected FindBinary to fail for missing binary")
	}

	// Should find a real binary on PATH.
	knownBin := "sh"
	if runtime.GOOS == "windows" {
		knownBin = "cmd.exe"
	}
	if p, err := FindBinary(knownBin); err != nil || p == "" {
		t.Fatalf("FindBinary(%q) = (%q, %v), want path", knownBin, p, err)
	}

	// On Windows, FindBinary("tailscale") falls back to %ProgramFiles%\Tailscale\tailscale.exe.
	if runtime.GOOS == "windows" {
		tmpPF := t.TempDir()
		tsDir := filepath.Join(tmpPF, "Tailscale")
		if err := os.MkdirAll(tsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		fakeTS := filepath.Join(tsDir, "tailscale.exe")
		if err := os.WriteFile(fakeTS, []byte("stub"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", t.TempDir())
		t.Setenv("ProgramFiles", tmpPF)
		got, err := FindBinary("tailscale")
		if err != nil {
			t.Fatalf("FindBinary(tailscale) fallback: %v", err)
		}
		if !strings.EqualFold(got, fakeTS) {
			t.Fatalf("FindBinary(tailscale) = %q, want %q", got, fakeTS)
		}
	}
}

func TestTunnelHelperProcess(t *testing.T) {
	mode := os.Getenv("GO_WANT_TUNNEL_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "cloudflared-ok":
		fmt.Fprintln(os.Stderr, "INF |  https://unit-test-123.trycloudflare.com  |")
		fmt.Fprintln(os.Stderr, "INF Registered tunnel connection connIndex=0")
		time.Sleep(10 * time.Second)
	case "cloudflared-exit":
		fmt.Fprintln(os.Stderr, "ERR failed to connect")
		os.Exit(1)
	case "tailscale-ok":
		fmt.Fprintln(os.Stdout, "Available on the internet: https://demo-host.tail1234.ts.net/")
		time.Sleep(10 * time.Second)
	case "tailscale-activate":
		fmt.Fprintln(os.Stderr, "Funnel is not enabled. Visit https://login.tailscale.com/f/funnel?node=abc")
		os.Exit(1)
	case "tailscale-exit":
		os.Exit(1)
	case "ngrok-ok":
		fmt.Fprintln(os.Stdout, `{"lvl":"info","msg":"started tunnel","url":"https://unit-test.ngrok-free.app/"}`)
		time.Sleep(10 * time.Second)
	case "ngrok-err":
		fmt.Fprintln(os.Stdout, `{"lvl":"eror","err":"invalid authtoken"}`)
		os.Exit(1)
	case "ngrok-exit":
		os.Exit(1)
	}
	os.Exit(0)
}

func withFakeTunnelProcess(t *testing.T, mode string) {
	t.Helper()
	origLook := lookPathBinary
	origExec := execTunnelCmd
	t.Cleanup(func() {
		lookPathBinary = origLook
		execTunnelCmd = origExec
	})
	lookPathBinary = func(name string) (string, error) {
		return "/fake/" + name, nil
	}
	execTunnelCmd = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTunnelHelperProcess$")
		cmd.Env = append(os.Environ(), "GO_WANT_TUNNEL_HELPER="+mode)
		return cmd
	}
}

func TestStartProvidersViaHelperSubprocess(t *testing.T) {
	t.Run("cloudflared_ok", func(t *testing.T) {
		withFakeTunnelProcess(t, "cloudflared-ok")
		tun, err := Start(context.Background(), Options{Provider: "cloudflared", LocalAddr: "127.0.0.1:8765"})
		if err != nil {
			t.Fatalf("Start(cloudflared): %v", err)
		}
		defer tun.Close()
		if tun.Provider() != "cloudflared" || tun.PublicURL() != "https://unit-test-123.trycloudflare.com" {
			t.Fatalf("got provider=%q url=%q", tun.Provider(), tun.PublicURL())
		}
	})

	t.Run("cloudflared_early_exit", func(t *testing.T) {
		withFakeTunnelProcess(t, "cloudflared-exit")
		if _, err := Start(context.Background(), Options{Provider: "cloudflared", LocalAddr: "127.0.0.1:8765"}); err == nil {
			t.Fatal("expected error when cloudflared exits early")
		}
	})

	t.Run("tailscale_ok", func(t *testing.T) {
		withFakeTunnelProcess(t, "tailscale-ok")
		tun, err := Start(context.Background(), Options{Provider: "tailscale", LocalAddr: "127.0.0.1:8765"})
		if err != nil {
			t.Fatalf("Start(tailscale): %v", err)
		}
		defer tun.Close()
		if tun.Provider() != "tailscale" || tun.PublicURL() != "https://demo-host.tail1234.ts.net" {
			t.Fatalf("got provider=%q url=%q", tun.Provider(), tun.PublicURL())
		}
	})

	t.Run("tailscale_activation_url", func(t *testing.T) {
		withFakeTunnelProcess(t, "tailscale-activate")
		_, err := Start(context.Background(), Options{Provider: "tailscale", LocalAddr: "127.0.0.1:8765"})
		if err == nil || !strings.Contains(err.Error(), "https://login.tailscale.com/f/funnel?node=abc") {
			t.Fatalf("expected activation URL error, got %v", err)
		}
	})

	t.Run("tailscale_early_exit", func(t *testing.T) {
		withFakeTunnelProcess(t, "tailscale-exit")
		if _, err := Start(context.Background(), Options{Provider: "tailscale", LocalAddr: "127.0.0.1:8765"}); err == nil {
			t.Fatal("expected error when tailscale exits early")
		}
	})

	t.Run("ngrok_ok", func(t *testing.T) {
		withFakeTunnelProcess(t, "ngrok-ok")
		tun, err := Start(context.Background(), Options{Provider: "ngrok", LocalAddr: "127.0.0.1:8765", NgrokDomain: "unit-test.ngrok-free.app"})
		if err != nil {
			t.Fatalf("Start(ngrok): %v", err)
		}
		defer tun.Close()
		if tun.Provider() != "ngrok" || tun.PublicURL() != "https://unit-test.ngrok-free.app" {
			t.Fatalf("got provider=%q url=%q", tun.Provider(), tun.PublicURL())
		}
	})

	t.Run("ngrok_error_line", func(t *testing.T) {
		withFakeTunnelProcess(t, "ngrok-err")
		_, err := Start(context.Background(), Options{Provider: "ngrok", LocalAddr: "127.0.0.1:8765"})
		if err == nil || !strings.Contains(err.Error(), "invalid authtoken") {
			t.Fatalf("expected ngrok error message, got %v", err)
		}
	})

	t.Run("ngrok_early_exit", func(t *testing.T) {
		withFakeTunnelProcess(t, "ngrok-exit")
		if _, err := Start(context.Background(), Options{Provider: "ngrok", LocalAddr: "127.0.0.1:8765"}); err == nil {
			t.Fatal("expected error when ngrok exits early")
		}
	})
}
