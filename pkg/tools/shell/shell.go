package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

const (
	maxCaptureBytes   = 4 * 1024 * 1024 // 4 MB in-memory cap per stream
	maxSpillFiles     = 50
	spillFileTTL      = 30 * time.Minute
	commandWaitDelay  = 2 * time.Second
)

// Register adds shell, interactive session, and process management tools to the MCP server.
func Register(srv *mcp.Server, deps tools.Dependencies) {
	sweepStaleSpillFiles(os.TempDir(), spillFileTTL)
	deps.Registry.RegisterCleanup(cleanupTrackedSpillFiles)
	registerShellExec(srv, deps)
	registerInteractiveSessions(srv, deps)
	registerProcessList(srv, deps)
	registerProcessKill(srv, deps)
}

type limitedBuffer struct {
	buf     bytes.Buffer
	limit   int
	dropped int64
}

func (w *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if w.limit > 0 {
		rem := w.limit - w.buf.Len()
		if rem <= 0 {
			w.dropped += int64(origLen)
			return origLen, nil
		}
		if len(p) > rem {
			w.dropped += int64(len(p) - rem)
			p = p[:rem]
		}
	}
	_, _ = w.buf.Write(p)
	return origLen, nil
}

func (w *limitedBuffer) String() string {
	s := w.buf.String()
	if w.dropped > 0 {
		s += fmt.Sprintf("\n... [dropped %d additional output bytes past %dMB capture cap] ...", w.dropped, w.limit/(1024*1024))
	}
	return s
}

type shellExecInput struct {
	Command    string            `json:"command" jsonschema:"The shell command to execute on the host computer"`
	Shell      string            `json:"shell,omitempty" jsonschema:"Optional shell: powershell, pwsh, cmd, or sh on Windows (default prefers pwsh if installed, else powershell; cmd is ~15x faster for simple one-liners); sh (default), bash, or zsh on Unix"`
	Cwd        string            `json:"cwd,omitempty" jsonschema:"Optional working directory for the command"`
	TimeoutSec int               `json:"timeout_sec,omitempty" jsonschema:"Optional execution timeout in seconds (default from config, max 600)"`
	Env        map[string]string `json:"env,omitempty" jsonschema:"Optional extra environment variables to inject"`
}

type shellExecOutput struct {
	ExitCode      int    `json:"exit_code"`
	Stdout        string `json:"stdout"`
	Stderr        string `json:"stderr"`
	TimedOut      bool   `json:"timed_out"`
	Truncated     bool   `json:"truncated,omitempty"`
	FullOutputLog string `json:"full_output_log,omitempty"`
	DurationMs    int64  `json:"duration_ms"`
}

func registerShellExec(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "shell_exec",
		Title:       "Execute Shell Command",
		Description: "Execute a command in PowerShell, pwsh, cmd, or sh/bash/zsh on the host computer and return stdout, stderr, and exit code. On Windows, default prefers pwsh if installed (else powershell); use shell=cmd for ~15x faster simple one-liners.",
		InputSchema: tools.InputSchemaWithEnums[shellExecInput](map[string][]any{
			"shell": {"powershell", "pwsh", "cmd", "sh", "bash", "zsh"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			IdempotentHint:  false,
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(ctx context.Context, in shellExecInput) (shellExecOutput, error) {
		var out shellExecOutput
		if strings.TrimSpace(in.Command) == "" {
			return out, errors.New("command is required")
		}
		if err := deps.Policy.CheckCommand(in.Command); err != nil {
			return out, err
		}
		if in.Cwd != "" {
			if err := deps.Policy.CheckPath(in.Cwd, false); err != nil {
				return out, err
			}
		}

		timeoutSec := in.TimeoutSec
		if timeoutSec <= 0 {
			timeoutSec = deps.Policy.Config().DefaultShellTimeoutSec
		}
		if timeoutSec <= 0 {
			timeoutSec = 60
		}
		if timeoutSec > 600 {
			timeoutSec = 600
		}

		bin, args, err := resolveShell(in.Shell, in.Command)
		if err != nil {
			return out, err
		}

		execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
		defer cancel()

		var treeMu sync.Mutex
		var tree *processTree

		cmd := exec.CommandContext(execCtx, bin, args...)
		configureProcessTree(cmd)
		cmd.WaitDelay = commandWaitDelay
		cmd.Cancel = func() error {
			treeMu.Lock()
			t := tree
			treeMu.Unlock()
			if t != nil {
				t.Kill()
			}
			if cmd.Process != nil {
				return cmd.Process.Kill()
			}
			return nil
		}
		if in.Cwd != "" {
			cmd.Dir = in.Cwd
		}
		if len(in.Env) > 0 {
			env := os.Environ()
			for k, v := range in.Env {
				env = append(env, k+"="+v)
			}
			cmd.Env = env
		}

		stdoutBuf := &limitedBuffer{limit: maxCaptureBytes}
		stderrBuf := &limitedBuffer{limit: maxCaptureBytes}
		cmd.Stdout = stdoutBuf
		cmd.Stderr = stderrBuf

		start := time.Now()
		if startErr := cmd.Start(); startErr != nil {
			out.DurationMs = time.Since(start).Milliseconds()
			return out, fmt.Errorf("failed to start shell %q: %w", bin, startErr)
		}
		t := attachProcessTree(cmd)
		treeMu.Lock()
		tree = t
		treeMu.Unlock()
		if execCtx.Err() != nil {
			t.Kill()
		}
		err = cmd.Wait()
		t.Close()
		out.DurationMs = time.Since(start).Milliseconds()

		// Check parent context cancellation first so user Esc cancellation is never
		// masked as a regular non-zero ExitError.
		var waitDelayNote string
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			out.TimedOut = true
			out.ExitCode = -1
		} else if errors.Is(err, exec.ErrWaitDelay) {
			if cmd.ProcessState != nil {
				out.ExitCode = cmd.ProcessState.ExitCode()
			}
			waitDelayNote = "[note: process exited, but a background child held stdio open past wait delay]"
		} else if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				out.ExitCode = exitErr.ExitCode()
			} else {
				return out, fmt.Errorf("shell %q failed: %w", bin, err)
			}
		}

		maxBytes := deps.Policy.Config().MaxOutputBytes
		if maxBytes <= 0 {
			maxBytes = 32768
		}
		stderrRaw := stderrBuf.String()
		if waitDelayNote != "" {
			if stderrRaw != "" && !strings.HasSuffix(stderrRaw, "\n") {
				stderrRaw += "\n"
			}
			stderrRaw += waitDelayNote
		}
		stdoutStr, trunc1, log1 := truncateOutput(stdoutBuf.String(), maxBytes, "stdout", true)
		stderrStr, trunc2, log2 := truncateOutput(stderrRaw, maxBytes/2, "stderr", true)
		out.Stdout = stdoutStr
		out.Stderr = stderrStr
		out.Truncated = trunc1 || trunc2 || stdoutBuf.dropped > 0 || stderrBuf.dropped > 0
		if log1 != "" {
			out.FullOutputLog = log1
		} else if log2 != "" {
			out.FullOutputLog = log2
		}

		return out, nil
	})
}

// lookPwsh caches the PowerShell 7 lookup so repeat shell_exec calls avoid repeated PATH scans.
var lookPwsh = sync.OnceValue(func() string {
	p, err := exec.LookPath("pwsh")
	if err != nil {
		return ""
	}
	return p
})

func resolveShell(requested, command string) (string, []string, error) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if runtime.GOOS == "windows" {
		switch req {
		case "":
			if p := lookPwsh(); p != "" {
				return p, []string{"-NoProfile", "-NonInteractive", "-Command", command}, nil
			}
			return resolveSystemShellBinary("powershell.exe"), []string{"-NoProfile", "-NonInteractive", "-Command", command}, nil
		case "powershell", "powershell.exe":
			return resolveSystemShellBinary("powershell.exe"), []string{"-NoProfile", "-NonInteractive", "-Command", command}, nil
		case "pwsh", "pwsh.exe":
			if p := lookPwsh(); p != "" {
				return p, []string{"-NoProfile", "-NonInteractive", "-Command", command}, nil
			}
			return resolveSystemShellBinary("powershell.exe"), []string{"-NoProfile", "-NonInteractive", "-Command", command}, nil
		case "cmd", "cmd.exe":
			return resolveSystemShellBinary("cmd.exe"), []string{"/C", command}, nil
		case "sh":
			if p, err := exec.LookPath("sh"); err == nil && p != "" {
				return p, []string{"-c", command}, nil
			}
			return "", nil, errors.New(`shell "sh" is not available on Windows (not found on PATH); use powershell, pwsh, or cmd`)
		default:
			return "", nil, fmt.Errorf("unsupported shell %q on Windows; allowed: powershell, pwsh, cmd, or sh (if installed)", requested)
		}
	}
	switch req {
	case "", "sh":
		return "sh", []string{"-c", command}, nil
	case "bash":
		return "bash", []string{"-c", command}, nil
	case "zsh":
		return "zsh", []string{"-c", command}, nil
	case "pwsh":
		if p := lookPwsh(); p != "" {
			return p, []string{"-NoProfile", "-NonInteractive", "-Command", command}, nil
		}
		return "", nil, errors.New(`shell "pwsh" is not installed or not on PATH; use sh, bash, or zsh`)
	default:
		return "", nil, fmt.Errorf("unsupported shell %q; allowed: sh, bash, zsh, or pwsh", requested)
	}
}

type spillEntry struct {
	path  string
	timer *time.Timer
}

var spillTracker = struct {
	mu      sync.Mutex
	entries []spillEntry
}{}

func trackSpillFile(path string) {
	var timer *time.Timer
	timer = time.AfterFunc(spillFileTTL, func() {
		_ = os.Remove(path)
		spillTracker.mu.Lock()
		for i, e := range spillTracker.entries {
			if e.path == path {
				spillTracker.entries = append(spillTracker.entries[:i], spillTracker.entries[i+1:]...)
				break
			}
		}
		spillTracker.mu.Unlock()
	})

	spillTracker.mu.Lock()
	spillTracker.entries = append(spillTracker.entries, spillEntry{path: path, timer: timer})
	for len(spillTracker.entries) > maxSpillFiles {
		oldest := spillTracker.entries[0]
		spillTracker.entries = spillTracker.entries[1:]
		oldest.timer.Stop()
		_ = os.Remove(oldest.path)
	}
	spillTracker.mu.Unlock()
}

// cleanupTrackedSpillFiles removes all currently tracked spill files and cancels their TTL timers.
func cleanupTrackedSpillFiles() {
	spillTracker.mu.Lock()
	entries := spillTracker.entries
	spillTracker.entries = nil
	spillTracker.mu.Unlock()

	for _, e := range entries {
		if e.timer != nil {
			e.timer.Stop()
		}
		_ = os.Remove(e.path)
	}
}

// sweepStaleSpillFiles removes orphaned shell spill log files older than maxAge from dir.
func sweepStaleSpillFiles(dir string, maxAge time.Duration) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-maxAge)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".log") {
			continue
		}
		if !strings.HasPrefix(name, "pc-control-mcp-pro-stdout-") &&
			!strings.HasPrefix(name, "pc-control-mcp-pro-stderr-") &&
			!strings.HasPrefix(name, "pc-control-mcp-pro-session-") &&
			!strings.HasPrefix(name, "gemini-pc-mcp-stdout-") &&
			!strings.HasPrefix(name, "gemini-pc-mcp-stderr-") &&
			!strings.HasPrefix(name, "gemini-pc-mcp-session-") {
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

func truncateOutput(s string, maxBytes int, label string, spill bool) (trimmed string, truncated bool, spillPath string) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false, ""
	}
	if spill {
		if f, err := os.CreateTemp("", "pc-control-mcp-pro-"+label+"-*.log"); err == nil {
			tmpPath := f.Name()
			_, wErr := f.WriteString(s)
			cErr := f.Close()
			if wErr == nil && cErr == nil {
				spillPath = tmpPath
				trackSpillFile(tmpPath)
			} else {
				_ = os.Remove(tmpPath)
			}
		}
	}
	headLen := maxBytes * 2 / 3
	tailLen := maxBytes / 3
	head := policy.TruncateUTF8(s, headLen)
	tailStart := len(s) - tailLen
	if tailStart < len(head) {
		tailStart = len(head)
	}
	for tailStart < len(s) && !utf8.RuneStart(s[tailStart]) {
		tailStart++
	}
	tail := s[tailStart:]

	var msg string
	if spillPath != "" {
		msg = fmt.Sprintf("\n\n... [truncated %d bytes; full output saved to %s] ...\n\n", len(s)-maxBytes, spillPath)
	} else {
		msg = fmt.Sprintf("\n\n... [truncated %d bytes] ...\n\n", len(s)-maxBytes)
	}
	return head + msg + tail, true, spillPath
}

type processListInput struct {
	Filter string `json:"filter,omitempty" jsonschema:"Optional case-insensitive substring filter on process name"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Maximum number of processes to return (default 50, max 200)"`
}

type processListOutput struct {
	Total     int                    `json:"total"`
	Processes []platform.ProcessInfo `json:"processes"`
}

func registerProcessList(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "process_list",
		Title:       "List Running Processes",
		Description: "List running processes on the host computer sorted by memory usage, optionally filtered by name.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in processListInput) (processListOutput, error) {
		procs, err := deps.Platform.ListProcesses(ctx, in.Filter)
		if err != nil {
			return processListOutput{}, err
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		if limit > 200 {
			limit = 200
		}
		total := len(procs)
		if len(procs) > limit {
			procs = procs[:limit]
		}
		if procs == nil {
			procs = make([]platform.ProcessInfo, 0)
		}
		return processListOutput{Total: total, Processes: procs}, nil
	})
}

type processKillInput struct {
	PID   uint32 `json:"pid" jsonschema:"Process ID (PID) to terminate"`
	Force bool   `json:"force,omitempty" jsonschema:"Force terminate the process (sends SIGKILL instead of SIGTERM on Unix; ignored on Windows where TerminateProcess is always forced)"`
}

type processKillOutput struct {
	KilledPID uint32 `json:"killed_pid"`
	Status    string `json:"status"`
}

func validateKillPID(goos string, selfPID int, pid uint32) error {
	if pid == 0 {
		return errors.New("pid must be > 0")
	}
	if selfPID > 0 && pid == uint32(selfPID) {
		return errors.New("refusing to terminate the MCP server process itself")
	}
	if goos == "windows" && pid == 4 {
		return errors.New("refusing to terminate Windows System process (PID 4)")
	}
	if goos != "windows" && pid == 1 {
		return errors.New("refusing to terminate init process (PID 1)")
	}
	if goos != "windows" && pid > math.MaxInt32 {
		return fmt.Errorf("pid %d exceeds maximum valid POSIX PID (%d)", pid, math.MaxInt32)
	}
	return nil
}

func registerProcessKill(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "process_kill",
		Title:       "Kill Process",
		Description: "Terminate a running process by PID.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in processKillInput) (processKillOutput, error) {
		if err := validateKillPID(runtime.GOOS, os.Getpid(), in.PID); err != nil {
			return processKillOutput{}, err
		}
		if err := deps.Platform.KillProcess(ctx, in.PID, in.Force); err != nil {
			return processKillOutput{}, err
		}
		return processKillOutput{KilledPID: in.PID, Status: "terminated"}, nil
	})
}
