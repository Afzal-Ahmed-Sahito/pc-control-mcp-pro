//go:build windows

package platform

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
	"unsafe"
)

func TestWin32StructABISizes(t *testing.T) {
	// Verify exact 64-bit Windows ABI struct sizes so syscall marshaling cannot silently drift.
	if got := unsafe.Sizeof(winMouseInput{}); got != 40 {
		t.Errorf("sizeof(winMouseInput) = %d, want 40", got)
	}
	if got := unsafe.Sizeof(winKeybdInput{}); got != 40 {
		t.Errorf("sizeof(winKeybdInput) = %d, want 40", got)
	}
	if got := unsafe.Sizeof(shFileOpStructW{}); got != 56 {
		t.Errorf("sizeof(shFileOpStructW) = %d, want 56", got)
	}
	if got := unsafe.Sizeof(comVariant{}); got != 24 {
		t.Errorf("sizeof(comVariant) = %d, want 24", got)
	}
	if got := unsafe.Sizeof(guiThreadInfo{}); got != 72 {
		t.Errorf("sizeof(guiThreadInfo) = %d, want 72", got)
	}
}

func TestSanitizeJSONControlChars(t *testing.T) {
	// LinkedIn accessibility labels can include raw ASCII bell (\x07 / \a) bytes.
	raw := "[{\"name\":\"Awab Ali\x07 commented\",\"control_type\":\"Button\",\"automation_id\":\"btn\x01ok\",\"center_x\":100,\"center_y\":200}]"
	clean := sanitizeJSONControlChars(raw)

	var elems []UIElement
	if err := json.Unmarshal([]byte(clean), &elems); err != nil {
		t.Fatalf("expected sanitized UIA JSON to unmarshal cleanly, got: %v", err)
	}
	if len(elems) != 1 || elems[0].CenterX != 100 || elems[0].CenterY != 200 {
		t.Fatalf("unexpected parsed elements: %+v", elems)
	}
}

func TestParseVirtualKeyAliases(t *testing.T) {
	cases := map[string]struct {
		vk  uint16
		ext bool
	}{
		"add":      {0xBB, false},
		"plus":     {0xBB, false},
		"+":        {0xBB, false},
		"=":        {0xBB, false},
		"subtract": {0xBD, false},
		"minus":    {0xBD, false},
		"-":        {0xBD, false},
		"multiply": {0x6A, false},
		"divide":   {0x6F, false},
		"numpad0":  {0x60, false},
		"numpad9":  {0x69, false},
		"spacebar": {0x20, false},
		"bs":       {0x08, false},
		"apps":     {0x5D, true},
		"rctrl":    {0xA3, true},
		"delete":   {0x2E, true},
		"f12":      {0x7B, false},
		"f13":      {0x7C, false},
		"f18":      {0x81, false},
		"f24":      {0x87, false},
		" ":        {0x20, false},
		"a":        {'A', false},
		"9":        {'9', false},
	}
	for k, want := range cases {
		vk, ext, err := parseVirtualKey(k)
		if err != nil {
			t.Errorf("parseVirtualKey(%q) unexpected error: %v", k, err)
			continue
		}
		if vk != want.vk || ext != want.ext {
			t.Errorf("parseVirtualKey(%q) = (0x%X, %t), want (0x%X, %t)", k, vk, ext, want.vk, want.ext)
		}
		if err := ValidateKeyName(k); err != nil {
			t.Errorf("ValidateKeyName(%q) unexpected error: %v", k, err)
		}
	}
	for _, bad := range []string{"", "   ", "not_a_real_key", "f25", "f0"} {
		if _, _, err := parseVirtualKey(bad); err == nil {
			t.Errorf("expected parseVirtualKey(%q) to return error", bad)
		}
		if err := ValidateKeyName(bad); err == nil {
			t.Errorf("expected ValidateKeyName(%q) to return error", bad)
		}
	}
}

func TestUnicodeRuneStepAndPacing(t *testing.T) {
	// CR is skipped.
	if _, n, delay := unicodeRuneStep('\r'); n != 0 || delay != 0 {
		t.Fatalf("CR: got n=%d delay=%v, want 0, 0", n, delay)
	}
	// LF uses VK_RETURN with safe WinUI 3 / TSF pacing.
	buf, n, delay := unicodeRuneStep('\n')
	if n != 2 || buf[0].KI.VK != 0x0D || buf[1].KI.VK != 0x0D || (buf[1].KI.Flags&keyEventFKeyUp) == 0 || delay < 10*time.Millisecond {
		t.Fatalf("LF: got n=%d vk=(0x%X,0x%X) delay=%v", n, buf[0].KI.VK, buf[1].KI.VK, delay)
	}
	// Tab uses VK_TAB with safe pacing.
	buf, n, delay = unicodeRuneStep('\t')
	if n != 2 || buf[0].KI.VK != 0x09 || delay < 8*time.Millisecond {
		t.Fatalf("TAB: got n=%d vk=0x%X delay=%v", n, buf[0].KI.VK, delay)
	}
	// BMP char uses KEYEVENTF_UNICODE down+up with safe >=9ms pacing for Win11 Notepad.
	buf, n, delay = unicodeRuneStep('é')
	if n != 2 || buf[0].KI.Scan != uint16('é') || (buf[0].KI.Flags&keyEventFUnicode) == 0 || (buf[1].KI.Flags&(keyEventFUnicode|keyEventFKeyUp)) != (keyEventFUnicode|keyEventFKeyUp) || delay < 9*time.Millisecond {
		t.Fatalf("BMP rune: got n=%d scan=0x%X flags=(0x%X,0x%X) delay=%v", n, buf[0].KI.Scan, buf[0].KI.Flags, buf[1].KI.Flags, delay)
	}
	// Non-BMP emoji uses UTF-16 surrogate pair (4 events) with safe pacing.
	buf, n, delay = unicodeRuneStep('🚀')
	if n != 4 || buf[0].KI.Scan != 0xD83D || buf[2].KI.Scan != 0xDE80 || delay < 10*time.Millisecond {
		t.Fatalf("surrogate rune: got n=%d scans=(0x%X,0x%X) delay=%v", n, buf[0].KI.Scan, buf[2].KI.Scan, delay)
	}
	// Empty text is a no-op; cancelled context returns immediately.
	if err := sendUnicodeText(context.Background(), ""); err != nil {
		t.Fatalf("empty sendUnicodeText: %v", err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sendUnicodeText(cancelled, "abc"); err == nil {
		t.Fatal("expected cancelled sendUnicodeText to fail")
	}

	// Safe ASCII VK classification excludes punctuation/dead-key candidates and non-ASCII.
	for _, r := range []rune{'a', 'Z', '0', '9', ' '} {
		if !isSafeASCIIVKChar(r) {
			t.Errorf("expected isSafeASCIIVKChar(%q) == true", r)
		}
	}
	for _, r := range []rune{'!', ':', '`', '\'', '"', 'é', 'م', '日', '🚀', '\n'} {
		if isSafeASCIIVKChar(r) {
			t.Errorf("expected isSafeASCIIVKChar(%q) == false", r)
		}
	}
	if _, _, _, ok := resolveASCIIVirtualKey('a', 0, false); ok {
		t.Error("expected resolveASCIIVirtualKey with zero HKL to fall back to Unicode")
	}
	// Verify CapsLock inversion logic using active thread keyboard layout.
	hkl, _, _ := procGetKeyboardLayout.Call(0)
	if hkl != 0 {
		if vk, _, shift, ok := resolveASCIIVirtualKey('A', hkl, false); ok {
			if vk != 'A' || !shift {
				t.Errorf("resolveASCIIVirtualKey('A', caps=false) = (0x%X, shift=%t), want ('A', true)", vk, shift)
			}
		}
		if vk, _, shift, ok := resolveASCIIVirtualKey('A', hkl, true); ok {
			if vk != 'A' || shift {
				t.Errorf("resolveASCIIVirtualKey('A', caps=true) = (0x%X, shift=%t), want ('A', false)", vk, shift)
			}
		}
		if vk, _, shift, ok := resolveASCIIVirtualKey('a', hkl, true); ok {
			if vk != 'A' || !shift {
				t.Errorf("resolveASCIIVirtualKey('a', caps=true) = (0x%X, shift=%t), want ('A', true)", vk, shift)
			}
		}
	}
}

func TestMouseButtonFlagsAndActionValidation(t *testing.T) {
	for _, tc := range []struct {
		btn      string
		wantDown uint32
		wantUp   uint32
	}{
		{"", mouseEventFLeftDown, mouseEventFLeftUp},
		{"left", mouseEventFLeftDown, mouseEventFLeftUp},
		{" LEFT ", mouseEventFLeftDown, mouseEventFLeftUp},
		{"right", mouseEventFRightDown, mouseEventFRightUp},
		{"middle", mouseEventFMiddleDown, mouseEventFMiddleUp},
	} {
		d, u, err := mouseButtonFlags(tc.btn)
		if err != nil || d != tc.wantDown || u != tc.wantUp {
			t.Errorf("mouseButtonFlags(%q) = (0x%X, 0x%X, %v), want (0x%X, 0x%X, nil)", tc.btn, d, u, err, tc.wantDown, tc.wantUp)
		}
	}
	for _, bad := range []string{"bogus_btn", "x1", "side"} {
		if _, _, err := mouseButtonFlags(bad); err == nil {
			t.Errorf("expected mouseButtonFlags(%q) to fail", bad)
		}
	}

	b := New()
	defer b.Close()
	if err := b.MouseAction(context.Background(), MouseActionRequest{Action: "down", Button: "bogus_btn"}); err == nil || !strings.Contains(err.Error(), "left, right, or middle") {
		t.Errorf("expected MouseAction invalid button error, got: %v", err)
	}
	if err := b.MouseAction(context.Background(), MouseActionRequest{Action: "triple_click"}); err == nil || !strings.Contains(err.Error(), "middle_click") {
		t.Errorf("expected MouseAction unsupported action to list valid options, got: %v", err)
	}
	if err := b.KeyboardAction(context.Background(), KeyboardActionRequest{Action: "mash"}); err == nil || !strings.Contains(err.Error(), "type_text") {
		t.Errorf("expected KeyboardAction unsupported action to list valid options, got: %v", err)
	}
	if err := b.KeyboardAction(context.Background(), KeyboardActionRequest{Action: "key_combo"}); err == nil {
		t.Error("expected empty key_combo to fail")
	}
	if err := b.KeyboardAction(context.Background(), KeyboardActionRequest{Action: "key_press", Key: "not_a_key"}); err == nil {
		t.Error("expected unknown key_press to fail")
	}
}

func TestNormalizeMouseCoordExactPixelRoundtrip(t *testing.T) {
	configs := []struct {
		name         string
		origin, span int
	}{
		{"primary_1080p", 0, 1920},
		{"primary_4k", 0, 3840},
		{"negative_left_dual", -1920, 3840},
		{"negative_top_dual", -1080, 2160},
	}
	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			// Verify every single physical pixel in [origin, origin+span) maps back 1:1
			// under Windows' SendInput inverse formula: origin + floor(dx * span / 65536).
			for p := cfg.origin; p < cfg.origin+cfg.span; p++ {
				dx := normalizeMouseCoord(p, cfg.origin, cfg.span)
				if dx < 0 || dx > 65535 {
					t.Fatalf("dx=%d out of [0,65535] for pixel %d", dx, p)
				}
				got := cfg.origin + int((int64(dx)*int64(cfg.span))/65536)
				if got != p {
					t.Fatalf("pixel %d -> dx=%d -> Windows pixel %d (off by %d)", p, dx, got, got-p)
				}
			}
			// Out-of-bounds clamping
			if got := normalizeMouseCoord(cfg.origin-500, cfg.origin, cfg.span); got != 0 {
				t.Errorf("below origin clamped to %d, want 0", got)
			}
			if got := normalizeMouseCoord(cfg.origin+cfg.span+500, cfg.origin, cfg.span); got != 65535 {
				t.Errorf("above span clamped to %d, want 65535", got)
			}
		})
	}
}

func TestSleepCtxCancelsPromptly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err := sleepCtx(ctx, 2*time.Second)
	if err == nil {
		t.Fatal("expected sleepCtx to return context error")
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("sleepCtx did not wake promptly on cancel: %v", time.Since(start))
	}
}

func TestValidateRecyclePathRejectsUnsafeInputs(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"C:\\temp\\a.txt\x00C:\\Windows\\win.ini",
		"C:\\temp\\*",
		"C:\\temp\\file?.txt",
		`\\?\C:\temp\a.txt`,
		`\\.\PhysicalDrive0`,
		`\\fileserver\share\file.txt`,
	}
	for _, p := range bad {
		if _, err := validateRecyclePath(p); err == nil {
			t.Errorf("expected validateRecyclePath(%q) to fail", p)
		}
	}
	good := filepath.Join(t.TempDir(), "safe.txt")
	if got, err := validateRecyclePath(good); err != nil || got == "" {
		t.Errorf("expected validateRecyclePath(%q) to succeed, got (%q, %v)", good, got, err)
	}
}

func TestKillProcessGuards(t *testing.T) {
	b := New()
	defer b.Close()

	for _, pid := range []uint32{0, 4, uint32(os.Getpid())} {
		if err := b.KillProcess(context.Background(), pid, true); err == nil {
			t.Errorf("expected KillProcess(%d) to be refused", pid)
		}
	}
}

func TestListProcessesAndWindows(t *testing.T) {
	b := New()
	defer b.Close()

	procs, err := b.ListProcesses(context.Background(), "")
	if err != nil {
		t.Fatalf("ListProcesses failed: %v", err)
	}
	if len(procs) == 0 {
		t.Fatal("ListProcesses returned 0 processes")
	}
	myPID := uint32(os.Getpid())
	foundSelf := false
	for _, p := range procs {
		if p.PID == myPID {
			foundSelf = true
			if p.Threads == 0 {
				t.Errorf("expected self process PID %d to report >0 threads", myPID)
			}
			break
		}
	}
	if !foundSelf {
		t.Errorf("current process PID %d not found in ListProcesses output", myPID)
	}

	// Verify smoothMouse atomic setter/getter concurrency under -race.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			b.SetSmoothMouse(i%2 == 0)
		}
	}()
	go func() {
		defer wg.Done()
		wb := b.(*windowsBackend)
		for i := 0; i < 100; i++ {
			_ = wb.smoothMouse.Load()
		}
	}()
	wg.Wait()
}

func TestCallbackSlotStability(t *testing.T) {
	// Go's Windows runtime has a fixed 2000-slot syscall.NewCallback table.
	// Exceeding 2000 invocations proves neither EnumDisplayMonitors nor EnumWindows leaks callback slots.
	for i := 0; i < 2100; i++ {
		if _, err := enumerateDisplays(); err != nil {
			t.Fatalf("enumerateDisplays call %d failed: %v", i, err)
		}
	}
	b := New()
	defer b.Close()
	for i := 0; i < 2100; i++ {
		if _, err := b.ListWindows(context.Background(), "unlikely-filter-xyz"); err != nil {
			t.Fatalf("ListWindows call %d failed: %v", i, err)
		}
	}
}

func TestManageWindowAndLaunchAppValidation(t *testing.T) {
	b := New()
	defer b.Close()

	if _, err := b.ManageWindow(context.Background(), WindowManageRequest{Handle: 0xDEADBEEF, Action: "focus"}); err == nil {
		t.Error("expected ManageWindow with invalid handle to fail")
	}
	if err := b.LaunchApp(context.Background(), "   ", "", ""); err == nil {
		t.Error("expected LaunchApp with blank target to fail")
	}
	if err := b.PowerAction(context.Background(), "brightness", 150); err == nil {
		t.Error("expected out-of-range brightness to fail")
	}
	if err := b.PowerAction(context.Background(), "invalid_action", 50); err == nil {
		t.Error("expected invalid power action to fail")
	}
	if err := b.MediaControl(context.Background(), "invalid_action", 1); err == nil {
		t.Error("expected invalid media action to fail")
	}
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.MediaControl(cancelledCtx, "volume_up", 5); err == nil {
		t.Error("expected cancelled MediaControl to return context error")
	}
}

func TestUIANormalizationAndLiveCOMInspect(t *testing.T) {
	if got := normalizeUIAQuery("  \u201cHello\u201d   \u2018World\u2019\t "); got != `"hello" 'world'` {
		t.Fatalf("normalizeUIAQuery = %q, want %q", got, `"hello" 'world'`)
	}
	if got := cleanUIAText("a\x07b\x01c"); got != "a b c" {
		t.Fatalf("cleanUIAText = %q, want %q", got, "a b c")
	}

	b := New().(*windowsBackend)
	defer b.Close()

	// Invalid & overflow handles must fail cleanly without hanging.
	if _, _, err := b.InspectUI(context.Background(), UIInspectOptions{WindowHandle: math.MaxUint64}); err == nil {
		t.Error("expected overflow WindowHandle to fail")
	}
	if _, _, err := b.InspectUI(context.Background(), UIInspectOptions{WindowHandle: 0xDEADBEEF}); err == nil {
		t.Error("expected invalid WindowHandle to fail")
	}

	// Test live COM UIAutomation against real visible window(s) on this host.
	wins, err := b.ListWindows(context.Background(), "")
	if err != nil {
		t.Fatalf("ListWindows failed: %v", err)
	}
	if len(wins) == 0 {
		t.Skip("no visible top-level windows available on host")
	}
	elems, err := b.comUIA.query(context.Background(), uintptr(wins[0].Handle), 50, true, "")
	if err != nil {
		t.Fatalf("COM UIA query failed on live window %q: %v", wins[0].Title, err)
	}
	for _, el := range elems {
		if el.Width <= 1 || el.Height <= 1 {
			t.Errorf("unexpected degenerate element bounds: %+v", el)
		}
		if el.ControlType == "" {
			t.Errorf("missing control_type on element: %+v", el)
		}
	}
}

func envValues(env []string, key string) []string {
	var vals []string
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); strings.EqualFold(k, key) {
			vals = append(vals, v)
		}
	}
	return vals
}

func TestBuildNotifyCommandIsolatesUntrustedInput(t *testing.T) {
	t.Setenv(notifyTitleEnvKey, "stale-title")
	t.Setenv(notifyMessageEnvKey, "stale-message")

	titlePayload := "Alert $(whoami) $env:USERNAME \"q\" 'sq' `bt`\x00\x07\x7F\uFFFE\uFFFF"
	msgPayload := "Done \"); Start-Process calc.exe; # $(Set-Content -Path $env:TEMP\\poc.txt -Value (whoami)) `n\t\r\n\x00\x01\x1F\x7F\uFFFE\uFFFF<tag>&</tag>"

	cmd := buildNotifyCommand(context.Background(), titlePayload, msgPayload)

	wantArgs := []string{resolveWindowsPowerShell(), "-NoProfile", "-NonInteractive", "-Command", notifyToastScript}
	if len(cmd.Args) != len(wantArgs) {
		t.Fatalf("cmd.Args len = %d, want %d", len(cmd.Args), len(wantArgs))
	}
	for i := range wantArgs {
		if cmd.Args[i] != wantArgs[i] {
			t.Fatalf("cmd.Args[%d] = %q, want %q", i, cmd.Args[i], wantArgs[i])
		}
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow {
		t.Fatalf("expected cmd.SysProcAttr.HideWindow = true, got %+v", cmd.SysProcAttr)
	}
	if cmd.WaitDelay != powershellWaitDelay {
		t.Fatalf("cmd.WaitDelay = %v, want %v", cmd.WaitDelay, powershellWaitDelay)
	}
	joinedArgs := strings.Join(cmd.Args, "\n")
	for _, tok := range []string{"$(whoami)", "$env:USERNAME", "Start-Process", "Set-Content", "`bt`", "\x00"} {
		if strings.Contains(joinedArgs, tok) {
			t.Errorf("cmd.Args contains untrusted payload token %q", tok)
		}
	}
	for _, cast := range []string{"[string]$env:GEMINI_PC_NOTIFY_TITLE", "[string]$env:GEMINI_PC_NOTIFY_MESSAGE"} {
		if !strings.Contains(notifyToastScript, cast) {
			t.Errorf("notifyToastScript missing %s", cast)
		}
	}

	titles := envValues(cmd.Env, notifyTitleEnvKey)
	msgs := envValues(cmd.Env, notifyMessageEnvKey)
	wantTitle := "Alert $(whoami) $env:USERNAME \"q\" 'sq' `bt`"
	wantMsg := "Done \"); Start-Process calc.exe; # $(Set-Content -Path $env:TEMP\\poc.txt -Value (whoami)) `n\t\r\n<tag>&</tag>"
	if len(titles) != 1 || titles[0] != wantTitle {
		t.Errorf("%s = %q, want [%q]", notifyTitleEnvKey, titles, wantTitle)
	}
	if len(msgs) != 1 || msgs[0] != wantMsg {
		t.Errorf("%s = %q, want [%q]", notifyMessageEnvKey, msgs, wantMsg)
	}

	for _, emptyTitle := range []string{"", "   \t\n", "\x00\x07\x7F\uFFFE\uFFFF"} {
		emptyCmd := buildNotifyCommand(context.Background(), emptyTitle, "")
		if got := envValues(emptyCmd.Env, notifyTitleEnvKey); len(got) != 1 || got[0] != "PC Control" {
			t.Errorf("emptyTitle=%q: title env = %q, want [\"PC Control\"]", emptyTitle, got)
		}
		if got := envValues(emptyCmd.Env, notifyMessageEnvKey); len(got) != 1 || got[0] != "" {
			t.Errorf("emptyTitle=%q: message env = %q, want [\"\"]", emptyTitle, got)
		}
	}
}

func TestSanitizeToastTextAndEnv(t *testing.T) {
	var raw strings.Builder
	for r := rune(0); r < 0x20; r++ {
		raw.WriteRune(r)
	}
	raw.WriteString("ok\x7F\uFFFE\uFFFFend")
	if got := sanitizeToastText(raw.String(), maxNotifyTitleRunes); got != "\t\n\rokend" {
		t.Fatalf("sanitizeToastText = %q, want %q", got, "\t\n\rokend")
	}

	cappedTitle := sanitizeToastText("\x00"+strings.Repeat("日", maxNotifyTitleRunes+50), maxNotifyTitleRunes)
	if !utf8.ValidString(cappedTitle) || utf8.RuneCountInString(cappedTitle) != maxNotifyTitleRunes {
		t.Errorf("capped title valid=%t runes=%d, want %d", utf8.ValidString(cappedTitle), utf8.RuneCountInString(cappedTitle), maxNotifyTitleRunes)
	}
	cappedMsg := sanitizeToastText(strings.Repeat("é", maxNotifyMsgRunes+100), maxNotifyMsgRunes)
	if !utf8.ValidString(cappedMsg) || utf8.RuneCountInString(cappedMsg) != maxNotifyMsgRunes {
		t.Errorf("capped msg valid=%t runes=%d, want %d", utf8.ValidString(cappedMsg), utf8.RuneCountInString(cappedMsg), maxNotifyMsgRunes)
	}

	base := []string{
		"PATH=C:\\Windows",
		"gemini_pc_notify_title=old-lower",
		"GEMINI_PC_NOTIFY_TITLE=old-upper",
		"Gemini_Pc_Notify_Message=old-mixed",
		"OTHER=keep",
	}
	orig := append([]string(nil), base...)
	env := notifyCommandEnv(base, "NewTitle", "")
	for i := range base {
		if base[i] != orig[i] {
			t.Fatalf("notifyCommandEnv mutated input slice at %d", i)
		}
	}
	want := []string{"PATH=C:\\Windows", "OTHER=keep", "GEMINI_PC_NOTIFY_TITLE=NewTitle", "GEMINI_PC_NOTIFY_MESSAGE="}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Errorf("notifyCommandEnv = %q, want %q", env, want)
	}
}

func TestPowerShellCommandHardening(t *testing.T) {
	if got := resolveWindowsPowerShellFromRoot(""); got != "powershell.exe" {
		t.Fatalf("empty SystemRoot: got %q, want powershell.exe", got)
	}
	if got := resolveWindowsPowerShellFromRoot(t.TempDir()); got != "powershell.exe" {
		t.Fatalf("missing binary under SystemRoot: got %q, want powershell.exe", got)
	}

	fakeRoot := t.TempDir()
	fakeExe := filepath.Join(fakeRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if err := os.MkdirAll(filepath.Dir(fakeExe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeExe, []byte("stub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := resolveWindowsPowerShellFromRoot(fakeRoot); got != fakeExe {
		t.Fatalf("existing binary under SystemRoot: got %q, want %q", got, fakeExe)
	}

	if sysRoot := os.Getenv("SystemRoot"); sysRoot != "" {
		wantHost := filepath.Join(sysRoot, "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
		if _, err := os.Stat(wantHost); err == nil {
			if got := resolveWindowsPowerShell(); !strings.EqualFold(got, wantHost) {
				t.Fatalf("resolveWindowsPowerShell() = %q, want %q (case-insensitive)", got, wantHost)
			}
		}
	}

	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"nil_ctx", nil},
		{"with_ctx", context.Background()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newHiddenPowerShellCommand(tc.ctx, "Write-Output ok")
			if cmd.SysProcAttr == nil || !cmd.SysProcAttr.HideWindow {
				t.Fatalf("expected HideWindow=true, got %+v", cmd.SysProcAttr)
			}
			if cmd.WaitDelay != 2*time.Second {
				t.Fatalf("WaitDelay = %v, want 2s", cmd.WaitDelay)
			}
			if len(cmd.Args) != 5 || cmd.Args[0] != resolveWindowsPowerShell() || cmd.Args[4] != "Write-Output ok" {
				t.Fatalf("unexpected cmd.Args: %q", cmd.Args)
			}
		})
	}
}

func BenchmarkCaptureScreen(b *testing.B) {
	p := New()
	defer p.Close()
	ctx := context.Background()
	opts := ScreenCaptureOptions{DisplayIndex: 0, MaxWidth: 1280, Quality: 75}
	// Warm up cached DIB and display list.
	if _, err := p.CaptureScreen(ctx, opts); err != nil {
		b.Skipf("CaptureScreen unavailable in test environment: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.CaptureScreen(ctx, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkListProcesses(b *testing.B) {
	p := New()
	defer p.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.ListProcesses(ctx, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkListWindows(b *testing.B) {
	p := New()
	defer p.Close()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := p.ListWindows(ctx, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkUIInspect(b *testing.B) {
	p := New().(*windowsBackend)
	defer p.Close()
	ctx := context.Background()
	wins, err := p.ListWindows(ctx, "")
	if err != nil || len(wins) == 0 {
		b.Skip("no visible windows to benchmark UIInspect")
	}
	opts := UIInspectOptions{WindowHandle: wins[0].Handle, MaxElements: 150, InteractiveOnly: true}
	if _, _, err := p.InspectUI(ctx, opts); err != nil {
		b.Skipf("InspectUI unavailable: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := p.InspectUI(ctx, opts); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRecyclePathMissingAndErrorMapping(t *testing.T) {
	b := New()
	defer b.Close()

	missing := filepath.Join(t.TempDir(), "does-not-exist.txt")
	err := b.RecyclePath(context.Background(), missing)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RecyclePath(missing) = %v, want os.ErrNotExist", err)
	}

	if err := formatSHFileOpError(2, missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("code 2: got %v, want os.ErrNotExist", err)
	}
	if err := formatSHFileOpError(3, missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("code 3: got %v, want os.ErrNotExist", err)
	}
	if err := formatSHFileOpError(5, missing); !errors.Is(err, os.ErrPermission) {
		t.Errorf("code 5: got %v, want os.ErrPermission", err)
	}
	if err := formatSHFileOpError(0x78, missing); !errors.Is(err, os.ErrPermission) {
		t.Errorf("code 0x78: got %v, want os.ErrPermission", err)
	}
	if err := formatSHFileOpError(32, missing); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("code 32: got %v, want in-use message", err)
	}
	if err := formatSHFileOpError(99, missing); err == nil || !strings.Contains(err.Error(), "code 99") {
		t.Errorf("code 99: got %v, want code 99 message", err)
	}
}

func TestCaptureScreenValidationAndPaths(t *testing.T) {
	b := New()
	defer b.Close()
	ctx := context.Background()

	// Partial / negative crop regions must be rejected instead of capturing full monitor.
	for _, tc := range [][2]int{{200, 0}, {0, 200}, {-10, 100}, {100, -10}, {-5, -5}} {
		if _, err := b.CaptureScreen(ctx, ScreenCaptureOptions{RegionW: tc[0], RegionH: tc[1]}); err == nil {
			t.Errorf("expected partial crop region %v to fail", tc)
		}
	}

	// Out-of-range display index and invalid window handle must fail cleanly.
	if _, err := b.CaptureScreen(ctx, ScreenCaptureOptions{DisplayIndex: 99}); err == nil {
		t.Error("expected out-of-range display_index to fail")
	}
	if _, err := b.CaptureScreen(ctx, ScreenCaptureOptions{WindowHandle: 0xDEADBEEF}); err == nil {
		t.Error("expected invalid WindowHandle to fail")
	}

	// Cancelled context fails promptly.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := b.CaptureScreen(cancelled, ScreenCaptureOptions{}); err == nil {
		t.Error("expected cancelled CaptureScreen to fail")
	}

	// Valid small region capture, primary monitor, virtual desktop (-1), foreground monitor (-2).
	for _, tc := range []struct {
		name string
		opts ScreenCaptureOptions
	}{
		{"region", ScreenCaptureOptions{RegionX: 0, RegionY: 0, RegionW: 64, RegionH: 48, MaxWidth: 64, Quality: 75}},
		{"primary", ScreenCaptureOptions{DisplayIndex: 0, MaxWidth: 320, Quality: 70}},
		{"virtual", ScreenCaptureOptions{DisplayIndex: -1, MaxWidth: 320, Quality: 70}},
		{"foreground_monitor", ScreenCaptureOptions{DisplayIndex: -2, MaxWidth: 320, Quality: 70}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := b.CaptureScreen(ctx, tc.opts)
			if err != nil {
				t.Fatalf("CaptureScreen(%s) failed: %v", tc.name, err)
			}
			if len(res.JPEG) < 100 || res.MIMEType != "image/jpeg" || res.ImageWidth <= 0 || res.ImageHeight <= 0 {
				t.Fatalf("unexpected CaptureScreen(%s) result: w=%d h=%d bytes=%d", tc.name, res.ImageWidth, res.ImageHeight, len(res.JPEG))
			}
		})
	}
}

func TestEmptyListProcessesAndWindowsSerializeAsEmptyArray(t *testing.T) {
	b := New()
	defer b.Close()
	ctx := context.Background()

	procs, err := b.ListProcesses(ctx, "definitely-no-matching-process-xyz-99999")
	if err != nil {
		t.Fatalf("ListProcesses failed: %v", err)
	}
	if procs == nil {
		t.Fatal("ListProcesses returned nil slice instead of empty slice")
	}
	pb, err := json.Marshal(procs)
	if err != nil || string(pb) != "[]" {
		t.Fatalf("ListProcesses JSON = %s (err=%v), want []", string(pb), err)
	}

	wins, err := b.ListWindows(ctx, "definitely-no-matching-window-xyz-99999")
	if err != nil {
		t.Fatalf("ListWindows failed: %v", err)
	}
	if wins == nil {
		t.Fatal("ListWindows returned nil slice instead of empty slice")
	}
	wb, err := json.Marshal(wins)
	if err != nil || string(wb) != "[]" {
		t.Fatalf("ListWindows JSON = %s (err=%v), want []", string(wb), err)
	}
}

func TestSystemInfoInitDPIAndListDisplaysCache(t *testing.T) {
	b := New()
	defer b.Close()
	if err := b.InitDPI(); err != nil {
		t.Fatalf("InitDPI failed: %v", err)
	}
	info, err := b.SystemInfo(context.Background())
	if err != nil {
		t.Fatalf("SystemInfo failed: %v", err)
	}
	if info.OS != "windows" || info.NumCPU <= 0 || info.TotalMemoryMB == 0 {
		t.Fatalf("unexpected SystemInfo: %+v", info)
	}
	d1, err := b.ListDisplays(context.Background())
	if err != nil || len(d1) == 0 || !d1[0].Primary {
		t.Fatalf("ListDisplays #1 failed: d=%+v err=%v", d1, err)
	}
	d2, err := b.ListDisplays(context.Background())
	if err != nil || len(d2) != len(d1) {
		t.Fatalf("ListDisplays #2 (cached) failed: d=%+v err=%v", d2, err)
	}

	// ManageWindow validation paths.
	if _, err := b.ManageWindow(context.Background(), WindowManageRequest{Action: "focus"}); err == nil {
		t.Error("expected missing handle/title to fail")
	}
	if _, err := b.ManageWindow(context.Background(), WindowManageRequest{TitleContains: "definitely-no-window-xyz-99999", Action: "focus"}); err == nil {
		t.Error("expected non-matching title to fail")
	}
	wins, _ := b.ListWindows(context.Background(), "")
	if len(wins) > 0 {
		if _, err := b.ManageWindow(context.Background(), WindowManageRequest{Handle: wins[0].Handle, Action: "bogus"}); err == nil || !strings.Contains(err.Error(), "move_resize") {
			t.Errorf("expected unsupported window action error listing valid options, got: %v", err)
		}
		if _, err := b.ManageWindow(context.Background(), WindowManageRequest{Handle: wins[0].Handle, Action: "move_resize", Width: 0, Height: 100}); err == nil {
			t.Error("expected move_resize with zero width to fail")
		}
	}
}

func TestCOMUIAWorkerCloseBoundsHungWorker(t *testing.T) {
	w := &comUIAWorker{
		reqCh:  make(chan comUIAReq),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}), // intentionally never closed to simulate hung COM call
	}
	start := time.Now()
	w.closeWithTimeout(50 * time.Millisecond)
	elapsed := time.Since(start)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("closeWithTimeout blocked too long on hung COM worker: %v", elapsed)
	}
	if err := w.ensureStarted(); err == nil {
		t.Fatal("expected closed comUIAWorker to reject ensureStarted")
	}
}

func TestUIAWorkerCloseUnblocksInFlightQuery(t *testing.T) {
	// Simulate an active uiaWorker whose stdout never replies while query() holds w.mu.
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	defer inR.Close()
	defer inW.Close()
	defer outR.Close()
	defer outW.Close()

	// Drain stdin writes so query()'s fmt.Fprintf does not block.
	go func() {
		_, _ = io.Copy(io.Discard, inR)
	}()

	// Use a harmless sleeping subprocess that can be killed by close().
	cmd := exec.Command("cmd.exe", "/C", "ping -n 30 127.0.0.1 >nul")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start dummy process: %v", err)
	}

	stopCtx, stopCancel := context.WithCancel(context.Background())
	w := &uiaWorker{
		stopCtx:    stopCtx,
		stopCancel: stopCancel,
		activeProc: cmd.Process,
		cmd:        cmd,
		stdin:      inW,
		stdoutPipe: outR,
		stdout:     bufio.NewReader(outR),
	}

	errCh := make(chan error, 1)
	go func() {
		_, err := w.query(context.Background(), 1234, 10, true, "")
		errCh <- err
	}()

	time.Sleep(40 * time.Millisecond)
	start := time.Now()
	// Closing outW unblocks the simulated ReadString when close() kills the process & closes pipes.
	go func() {
		<-stopCtx.Done()
		_ = outW.Close()
	}()
	w.close()
	elapsed := time.Since(start)
	if elapsed > 1*time.Second {
		t.Fatalf("uiaWorker.close() deadlocked behind in-flight query: %v", elapsed)
	}
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected in-flight query to return error on close")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("in-flight query did not exit after close()")
	}
}

func TestNormalizeUIAQueryFastPaths(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   \t\r\n  ", ""},
		{"save", "save"},
		{"save draft", "save draft"},
		{"  save draft  ", "save draft"},
		{"Save   Draft\tNow", "save draft now"},
		{"  \u201cHello\u201d   \u2018World\u2019\t ", `"hello" 'world'`},
		{"Café  مرحبا", "café مرحبا"},
	}
	for _, tc := range cases {
		if got := normalizeUIAQuery(tc.in); got != tc.want {
			t.Errorf("normalizeUIAQuery(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Already-normalized ASCII input must allocate 0 bytes.
	allocs := testing.AllocsPerRun(100, func() {
		_ = normalizeUIAQuery("save button")
	})
	if allocs != 0 {
		t.Errorf("normalizeUIAQuery fast path allocated %.1f allocs/op, want 0", allocs)
	}
}

func BenchmarkNormalizeUIAQuery(b *testing.B) {
	b.Run("ascii_lowercase_fastpath", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = normalizeUIAQuery("save button")
		}
	})
	b.Run("ascii_mixed_case", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = normalizeUIAQuery("  Save   Button  ")
		}
	})
	b.Run("unicode_smart_quotes", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = normalizeUIAQuery("  \u201cSave\u201d  \u2018Draft\u2019 ")
		}
	})
}

// TestLiveNotepadTypeTextLossless is an opt-in live desktop regression test for BUG-H1
// (Windows 11 WinUI 3 Notepad character drops/stuttering). Run with GEMINI_PC_MCP_TEST_DESKTOP=1.
func TestLiveNotepadTypeTextLossless(t *testing.T) {
	if os.Getenv("GEMINI_PC_MCP_TEST_DESKTOP") != "1" {
		t.Skip("set GEMINI_PC_MCP_TEST_DESKTOP=1 to run live Windows 11 Notepad typing test")
	}

	b := New().(*windowsBackend)
	defer b.Close()
	_ = b.InitDPI()
	ctx := context.Background()

	payloads := []struct {
		name string
		text string
	}{
		{
			name: "ascii_64",
			text: "ABCDEFGHIJKLMNOPQRSTUVWXYZ abcdefghijklmnopqrstuvwxyz 0123456789",
		},
		{
			name: "mixed_unicode_multiline",
			text: "Notepad Win11 E2E: The quick brown fox 0123456789! Café مرحبا 日本語 🚀\nLine 2 after Enter",
		},
	}

	tmpDir := t.TempDir()
	for _, payload := range payloads {
		for run := 1; run <= 5; run++ {
			t.Run(fmt.Sprintf("%s_run%d", payload.name, run), func(t *testing.T) {
				fileName := fmt.Sprintf("notepad_test_%s_run%d.txt", payload.name, run)
				filePath := filepath.Join(tmpDir, fileName)
				if err := os.WriteFile(filePath, nil, 0o600); err != nil {
					t.Fatal(err)
				}

				cmd := exec.Command("notepad.exe", filePath)
				if err := cmd.Start(); err != nil {
					t.Fatalf("start notepad: %v", err)
				}
				var hwnd uint64
				defer func() {
					if hwnd != 0 {
						_, _ = b.ManageWindow(ctx, WindowManageRequest{Handle: hwnd, Action: "close"})
						time.Sleep(250 * time.Millisecond)
					}
					if cmd.Process != nil {
						_ = cmd.Process.Kill()
						_, _ = cmd.Process.Wait()
					}
				}()

				// Wait for the Notepad window matching our unique temp filename.
				deadline := time.Now().Add(8 * time.Second)
				for time.Now().Before(deadline) {
					wins, _ := b.ListWindows(ctx, fileName)
					if len(wins) > 0 {
						hwnd = wins[0].Handle
						break
					}
					time.Sleep(150 * time.Millisecond)
				}
				if hwnd == 0 {
					t.Fatalf("Notepad window for %q did not appear", fileName)
				}

				if _, err := b.ManageWindow(ctx, WindowManageRequest{
					Handle: hwnd, Action: "move_resize", X: 140, Y: 100, Width: 760, Height: 480,
				}); err != nil {
					t.Fatalf("move_resize Notepad: %v", err)
				}
				time.Sleep(250 * time.Millisecond)

				// Click inside the Notepad text editor area via UIA (fallback to window center).
				elems, _, _ := b.InspectUI(ctx, UIInspectOptions{WindowHandle: hwnd, MaxElements: 60, InteractiveOnly: true, Query: "Text editor"})
				if len(elems) > 0 {
					_ = b.MouseAction(ctx, MouseActionRequest{Action: "click", X: elems[0].CenterX, Y: elems[0].CenterY})
				} else {
					_ = b.MouseAction(ctx, MouseActionRequest{Action: "click", X: 520, Y: 340})
				}
				time.Sleep(200 * time.Millisecond)

				// Ensure editor is empty before typing.
				_ = b.KeyboardAction(ctx, KeyboardActionRequest{Action: "key_combo", Keys: []string{"ctrl", "a"}})
				time.Sleep(60 * time.Millisecond)
				_ = b.KeyboardAction(ctx, KeyboardActionRequest{Action: "key_press", Key: "backspace"})
				time.Sleep(100 * time.Millisecond)

				if err := b.KeyboardAction(ctx, KeyboardActionRequest{Action: "type_text", Text: payload.text}); err != nil {
					t.Fatalf("type_text failed: %v", err)
				}
				time.Sleep(250 * time.Millisecond)

				// Save via Ctrl+S and wait for disk flush.
				if err := b.KeyboardAction(ctx, KeyboardActionRequest{Action: "key_combo", Keys: []string{"ctrl", "s"}}); err != nil {
					t.Fatalf("Ctrl+S failed: %v", err)
				}

				want := strings.ReplaceAll(payload.text, "\n", "\r\n")
				var got string
				saveDeadline := time.Now().Add(4 * time.Second)
				for time.Now().Before(saveDeadline) {
					raw, err := os.ReadFile(filePath)
					if err == nil && len(raw) > 0 {
						got = strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
						if got == want || got == payload.text {
							break
						}
					}
					time.Sleep(150 * time.Millisecond)
				}
				if got != want && got != payload.text {
					t.Fatalf("Notepad saved content mismatch:\n got: %q\nwant: %q", got, want)
				}
			})
		}
	}
}
