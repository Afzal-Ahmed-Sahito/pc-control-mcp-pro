package policy

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
)

func TestPolicyProfilesAndKillSwitch(t *testing.T) {
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "audit.jsonl")

	// Full profile allows everything until paused.
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileFull
	cfg.AuditLogPath = auditPath
	cfg.DeniedPaths = []string{filepath.Join(tmpDir, "secret")}

	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	if err := eng.CheckTool("shell_exec", false); err != nil {
		t.Fatalf("expected shell_exec allowed in full profile, got %v", err)
	}
	if err := eng.CheckPath(filepath.Join(tmpDir, "secret", "keys.txt"), false); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected ErrPathDenied for denied path, got %v", err)
	}

	// Engage kill-switch.
	eng.SetPaused(true)
	if err := eng.CheckTool("system_info", true); !errors.Is(err, ErrPaused) {
		t.Fatalf("expected ErrPaused, got %v", err)
	}
	eng.SetPaused(false)

	// Audit recording.
	eng.RecordAudit(AuditEvent{Tool: "fs_read", Transport: "http", OK: true, DurationMs: 4})
	recent := eng.RecentAudit(10)
	if len(recent) != 1 || recent[0].Tool != "fs_read" {
		t.Fatalf("unexpected recent audit: %+v", recent)
	}

	// Readonly profile blocks write/exec tools.
	roCfg := config.DefaultConfig().Policy
	roCfg.Profile = config.ProfileReadOnly
	roCfg.AuditLogPath = ""
	roEng, err := New(roCfg)
	if err != nil {
		t.Fatalf("New readonly: %v", err)
	}
	if err := roEng.CheckTool("fs_read", true); err != nil {
		t.Fatalf("expected fs_read allowed in readonly, got %v", err)
	}
	if err := roEng.CheckTool("shell_exec", false); !errors.Is(err, ErrToolDenied) {
		t.Fatalf("expected ErrToolDenied for shell_exec in readonly, got %v", err)
	}
}

func TestBalancedProfileProtectsLinuxSystemPaths(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-specific path policy")
	}
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if err := eng.CheckPath("/etc/hosts", true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected writes under /etc to be denied, got %v", err)
	}
	if err := eng.CheckPath("/home/test-user/project/file.txt", true); err != nil {
		t.Fatalf("expected user files to remain writable, got %v", err)
	}
}

func TestCheckPathResolvesSymlinkEscapes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-specific symlink policy")
	}
	root := t.TempDir()
	writable := filepath.Join(root, "writable")
	if err := os.Mkdir(writable, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(writable, "system")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileFull
	cfg.AllowedPaths = []string{writable}
	cfg.AuditLogPath = ""
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if err := eng.CheckPath(filepath.Join(link, "hosts"), true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected symlink escape to be denied, got %v", err)
	}
}

func TestNormalizePathRejectsDanglingSymlinks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux-specific dangling symlink behavior")
	}
	root := t.TempDir()
	link := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "missing"), link); err != nil {
		t.Fatal(err)
	}
	if _, err := normalizePath(link); err == nil {
		t.Fatal("expected a dangling symlink to be rejected")
	}
}

func TestCheckPathTreeBlocksParentOfDeniedPath(t *testing.T) {
	root := t.TempDir()
	secretDir := filepath.Join(root, "secret")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileFull
	cfg.AuditLogPath = ""
	cfg.AllowedPaths = []string{root}
	cfg.DeniedPaths = []string{secretDir}

	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	// Accessing root itself is allowed, but CheckPathTree must reject bulk delete/move of root.
	if err := eng.CheckPath(root, false); err != nil {
		t.Fatalf("expected CheckPath(root) allowed, got %v", err)
	}
	if err := eng.CheckPathTree(root, true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected CheckPathTree(root) to be denied when child is in denied_paths, got %v", err)
	}
}

func TestWindowsExtendedAndDevicePaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific path normalization")
	}
	root := t.TempDir()
	secretDir := filepath.Join(root, "secret")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretFile := filepath.Join(root, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("topsecret"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	cfg.DeniedPaths = []string{secretDir, secretFile}

	eng, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer eng.Close()

	// \\?\ extended-length prefix must not bypass denied_paths or balanced WINDIR protection.
	if err := eng.CheckPath(`\\?\`+filepath.Join(secretDir, "id_rsa"), false); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected extended-length denied path to be blocked, got %v", err)
	}
	if winDir := os.Getenv("WINDIR"); winDir != "" {
		if err := eng.CheckPath(`\\?\`+filepath.Join(winDir, "system32", "test.dll"), true); !errors.Is(err, ErrPathDenied) {
			t.Fatalf("expected extended-length WINDIR write to be blocked, got %v", err)
		}
	}
	if pf := os.Getenv("ProgramFiles"); pf != "" {
		if err := eng.CheckPath(filepath.Join(pf, "App", "evil.dll"), true); !errors.Is(err, ErrPathDenied) {
			t.Fatalf("expected ProgramFiles write to be blocked in balanced profile, got %v", err)
		}
	}

	// Device paths, namespace paths, ADS, trailing dot/space, reserved DOS device names, and UNC must be rejected.
	for _, blocked := range []string{
		`\\.\PhysicalDrive0`,
		`\\?\GLOBALROOT\Device\HarddiskVolume1\Windows\win.ini`,
		`\\?\Volume{12345678-1234-1234-1234-1234567890ab}\Windows\win.ini`,
		secretFile + `::$DATA`,
		secretFile + `:hidden`,
		secretDir + `:stream`,
		secretFile + `.`,
		secretFile + ` `,
		filepath.Join(root, "CON"),
		filepath.Join(root, "NUL.txt"),
		filepath.Join(root, "COM1"),
		filepath.Join(root, "LPT9.log"),
		filepath.Join(root, "CONIN$"),
		`\\attacker.example\share\leak.txt`,
		`\\?\UNC\attacker.example\share\leak.txt`,
	} {
		if err := eng.CheckPath(blocked, false); err == nil {
			t.Fatalf("expected Windows path %q to be rejected", blocked)
		}
	}

	// Policy New must fail closed if a configured path is invalid.
	badCfg := config.DefaultConfig().Policy
	badCfg.AuditLogPath = ""
	badCfg.DeniedPaths = []string{`\\.\PhysicalDrive0`}
	if _, err := New(badCfg); err == nil {
		t.Fatal("expected policy.New to fail closed on invalid denied_paths entry")
	}
}

func TestBalancedCommandRules(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	blocked := []string{
		"format C:",
		"format.com /q D:",
		"diskpart",
		"diskpart.exe /s script.txt",
		"bcdedit /delete {current}",
		`reg delete HKLM\Software\Test`,
		`reg.exe delete "HKLM\Software\Test"`,
		"rm -rf /",
		"rm -fr /",
		"rm -r -f /*",
		"rm -rf / --no-preserve-root",
		`Remove-Item -Recurse C:\Windows`,
		`Remove-Item C:\Windows -Recurse`,
		`ri -r C:/Windows`,
		`del /s C:\Windows\System32`,
		`rd /s /q "C:\Program Files"`,
		`rmdir /s $env:WINDIR`,
		`powershell -EncodedCommand SQBFAFgA`,
		`pwsh.exe -enc SQBFAFgA`,
	}
	for _, cmd := range blocked {
		if err := eng.CheckCommand(cmd); !errors.Is(err, ErrCmdDenied) {
			t.Errorf("expected %q to be blocked by balanced profile, got %v", cmd, err)
		}
	}

	allowed := []string{
		"go test ./...",
		"git status",
		"Remove-Item ./tmp/build -Recurse",
		"rm -rf ./dist",
		"powershell -ExecutionPolicy Bypass -Command Get-Date",
	}
	for _, cmd := range allowed {
		if err := eng.CheckCommand(cmd); err != nil {
			t.Errorf("expected safe command %q to be allowed, got %v", cmd, err)
		}
	}
}

func TestRateLimitAndConfigDeepCopy(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 2
	cfg.DisabledTools = []string{"shell_exec"}

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Mutating returned Config slices must not affect engine state.
	cp := eng.Config()
	cp.DisabledTools[0] = "mutated"
	if eng.Config().DisabledTools[0] != "shell_exec" {
		t.Fatal("Config() did not deep-copy DisabledTools slice")
	}

	if err := eng.CheckTool("fs_read", true); err != nil {
		t.Fatalf("call 1 should pass: %v", err)
	}
	if err := eng.CheckTool("fs_read", true); err != nil {
		t.Fatalf("call 2 should pass: %v", err)
	}
	if err := eng.CheckTool("fs_read", true); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("call 3 should be rate limited, got %v", err)
	}
}

func TestAuditRingBufferUTF8AndRotation(t *testing.T) {
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "audit.jsonl")
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = auditPath

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	// Lower rotation threshold for deterministic test.
	eng.auditMu.Lock()
	eng.auditMaxBytes = 512
	eng.auditMu.Unlock()

	// Test UTF-8 safe truncation (multi-byte Arabic string > 512 bytes).
	longArabic := strings.Repeat("مرحبا", 120)
	eng.RecordAudit(AuditEvent{Tool: "keyboard_action", Transport: "stdio", Args: longArabic, OK: true})
	recent := eng.RecentAudit(1)
	if len(recent) != 1 {
		t.Fatalf("expected 1 audit event, got %d", len(recent))
	}
	if !utf8.ValidString(recent[0].Args) {
		t.Fatalf("truncated audit Args is invalid UTF-8: %q", recent[0].Args)
	}
	if !strings.HasSuffix(recent[0].Args, "...(truncated)") {
		t.Fatalf("expected truncated suffix, got %q", recent[0].Args)
	}

	// Push 250 events to verify circular ring buffer wraparound and log rotation.
	for i := 0; i < 250; i++ {
		eng.RecordAudit(AuditEvent{Tool: "fs_read", Transport: "http", Args: strings.Repeat("x", 40), OK: true, DurationMs: int64(i)})
	}
	all := eng.RecentAudit(0)
	if len(all) != 200 {
		t.Fatalf("expected ring buffer cap 200, got %d", len(all))
	}
	if all[0].DurationMs != 50 || all[199].DurationMs != 249 {
		t.Fatalf("ring buffer order wrong: first=%d last=%d", all[0].DurationMs, all[199].DurationMs)
	}

	// Verify rotated backup file exists.
	if _, err := os.Stat(auditPath + ".1"); err != nil {
		t.Fatalf("expected rotated audit backup %s.1 to exist: %v", auditPath, err)
	}
}

func TestAuditRotationLockedFileNoDataLossAndRecovery(t *testing.T) {
	tmpDir := t.TempDir()
	auditPath := filepath.Join(tmpDir, "audit.jsonl")
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = auditPath

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	eng.auditMu.Lock()
	eng.auditMaxBytes = 256
	eng.auditRetryBackoff = 15 * time.Millisecond
	eng.auditMu.Unlock()

	// Seed initial events just under the threshold.
	eng.RecordAudit(AuditEvent{Tool: "seed_event", Transport: "stdio", Args: strings.Repeat("A", 120), OK: true})
	seedBytes, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS == "windows" {
		// Hold a read-only handle on audit.jsonl to force os.Rename failure during rotation.
		reader, err := os.Open(auditPath)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 6; i++ {
			eng.RecordAudit(AuditEvent{Tool: "locked_event", Transport: "http", Args: strings.Repeat("B", 100), OK: true})
		}
		_ = reader.Close()

		afterLocked, err := os.ReadFile(auditPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(afterLocked) <= len(seedBytes) {
			t.Fatalf("audit log lost data under reader lock: before=%d after=%d", len(seedBytes), len(afterLocked))
		}
		if !strings.HasPrefix(string(afterLocked), string(seedBytes)) {
			t.Fatal("audit log truncated or overwrote original events under reader lock")
		}
		if !strings.Contains(string(afterLocked), "locked_event") {
			t.Fatal("new audit events were not appended while rotation was blocked")
		}

		// After releasing lock and backoff expires, rotation must succeed cleanly.
		time.Sleep(30 * time.Millisecond)
		eng.RecordAudit(AuditEvent{Tool: "post_unlock_event", Transport: "http", Args: "ok", OK: true})
		backupBytes, err := os.ReadFile(auditPath + ".1")
		if err != nil {
			t.Fatalf("expected backup audit.jsonl.1 after unlock: %v", err)
		}
		if !strings.Contains(string(backupBytes), "seed_event") || !strings.Contains(string(backupBytes), "locked_event") {
			t.Fatal("rotated backup missing pre-unlock events")
		}
		curBytes, err := os.ReadFile(auditPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(curBytes), "post_unlock_event") {
			t.Fatal("current audit log missing post_unlock_event")
		}
	}

	// Simulate transient open error (auditFile == nil while hasAuditFile == true) and verify lazy reopen.
	eng.auditMu.Lock()
	if eng.auditFile != nil {
		_ = eng.auditFile.Close()
		eng.auditFile = nil
	}
	eng.auditRetryAfter = time.Now().Add(15 * time.Millisecond)
	eng.auditMu.Unlock()

	time.Sleep(25 * time.Millisecond)
	eng.RecordAudit(AuditEvent{Tool: "lazy_reopen_event", Transport: "stdio", OK: true})
	finalBytes, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(finalBytes), "lazy_reopen_event") {
		t.Fatal("expected RecordAudit to lazily reopen auditFile after transient nil")
	}
}

func TestWindowsTrailingSpaceRejectedOnAllowedPath(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific trailing space validation")
	}
	root := t.TempDir()
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileFull
	cfg.AuditLogPath = ""
	cfg.AllowedPaths = []string{root}

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	for _, bad := range []string{
		filepath.Join(root, "trail_file "),
		filepath.Join(root, "trail_file."),
		`\\?\` + filepath.Join(root, "trail_file "),
		"trail_file ",
	} {
		if err := eng.CheckPath(bad, true); err == nil {
			t.Fatalf("expected Windows trailing-space/dot path %q to be rejected even inside allowed_paths", bad)
		}
	}
	if err := eng.CheckPath(filepath.Join(root, "normal_file.txt"), true); err != nil {
		t.Fatalf("expected normal file to pass: %v", err)
	}
}

func TestBalancedCommandErrorIsHumanReadable(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	for _, cmd := range []string{"powershell -enc AAAA", "diskpart", "rm -rf /"} {
		err := eng.CheckCommand(cmd)
		if !errors.Is(err, ErrCmdDenied) {
			t.Fatalf("expected ErrCmdDenied for %q, got %v", cmd, err)
		}
		msg := err.Error()
		if strings.Contains(msg, "(?i)") || strings.Contains(msg, `\b`) {
			t.Fatalf("CheckCommand(%q) leaked raw regex syntax: %q", cmd, msg)
		}
	}
}

func TestPathWalkCheckerSecurityParity(t *testing.T) {
	root := t.TempDir()
	allowedDir := filepath.Join(root, "allowed")
	deniedSub := filepath.Join(allowedDir, "secret")
	outsideDir := filepath.Join(root, "outside")
	for _, d := range []string{allowedDir, deniedSub, outsideDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	okFile := filepath.Join(allowedDir, "ok.txt")
	deniedFile := filepath.Join(allowedDir, "blocked.txt")
	secretFile := filepath.Join(deniedSub, "key.pem")
	outsideFile := filepath.Join(outsideDir, "ext.txt")
	for _, f := range []string{okFile, deniedFile, secretFile, outsideFile} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileFull
	cfg.AuditLogPath = ""
	cfg.AllowedPaths = []string{allowedDir}
	cfg.DeniedPaths = []string{deniedSub, deniedFile}

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	walker := eng.NewPathWalkChecker(false)
	if err := walker.CheckDir(allowedDir); err != nil {
		t.Fatalf("CheckDir(allowedDir): %v", err)
	}
	if err := walker.CheckEntry(okFile, false, true); err != nil {
		t.Fatalf("expected okFile allowed, got %v", err)
	}
	if err := walker.CheckEntry(deniedFile, false, true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected deniedFile denied via walk checker, got %v", err)
	}
	if err := walker.CheckDir(deniedSub); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected deniedSub denied via CheckDir, got %v", err)
	}
	if err := walker.CheckEntry(outsideFile, false, true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected outsideFile denied via walk checker fallback, got %v", err)
	}
	if runtime.GOOS == "windows" {
		if err := walker.CheckEntry(filepath.Join(allowedDir, "CON.txt"), false, true); err == nil {
			t.Fatal("expected Windows reserved device name rejected by walk checker")
		}
		if err := walker.CheckEntry(filepath.Join(allowedDir, "ok.txt:ads"), false, true); err == nil {
			t.Fatal("expected Windows ADS rejected by walk checker")
		}
	}

	// Pause must immediately block walk checker entries.
	eng.SetPaused(true)
	if err := walker.CheckEntry(okFile, false, true); !errors.Is(err, ErrPaused) {
		t.Fatalf("expected ErrPaused in walk checker, got %v", err)
	}
	eng.SetPaused(false)
}

func TestPolicyGettersAndCheckToolNoRateLimit(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileReadOnly
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 1
	cfg.DisabledTools = []string{"clipboard_get"}

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if eng.Profile() != config.ProfileReadOnly {
		t.Fatalf("Profile() = %q, want readonly", eng.Profile())
	}
	if eng.Paused() {
		t.Fatal("expected Paused() == false initially")
	}
	if eng.ToolAllowed("clipboard_get", true) {
		t.Fatal("disabled tool should not be allowed")
	}
	if eng.ToolAllowed("fs_write", false) {
		t.Fatal("write tool should not be allowed in readonly")
	}
	if !eng.ToolAllowed("fs_read", true) {
		t.Fatal("read-only tool should be allowed in readonly")
	}

	// CheckToolNoRateLimit should not consume the single rate-limit token.
	for i := 0; i < 5; i++ {
		if err := eng.CheckToolNoRateLimit("batch_read", true); err != nil {
			t.Fatalf("CheckToolNoRateLimit iter %d failed: %v", i, err)
		}
	}
	if err := eng.CheckTool("fs_read", true); err != nil {
		t.Fatalf("first real CheckTool should still have its token: %v", err)
	}
	if err := eng.CheckTool("fs_read", true); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("second CheckTool should hit rate limit, got %v", err)
	}

	// Readonly blocks writes in CheckPath and CheckCommand.
	if err := eng.CheckPath(t.TempDir(), true); !errors.Is(err, ErrPathDenied) {
		t.Fatalf("expected ErrPathDenied for write in readonly, got %v", err)
	}
	if err := eng.CheckCommand("echo hi"); !errors.Is(err, ErrToolDenied) {
		t.Fatalf("expected ErrToolDenied for CheckCommand in readonly, got %v", err)
	}
	eng.SetPaused(true)
	if !eng.Paused() {
		t.Fatal("expected Paused() == true")
	}
	if err := eng.CheckToolNoRateLimit("batch_read", true); !errors.Is(err, ErrPaused) {
		t.Fatalf("expected ErrPaused in CheckToolNoRateLimit, got %v", err)
	}
	if err := eng.CheckPath(t.TempDir(), false); !errors.Is(err, ErrPaused) {
		t.Fatalf("expected ErrPaused in CheckPath, got %v", err)
	}
	if err := eng.CheckCommand("echo hi"); !errors.Is(err, ErrPaused) {
		t.Fatalf("expected ErrPaused in CheckCommand, got %v", err)
	}
}

func TestWindowsNTFSJunctionCannotEscapePolicy(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific NTFS junction policy test")
	}
	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	outside := filepath.Join(base, "outside")
	denied := filepath.Join(allowed, "denied")
	toDelete := filepath.Join(base, "ephemeral")
	for _, d := range []string{allowed, outside, denied, toDelete} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outside, "ext.txt"), []byte("outside-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(denied, "secret.txt"), []byte("denied-secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	makeJunction := func(link, target string) {
		t.Helper()
		out, err := exec.Command("cmd.exe", "/C", "mklink", "/J", link, target).CombinedOutput()
		if err != nil {
			t.Fatalf("mklink /J %s -> %s failed: %v (%s)", link, target, err, string(out))
		}
	}
	jOutside := filepath.Join(allowed, "j_outside")
	jDenied := filepath.Join(allowed, "j_denied")
	jDangling := filepath.Join(allowed, "j_dangling")
	makeJunction(jOutside, outside)
	makeJunction(jDenied, denied)
	makeJunction(jDangling, toDelete)
	if err := os.Remove(toDelete); err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig().Policy
	cfg.Profile = config.ProfileBalanced
	cfg.AuditLogPath = ""
	cfg.AllowedPaths = []string{allowed}
	cfg.DeniedPaths = []string{denied}

	eng, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	blockedPaths := []string{
		jOutside,
		filepath.Join(jOutside, "ext.txt"),
		filepath.Join(jOutside, "new_escape.txt"),
		filepath.Join(jOutside, "sub", "nested_escape.txt"),
		jDenied,
		filepath.Join(jDenied, "secret.txt"),
		filepath.Join(jDenied, "new_denied.txt"),
		jDangling,
		filepath.Join(jDangling, "new_dangling.txt"),
	}
	for _, p := range blockedPaths {
		if err := eng.CheckPath(p, false); err == nil {
			t.Fatalf("CheckPath(%q, read) unexpectedly succeeded across NTFS junction", p)
		}
		if err := eng.CheckPath(p, true); err == nil {
			t.Fatalf("CheckPath(%q, write) unexpectedly succeeded across NTFS junction", p)
		}
		if err := eng.CheckPathTree(p, true); err == nil {
			t.Fatalf("CheckPathTree(%q, write) unexpectedly succeeded across NTFS junction", p)
		}
	}

	// PathWalkChecker must also reject junctions (both via CheckDir and CheckEntry with isRegularNonSymlink=false).
	walker := eng.NewPathWalkChecker(false)
	if err := walker.CheckDir(allowed); err != nil {
		t.Fatalf("CheckDir(allowed): %v", err)
	}
	for _, j := range []string{jOutside, jDenied, jDangling} {
		if err := walker.CheckDir(j); err == nil {
			t.Fatalf("walker.CheckDir(%q) unexpectedly allowed junction", j)
		}
		if err := walker.CheckEntry(j, false, false); err == nil {
			t.Fatalf("walker.CheckEntry(%q, false, false) unexpectedly allowed junction", j)
		}
	}
}
