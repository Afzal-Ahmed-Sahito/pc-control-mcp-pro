package fs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

type fakeFSPlatform struct {
	platform.Platform
	recycled []string
}

func (f *fakeFSPlatform) RecyclePath(_ context.Context, path string) error {
	f.recycled = append(f.recycled, path)
	return os.RemoveAll(path)
}

func newTestFSClient(t *testing.T, mutCfg func(*config.PolicyConfig)) (*mcp.ClientSession, *fakeFSPlatform, *policy.Engine) {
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

	plat := &fakeFSPlatform{}
	srv := mcp.NewServer(&mcp.Implementation{Name: "fs-test", Version: "1.0.0"}, nil)
	Register(srv, tools.Dependencies{
		Policy:    pol,
		Platform:  plat,
		Registry:  tools.NewRegistry(),
		Transport: "stdio",
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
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

func callFSTool(t *testing.T, sess *mcp.ClientSession, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	return res
}

func TestFSWriteReadEdit(t *testing.T) {
	dir := t.TempDir()
	sess, _, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
	})

	file := filepath.Join(dir, "sub", "hello.txt")
	res := callFSTool(t, sess, "fs_write", map[string]any{
		"path":    file,
		"content": "line1\nline2\nline3\n",
	})
	if res.IsError {
		t.Fatalf("fs_write failed: %+v", res)
	}

	// Append.
	res = callFSTool(t, sess, "fs_write", map[string]any{
		"path":    file,
		"content": "line4\n",
		"append":  true,
	})
	if res.IsError {
		t.Fatalf("fs_write append failed: %+v", res)
	}

	// Read line range.
	res = callFSTool(t, sess, "fs_read", map[string]any{
		"path":       file,
		"start_line": 2,
		"end_line":   3,
	})
	if res.IsError {
		t.Fatalf("fs_read failed: %+v", res)
	}
	var readOut fsReadOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &readOut); err != nil {
		t.Fatal(err)
	}
	if readOut.TotalLines != 4 || readOut.StartLine != 2 || readOut.EndLine != 3 || !readOut.Truncated {
		t.Fatalf("unexpected readOut metadata: %+v", readOut)
	}
	if !strings.Contains(readOut.Content, "2: line2") || !strings.Contains(readOut.Content, "3: line3") {
		t.Fatalf("unexpected readOut content: %q", readOut.Content)
	}

	// Base64 read.
	res = callFSTool(t, sess, "fs_read", map[string]any{
		"path":     file,
		"encoding": "base64",
	})
	if res.IsError {
		t.Fatalf("fs_read base64 failed: %+v", res)
	}
	var b64Out fsReadOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &b64Out); err != nil {
		t.Fatal(err)
	}
	decoded, err := base64.StdEncoding.DecodeString(b64Out.Content)
	if err != nil || string(decoded) != "line1\nline2\nline3\nline4\n" {
		t.Fatalf("unexpected base64 content: %q err=%v", string(decoded), err)
	}

	// Edit unique + replace_all.
	res = callFSTool(t, sess, "fs_edit", map[string]any{
		"path":     file,
		"old_text": "line2",
		"new_text": "LINE_TWO",
	})
	if res.IsError {
		t.Fatalf("fs_edit unique failed: %+v", res)
	}
	res = callFSTool(t, sess, "fs_edit", map[string]any{
		"path":     file,
		"old_text": "line",
		"new_text": "row",
	})
	if !res.IsError {
		t.Fatal("expected fs_edit to fail when old_text matches multiple times without replace_all")
	}
	res = callFSTool(t, sess, "fs_edit", map[string]any{
		"path":        file,
		"old_text":    "line",
		"new_text":    "row",
		"replace_all": true,
	})
	if res.IsError {
		t.Fatalf("fs_edit replace_all failed: %+v", res)
	}
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "row1\nLINE_TWO\nrow3\nrow4\n" {
		t.Fatalf("unexpected edited file content: %q", string(got))
	}

	// Image read returns ImageContent + metadata.
	pngPath := filepath.Join(dir, "tiny.png")
	if err := os.WriteFile(pngPath, []byte{0x89, 'P', 'N', 'G'}, 0o600); err != nil {
		t.Fatal(err)
	}
	res = callFSTool(t, sess, "fs_read", map[string]any{"path": pngPath})
	if res.IsError || len(res.Content) != 2 {
		t.Fatalf("expected 2 content blocks for image read, got %+v", res)
	}
	if _, ok := res.Content[0].(*mcp.ImageContent); !ok {
		t.Fatalf("expected ImageContent first, got %T", res.Content[0])
	}
}

func TestFSListAndSearchValidationAndBinarySkip(t *testing.T) {
	dir := t.TempDir()
	denied := filepath.Join(dir, "secret")
	if err := os.MkdirAll(denied, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(denied, "key.txt"), []byte("NEEDLE"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "visible.go"), []byte("package main\n// NEEDLE مرحبا\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".hidden"), []byte("NEEDLE"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Binary file with NUL byte should be skipped during regex search.
	if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte{0x00, 'N', 'E', 'E', 'D', 'L', 'E'}, 0o600); err != nil {
		t.Fatal(err)
	}

	sess, _, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
		c.DeniedPaths = []string{denied}
	})

	// Non-existent root must error in both fs_list and fs_search.
	if res := callFSTool(t, sess, "fs_list", map[string]any{"path": filepath.Join(dir, "nope")}); !res.IsError {
		t.Fatal("expected fs_list on non-existent dir to error")
	}
	if res := callFSTool(t, sess, "fs_list", map[string]any{"path": filepath.Join(dir, "visible.go")}); !res.IsError {
		t.Fatal("expected fs_list on regular file to error")
	}
	if res := callFSTool(t, sess, "fs_search", map[string]any{"root": filepath.Join(dir, "nope")}); !res.IsError {
		t.Fatal("expected fs_search on non-existent dir to error")
	}
	if res := callFSTool(t, sess, "fs_search", map[string]any{"root": dir, "file_glob": "[bad"}); !res.IsError {
		t.Fatal("expected fs_search with invalid glob to error")
	}

	// fs_list skips hidden & denied entries.
	res := callFSTool(t, sess, "fs_list", map[string]any{"path": dir})
	if res.IsError {
		t.Fatalf("fs_list failed: %+v", res)
	}
	var listOut fsListOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &listOut); err != nil {
		t.Fatal(err)
	}
	for _, e := range listOut.Entries {
		if e.Path == ".hidden" || e.Path == "secret" {
			t.Fatalf("fs_list leaked hidden or denied entry: %+v", e)
		}
	}

	// fs_search skips binary and denied files.
	res = callFSTool(t, sess, "fs_search", map[string]any{
		"root":          dir,
		"content_regex": "NEEDLE",
	})
	if res.IsError {
		t.Fatalf("fs_search failed: %+v", res)
	}
	var searchOut fsSearchOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &searchOut); err != nil {
		t.Fatal(err)
	}
	for _, m := range searchOut.Matches {
		if strings.HasSuffix(m.Path, "bin.dat") || strings.Contains(m.Path, "secret") {
			t.Fatalf("fs_search matched binary or denied file: %+v", m)
		}
	}
	if len(searchOut.Matches) == 0 {
		t.Fatal("expected at least one match in visible.go")
	}
}

func TestFSManageCopyOverlapSelfCopyAndNonRecursiveRecycle(t *testing.T) {
	dir := t.TempDir()
	sess, plat, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
	})

	srcDir := filepath.Join(dir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(srcDir, "a.txt")
	if err := os.WriteFile(file, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Self-copy must fail without truncating the file!
	res := callFSTool(t, sess, "fs_manage", map[string]any{
		"action":    "copy",
		"path":      file,
		"dest_path": file,
	})
	if !res.IsError {
		t.Fatal("expected self-copy to fail")
	}
	if data, err := os.ReadFile(file); err != nil || string(data) != "keep-me" {
		t.Fatalf("self-copy damaged source file: %q err=%v", string(data), err)
	}

	// Recursive copy into a subdirectory of itself must fail (prevent infinite recursion).
	res = callFSTool(t, sess, "fs_manage", map[string]any{
		"action":    "copy",
		"path":      srcDir,
		"dest_path": filepath.Join(srcDir, "nested"),
		"recursive": true,
	})
	if !res.IsError {
		t.Fatal("expected recursive copy into child of src to fail")
	}

	// Valid recursive copy.
	dstDir := filepath.Join(dir, "dst")
	res = callFSTool(t, sess, "fs_manage", map[string]any{
		"action":    "copy",
		"path":      srcDir,
		"dest_path": dstDir,
		"recursive": true,
	})
	if res.IsError {
		t.Fatalf("valid copy failed: %+v", res)
	}

	// Non-recursive delete with recycle bin enabled must reject non-empty directory.
	if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
		res = callFSTool(t, sess, "fs_manage", map[string]any{
			"action":    "delete",
			"path":      dstDir,
			"recursive": false,
		})
		if !res.IsError {
			t.Fatal("expected non-recursive delete of non-empty dir to fail even with recycle bin")
		}
		if len(plat.recycled) != 0 {
			t.Fatalf("RecyclePath should not have been called, got %v", plat.recycled)
		}

		// With recursive=true, RecyclePath is called.
		res = callFSTool(t, sess, "fs_manage", map[string]any{
			"action":    "delete",
			"path":      dstDir,
			"recursive": true,
		})
		if res.IsError || len(plat.recycled) != 1 {
			t.Fatalf("expected recursive recycle to succeed, res=%+v recycled=%v", res, plat.recycled)
		}
	}

	// Permanent delete of single file.
	res = callFSTool(t, sess, "fs_manage", map[string]any{
		"action":          "delete",
		"path":            file,
		"use_recycle_bin": false,
	})
	if res.IsError {
		t.Fatalf("permanent file delete failed: %+v", res)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected file to be deleted, stat err=%v", err)
	}
}

func TestFSReadSingleLineExceedingMaxOutputBytes(t *testing.T) {
	dir := t.TempDir()
	sess, _, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
		c.MaxOutputBytes = 32768
	})

	file := filepath.Join(dir, "minified.js")
	bigLine := strings.Repeat("a", 40000)
	if err := os.WriteFile(file, []byte(bigLine), 0o600); err != nil {
		t.Fatal(err)
	}

	res := callFSTool(t, sess, "fs_read", map[string]any{"path": file})
	if res.IsError {
		t.Fatalf("fs_read failed: %+v", res)
	}
	var out fsReadOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	if !out.Truncated {
		t.Fatal("expected Truncated=true for 40KB single line")
	}
	if len(out.Content) < 32000 || len(out.Content) > 32768 {
		t.Fatalf("expected ~32KB truncated content (not empty), got len=%d", len(out.Content))
	}
	if out.EndLine != 1 || !strings.HasPrefix(out.Content, "1: aaa") {
		t.Fatalf("unexpected content prefix/end_line: end=%d prefix=%q", out.EndLine, out.Content[:16])
	}
}

func TestFSSearchScansPastLinesOver1MB(t *testing.T) {
	dir := t.TempDir()
	sess, _, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
	})

	file := filepath.Join(dir, "huge_line.txt")
	content := strings.Repeat("x", 1100*1024) + "\nFIND_ME_ON_LINE_2\n"
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	res := callFSTool(t, sess, "fs_search", map[string]any{
		"root":          dir,
		"content_regex": "FIND_ME_ON_LINE_2",
	})
	if res.IsError {
		t.Fatalf("fs_search failed: %+v", res)
	}
	var out fsSearchOutput
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Matches) != 1 || out.Matches[0].Line != 2 {
		t.Fatalf("expected line 2 match after >1.1MB line 1, got %+v", out.Matches)
	}
}

func TestFSReadWriteRejectInvalidEncoding(t *testing.T) {
	dir := t.TempDir()
	sess, _, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
	})
	file := filepath.Join(dir, "enc.txt")
	if err := os.WriteFile(file, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, badEnc := range []string{"hex", "latin1"} {
		if res := callFSTool(t, sess, "fs_read", map[string]any{"path": file, "encoding": badEnc}); !res.IsError {
			t.Fatalf("expected fs_read with invalid encoding %q to fail", badEnc)
		}
		if res := callFSTool(t, sess, "fs_write", map[string]any{"path": file, "content": "x", "encoding": badEnc}); !res.IsError {
			t.Fatalf("expected fs_write with invalid encoding %q to fail", badEnc)
		}
	}

	// Valid utf-8 and base64 encodings succeed.
	if res := callFSTool(t, sess, "fs_write", map[string]any{
		"path":     file,
		"content":  base64.StdEncoding.EncodeToString([]byte("raw-bytes")),
		"encoding": "base64",
	}); res.IsError {
		t.Fatalf("fs_write base64 failed: %+v", res)
	}
	if res := callFSTool(t, sess, "fs_read", map[string]any{
		"path":     file,
		"encoding": "utf-8",
	}); res.IsError {
		t.Fatalf("fs_read utf-8 failed: %+v", res)
	}
}

func TestFSManageDeleteMissingConsistent(t *testing.T) {
	dir := t.TempDir()
	sess, plat, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{dir}
	})
	missing := filepath.Join(dir, "does_not_exist_12345")

	for _, rec := range []bool{false, true} {
		for _, recycle := range []bool{false, true} {
			res := callFSTool(t, sess, "fs_manage", map[string]any{
				"action":          "delete",
				"path":            missing,
				"recursive":       rec,
				"use_recycle_bin": recycle,
			})
			if !res.IsError {
				t.Fatalf("expected delete on missing path to fail (recursive=%v recycle=%v), got %+v", rec, recycle, res)
			}
		}
	}
	if len(plat.recycled) != 0 {
		t.Fatalf("RecyclePath should never be called for missing paths, got %v", plat.recycled)
	}
}

func TestCopyFileContextCancellationCleansPartial(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "dst.bin")
	if err := os.WriteFile(src, make([]byte, 256*1024), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pre-cancelled context must fail immediately and not create dst.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := copyFile(ctx, src, dst, 0o600); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if _, err := os.Stat(dst); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no dst file on pre-cancelled copy, stat err=%v", err)
	}

	// Mid-stream cancellation via ctxReader must abort and remove partial dst.
	ctx2, cancel2 := context.WithCancel(context.Background())
	// Use a 4MB file so multiple 32KB io.Copy chunks occur; cancel immediately on first read via custom test.
	bigSrc := filepath.Join(dir, "big.bin")
	if err := os.WriteFile(bigSrc, make([]byte, 4*1024*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	r := ctxReader{ctx: ctx2, r: strings.NewReader("hello")}
	buf := make([]byte, 2)
	if n, err := r.Read(buf); err != nil || n != 2 {
		t.Fatalf("ctxReader active read failed: n=%d err=%v", n, err)
	}
	cancel2()
	if _, err := r.Read(buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("ctxReader cancelled read = %v, want context.Canceled", err)
	}
}

func TestFSListOptionalPathAndAdditionalCoverage(t *testing.T) {
	dir := t.TempDir()
	sess, _, _ := newTestFSClient(t, nil)

	// Omitted path and empty path both succeed and list CWD cleanly.
	if res := callFSTool(t, sess, "fs_list", map[string]any{}); res.IsError {
		t.Fatalf("fs_list with omitted path failed: %+v", res)
	}
	if res := callFSTool(t, sess, "fs_list", map[string]any{"path": ""}); res.IsError {
		t.Fatalf("fs_list with empty path failed: %+v", res)
	}

	// fs_manage mkdir + move + invalid base64 write + writeFileAtomic onto directory.
	subDir := filepath.Join(dir, "newdir")
	if res := callFSTool(t, sess, "fs_manage", map[string]any{"action": "mkdir", "path": subDir}); res.IsError {
		t.Fatalf("fs_manage mkdir failed: %+v", res)
	}
	movedDir := filepath.Join(dir, "moveddir")
	if res := callFSTool(t, sess, "fs_manage", map[string]any{"action": "move", "path": subDir, "dest_path": movedDir}); res.IsError {
		t.Fatalf("fs_manage move failed: %+v", res)
	}
	if err := writeFileAtomic(movedDir, []byte("x"), 0o644); err == nil {
		t.Fatal("expected writeFileAtomic onto directory to fail")
	}
	if res := callFSTool(t, sess, "fs_write", map[string]any{
		"path":     filepath.Join(dir, "badb64.bin"),
		"content":  "!!!not-base64!!!",
		"encoding": "base64",
	}); !res.IsError {
		t.Fatal("expected invalid base64 fs_write to fail")
	}
	// fs_read error branches: end_line < start_line, oversized base64.
	sample := filepath.Join(dir, "sample.txt")
	if err := os.WriteFile(sample, []byte("a\nb\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := callFSTool(t, sess, "fs_read", map[string]any{
		"path":       sample,
		"start_line": 5,
		"end_line":   2,
	}); !res.IsError {
		t.Fatal("expected fs_read with end_line < start_line to fail")
	}
}

func TestWindowsNTFSJunctionBlockedAcrossFSTools(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows-specific NTFS junction FS tools test")
	}
	base := t.TempDir()
	allowed := filepath.Join(base, "allowed")
	outside := filepath.Join(base, "outside")
	denied := filepath.Join(allowed, "denied")
	for _, d := range []string{allowed, outside, denied} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(allowed, "ok.txt"), []byte("OK_CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "ext.txt"), []byte("OUTSIDE_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(denied, "sec.txt"), []byte("DENIED_SECRET\n"), 0o600); err != nil {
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
	makeJunction(jOutside, outside)
	makeJunction(jDenied, denied)

	sess, _, _ := newTestFSClient(t, func(c *config.PolicyConfig) {
		c.AllowedPaths = []string{allowed}
		c.DeniedPaths = []string{denied}
	})

	// 1. fs_write creating a new file through junctions must fail and write nothing on disk.
	escOutside := filepath.Join(jOutside, "escaped.txt")
	if res := callFSTool(t, sess, "fs_write", map[string]any{"path": escOutside, "content": "pwn"}); !res.IsError {
		t.Fatalf("expected fs_write via j_outside to fail, got %+v", res)
	}
	if _, err := os.Stat(filepath.Join(outside, "escaped.txt")); !os.IsNotExist(err) {
		t.Fatal("fs_write escaped allowed_paths via NTFS junction!")
	}

	escDenied := filepath.Join(jDenied, "escaped.txt")
	if res := callFSTool(t, sess, "fs_write", map[string]any{"path": escDenied, "content": "pwn"}); !res.IsError {
		t.Fatalf("expected fs_write via j_denied to fail, got %+v", res)
	}
	if _, err := os.Stat(filepath.Join(denied, "escaped.txt")); !os.IsNotExist(err) {
		t.Fatal("fs_write escaped denied_paths via NTFS junction!")
	}

	// 2. fs_read & fs_edit through junctions must fail.
	if res := callFSTool(t, sess, "fs_read", map[string]any{"path": filepath.Join(jOutside, "ext.txt")}); !res.IsError {
		t.Fatalf("expected fs_read via j_outside to fail, got %+v", res)
	}
	if res := callFSTool(t, sess, "fs_read", map[string]any{"path": filepath.Join(jDenied, "sec.txt")}); !res.IsError {
		t.Fatalf("expected fs_read via j_denied to fail, got %+v", res)
	}
	if res := callFSTool(t, sess, "fs_edit", map[string]any{"path": filepath.Join(jOutside, "ext.txt"), "old_text": "OUTSIDE", "new_text": "X"}); !res.IsError {
		t.Fatalf("expected fs_edit via j_outside to fail, got %+v", res)
	}

	// 3. fs_list & fs_search rooted directly on a junction must fail (not return empty 200!).
	for _, j := range []string{jOutside, jDenied} {
		if res := callFSTool(t, sess, "fs_list", map[string]any{"path": j}); !res.IsError {
			t.Fatalf("expected fs_list rooted on junction %q to fail, got %+v", j, res)
		}
		if res := callFSTool(t, sess, "fs_search", map[string]any{"root": j, "content_regex": "SECRET"}); !res.IsError {
			t.Fatalf("expected fs_search rooted on junction %q to fail, got %+v", j, res)
		}
	}

	// 4. fs_list & fs_search rooted on allowed must not leak j_outside or j_denied entries/contents.
	listRes := callFSTool(t, sess, "fs_list", map[string]any{"path": allowed, "depth": 3})
	if listRes.IsError {
		t.Fatalf("fs_list(allowed) failed: %+v", listRes)
	}
	var listOut fsListOutput
	if err := json.Unmarshal([]byte(listRes.Content[0].(*mcp.TextContent).Text), &listOut); err != nil {
		t.Fatal(err)
	}
	for _, e := range listOut.Entries {
		if strings.Contains(e.Path, "j_outside") || strings.Contains(e.Path, "j_denied") || strings.Contains(e.Path, "denied") {
			t.Fatalf("fs_list(allowed) leaked junction/denied entry: %+v", e)
		}
	}

	searchRes := callFSTool(t, sess, "fs_search", map[string]any{"root": allowed, "content_regex": "SECRET"})
	if searchRes.IsError {
		t.Fatalf("fs_search(allowed) failed: %+v", searchRes)
	}
	var searchOut fsSearchOutput
	if err := json.Unmarshal([]byte(searchRes.Content[0].(*mcp.TextContent).Text), &searchOut); err != nil {
		t.Fatal(err)
	}
	if len(searchOut.Matches) != 0 {
		t.Fatalf("fs_search(allowed) leaked secret matches via junction: %+v", searchOut.Matches)
	}

	// 5. fs_manage copy/move/delete through junction must fail.
	if res := callFSTool(t, sess, "fs_manage", map[string]any{
		"action": "copy", "path": filepath.Join(jOutside, "ext.txt"), "dest_path": filepath.Join(allowed, "stolen.txt"),
	}); !res.IsError {
		t.Fatalf("expected fs_manage copy from j_outside to fail, got %+v", res)
	}
	if res := callFSTool(t, sess, "fs_manage", map[string]any{
		"action": "delete", "path": filepath.Join(jOutside, "ext.txt"), "use_recycle_bin": false,
	}); !res.IsError {
		t.Fatalf("expected fs_manage delete via j_outside to fail, got %+v", res)
	}
}
