package shell

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

const (
	maxConcurrentSessions = 10
	sessionMaxBufferBytes = 512 * 1024
	sessionRetainTail     = 128 * 1024
	sessionIdleTimeout    = 30 * time.Minute
	sessionExitedTTL      = 60 * time.Second
	maxPendingCmdBytes    = 4096
)

type interactiveSession struct {
	id        string
	shellName string
	cmd       *exec.Cmd
	tree      *processTree
	closeCh   chan struct{}
	doneCh    chan struct{}

	stdinMu    sync.Mutex
	stdin      io.WriteCloser
	closed     bool
	pendingCmd strings.Builder

	mu         sync.Mutex
	buf        bytes.Buffer
	exited     bool
	exitedAt   time.Time
	lastActive time.Time
}

func (s *interactiveSession) pump(r io.Reader) {
	tmp := make([]byte, 4096)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			s.mu.Lock()
			s.buf.Write(tmp[:n])
			// Cap internal buffer at 512KB while retaining the most recent 128KB tail.
			if s.buf.Len() > sessionMaxBufferBytes {
				all := s.buf.Bytes()
				tailStart := len(all) - sessionRetainTail
				if tailStart < 0 {
					tailStart = 0
				}
				tail := append([]byte(nil), all[tailStart:]...)
				s.buf.Reset()
				s.buf.WriteString("...[older output dropped]...\n")
				s.buf.Write(tail)
			}
			s.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (s *interactiveSession) drain() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastActive = time.Now()
	out := s.buf.String()
	s.buf.Reset()
	return out, !s.exited
}

func (s *interactiveSession) hasOutput() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Len() > 0
}

func (s *interactiveSession) touch() {
	s.mu.Lock()
	s.lastActive = time.Now()
	s.mu.Unlock()
}

func (s *interactiveSession) writeCheckedInput(pol *policy.Engine, rawInput string, appendNL bool) error {
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	if s.closed {
		return errors.New("session is closed")
	}

	// Accumulate pending line across calls so split commands (e.g. "disk" + "part")
	// cannot bypass balanced command policy rules.
	prevPending := s.pendingCmd.String()
	candidate := prevPending + rawInput
	if len(candidate) > maxPendingCmdBytes {
		candidate = candidate[len(candidate)-maxPendingCmdBytes:]
	}
	if err := pol.CheckCommand(candidate); err != nil {
		return err
	}

	payload := rawInput
	if appendNL && !strings.HasSuffix(payload, "\n") {
		if runtime.GOOS == "windows" {
			payload += "\r\n"
		} else {
			payload += "\n"
		}
	}
	if _, err := io.WriteString(s.stdin, payload); err != nil {
		return fmt.Errorf("write to session stdin: %w", err)
	}

	s.pendingCmd.Reset()
	if !strings.HasSuffix(payload, "\n") {
		if idx := strings.LastIndexAny(candidate, "\r\n"); idx >= 0 {
			s.pendingCmd.WriteString(candidate[idx+1:])
		} else {
			s.pendingCmd.WriteString(candidate)
		}
	}
	return nil
}

func (s *interactiveSession) close() error {
	s.stdinMu.Lock()
	alreadyClosed := s.closed
	s.closed = true
	if !alreadyClosed && s.stdin != nil {
		_ = s.stdin.Close()
	}
	s.stdinMu.Unlock()

	if !alreadyClosed && s.closeCh != nil {
		close(s.closeCh)
	}
	if s.tree != nil {
		s.tree.Kill()
	}
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
	if s.doneCh != nil {
		select {
		case <-s.doneCh:
		case <-time.After(2 * time.Second):
		}
	}
	if s.tree != nil {
		s.tree.Close()
	}
	return nil
}

type sessionManager struct {
	mu         sync.Mutex
	starting   int
	sessions   map[string]*interactiveSession
	stopReaper chan struct{}
	reaperDone chan struct{}
	reapOnce   sync.Once
}

func newSessionManager() *sessionManager {
	return &sessionManager{sessions: make(map[string]*interactiveSession)}
}

func (m *sessionManager) startReaper(interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	m.mu.Lock()
	if m.stopReaper != nil {
		m.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	m.stopReaper = stopCh
	m.reaperDone = doneCh
	m.mu.Unlock()

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case now := <-ticker.C:
				m.mu.Lock()
				reaped := m.reapLocked(now, false)
				m.mu.Unlock()
				for _, s := range reaped {
					_ = s.close()
				}
			}
		}
	}()
}

func (m *sessionManager) stopReaperLoop() {
	m.reapOnce.Do(func() {
		m.mu.Lock()
		stopCh := m.stopReaper
		doneCh := m.reaperDone
		m.mu.Unlock()
		if stopCh != nil {
			close(stopCh)
			if doneCh != nil {
				<-doneCh
			}
		}
	})
}

// reapLocked removes expired exited sessions and idle sessions. When forceExited is true,
// any exited session with no unread output is evicted immediately to free slots.
func (m *sessionManager) reapLocked(now time.Time, forceExited bool) []*interactiveSession {
	var toClose []*interactiveSession
	for id, sess := range m.sessions {
		sess.mu.Lock()
		exited := sess.exited
		exitedAt := sess.exitedAt
		lastActive := sess.lastActive
		hasOut := sess.buf.Len() > 0
		sess.mu.Unlock()

		switch {
		case exited && (now.Sub(exitedAt) >= sessionExitedTTL || (forceExited && !hasOut)):
			delete(m.sessions, id)
			toClose = append(toClose, sess)
		case !exited && now.Sub(lastActive) >= sessionIdleTimeout:
			delete(m.sessions, id)
			toClose = append(toClose, sess)
		}
	}
	return toClose
}

func (m *sessionManager) closeAll() {
	m.stopReaperLoop()
	m.mu.Lock()
	all := make([]*interactiveSession, 0, len(m.sessions))
	for id, sess := range m.sessions {
		delete(m.sessions, id)
		all = append(all, sess)
	}
	m.mu.Unlock()
	for _, sess := range all {
		_ = sess.close()
	}
}

func registerInteractiveSessions(srv *mcp.Server, deps tools.Dependencies) {
	mgr := newSessionManager()
	mgr.startReaper(time.Minute)
	deps.Registry.RegisterCleanup(mgr.closeAll)
	registerSessionStart(srv, deps, mgr)
	registerSessionSend(srv, deps, mgr)
	registerSessionClose(srv, deps, mgr)
}

type sessionStartInput struct {
	Shell string `json:"shell,omitempty" jsonschema:"Optional shell: powershell, pwsh, cmd, or sh on Windows (default prefers pwsh if installed, else powershell); sh (default), bash, or zsh on Unix"`
	Cwd   string `json:"cwd,omitempty" jsonschema:"Optional starting working directory"`
}

type sessionStartOutput struct {
	SessionID string `json:"session_id"`
	Shell     string `json:"shell"`
	Status    string `json:"status"`
}

func registerSessionStart(srv *mcp.Server, deps tools.Dependencies, mgr *sessionManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "shell_session_start",
		Title:       "Start Interactive Shell Session",
		Description: "Start a persistent interactive shell session that preserves working directory, environment variables, virtualenvs, and long-running background processes across multiple commands.",
		InputSchema: tools.InputSchemaWithEnums[sessionStartInput](map[string][]any{
			"shell": {"powershell", "pwsh", "cmd", "sh", "bash", "zsh"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(_ context.Context, in sessionStartInput) (sessionStartOutput, error) {
		if in.Cwd != "" {
			if err := deps.Policy.CheckPath(in.Cwd, false); err != nil {
				return sessionStartOutput{}, err
			}
		}

		bin, args, err := resolveInteractiveShell(in.Shell)
		if err != nil {
			return sessionStartOutput{}, err
		}

		// Reserve slot atomically under lock so concurrent starts cannot exceed the cap.
		now := time.Now()
		mgr.mu.Lock()
		reaped := mgr.reapLocked(now, false)
		if len(mgr.sessions)+mgr.starting >= maxConcurrentSessions {
			reaped = append(reaped, mgr.reapLocked(now, true)...)
		}
		if len(mgr.sessions)+mgr.starting >= maxConcurrentSessions {
			mgr.mu.Unlock()
			for _, s := range reaped {
				_ = s.close()
			}
			return sessionStartOutput{}, fmt.Errorf("maximum %d concurrent interactive shell sessions reached; close an existing session first", maxConcurrentSessions)
		}
		mgr.starting++
		mgr.mu.Unlock()

		for _, s := range reaped {
			_ = s.close()
		}

		reserved := true
		defer func() {
			if reserved {
				mgr.mu.Lock()
				mgr.starting--
				mgr.mu.Unlock()
			}
		}()

		cmd := exec.Command(bin, args...)
		configureProcessTree(cmd)
		if in.Cwd != "" {
			cmd.Dir = in.Cwd
		}
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return sessionStartOutput{}, err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			_ = stdin.Close()
			return sessionStartOutput{}, err
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			_ = stdin.Close()
			_ = stdout.Close()
			return sessionStartOutput{}, err
		}
		if err := cmd.Start(); err != nil {
			return sessionStartOutput{}, fmt.Errorf("start shell %q: %w", bin, err)
		}
		tree := attachProcessTree(cmd)

		var idBytes [6]byte
		_, _ = rand.Read(idBytes[:])
		id := "sh_" + hex.EncodeToString(idBytes[:])

		sess := &interactiveSession{
			id:         id,
			shellName:  bin,
			cmd:        cmd,
			tree:       tree,
			stdin:      stdin,
			closeCh:    make(chan struct{}),
			doneCh:     make(chan struct{}),
			lastActive: time.Now(),
		}
		var pumps sync.WaitGroup
		pumps.Add(2)
		go func() {
			defer pumps.Done()
			sess.pump(stdout)
		}()
		go func() {
			defer pumps.Done()
			sess.pump(stderr)
		}()
		pumpsDone := make(chan struct{})
		go func() {
			pumps.Wait()
			close(pumpsDone)
		}()
		go func() {
			// Normal exit: wait for both output readers to reach EOF before cmd.Wait
			// closes the pipes so final output is never lost.
			// Explicit close(): bound waiting on pumps and force-close pipes if any
			// external process inherited a handle so goroutines and OS handles never leak.
			select {
			case <-pumpsDone:
			case <-sess.closeCh:
				select {
				case <-pumpsDone:
				case <-time.After(500 * time.Millisecond):
					_ = stdout.Close()
					_ = stderr.Close()
					select {
					case <-pumpsDone:
					case <-time.After(500 * time.Millisecond):
					}
				}
			}
			_ = cmd.Wait()
			if sess.tree != nil {
				sess.tree.Close()
			}
			sess.mu.Lock()
			sess.exited = true
			sess.exitedAt = time.Now()
			sess.mu.Unlock()
			close(sess.doneCh)
		}()

		mgr.mu.Lock()
		mgr.starting--
		reserved = false
		mgr.sessions[id] = sess
		mgr.mu.Unlock()

		return sessionStartOutput{SessionID: id, Shell: bin, Status: "started"}, nil
	})
}

type sessionSendInput struct {
	SessionID     string `json:"session_id" jsonschema:"Interactive session ID from shell_session_start"`
	Input         string `json:"input,omitempty" jsonschema:"Command or text to write to session stdin (leave empty to just read new output)"`
	AppendNewline *bool  `json:"append_newline,omitempty" jsonschema:"Append newline after input (default true)"`
	WaitMs        int    `json:"wait_ms,omitempty" jsonschema:"Milliseconds to wait for command output (default 1500, max 30000)"`
}

type sessionSendOutput struct {
	SessionID string `json:"session_id"`
	Output    string `json:"output"`
	Running   bool   `json:"running"`
	Truncated bool   `json:"truncated,omitempty"`
}

func registerSessionSend(srv *mcp.Server, deps tools.Dependencies, mgr *sessionManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "shell_session_send",
		Title:       "Send Input to Shell Session",
		Description: "Send a command or stdin text to an active interactive shell session and read buffered output.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(true),
		},
	}, func(ctx context.Context, in sessionSendInput) (sessionSendOutput, error) {
		mgr.mu.Lock()
		sess, ok := mgr.sessions[in.SessionID]
		mgr.mu.Unlock()
		if !ok {
			if in.Input != "" {
				if err := deps.Policy.CheckCommand(in.Input); err != nil {
					return sessionSendOutput{}, err
				}
			}
			return sessionSendOutput{}, fmt.Errorf("unknown session_id %q", in.SessionID)
		}

		sess.touch()
		if in.Input != "" {
			appendNL := true
			if in.AppendNewline != nil {
				appendNL = *in.AppendNewline
			}
			if err := sess.writeCheckedInput(deps.Policy, in.Input, appendNL); err != nil {
				return sessionSendOutput{}, err
			}
		}

		waitMs := in.WaitMs
		if waitMs <= 0 {
			waitMs = 1500
		}
		if waitMs > 30000 {
			waitMs = 30000
		}

		// A read-only poll returns already-buffered output immediately instead of waiting.
		if in.Input != "" || !sess.hasOutput() {
			// Wait the requested wait_ms, or return early if the session process exits
			// (in which case no more output can arrive).
			deadline := time.NewTimer(time.Duration(waitMs) * time.Millisecond)
			defer deadline.Stop()
			select {
			case <-deadline.C:
			case <-sess.doneCh:
			case <-ctx.Done():
				return sessionSendOutput{}, ctx.Err()
			}
		}

		raw, running := sess.drain()
		maxBytes := deps.Policy.Config().MaxOutputBytes
		if maxBytes <= 0 {
			maxBytes = 32768
		}
		trimmed, truncated, _ := truncateOutput(raw, maxBytes, "session", false)
		return sessionSendOutput{
			SessionID: in.SessionID,
			Output:    trimmed,
			Running:   running,
			Truncated: truncated,
		}, nil
	})
}

type sessionCloseInput struct {
	SessionID string `json:"session_id" jsonschema:"Interactive session ID to close"`
}

type sessionCloseOutput struct {
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
}

func registerSessionClose(srv *mcp.Server, deps tools.Dependencies, mgr *sessionManager) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "shell_session_close",
		Title:       "Close Shell Session",
		Description: "Terminate and clean up an interactive shell session.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(true),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(_ context.Context, in sessionCloseInput) (sessionCloseOutput, error) {
		mgr.mu.Lock()
		sess, ok := mgr.sessions[in.SessionID]
		if ok {
			delete(mgr.sessions, in.SessionID)
		}
		mgr.mu.Unlock()
		if !ok {
			return sessionCloseOutput{}, fmt.Errorf("unknown session_id %q", in.SessionID)
		}
		_ = sess.close()
		return sessionCloseOutput{SessionID: in.SessionID, Status: "closed"}, nil
	})
}

func resolveInteractiveShell(requested string) (string, []string, error) {
	req := strings.ToLower(strings.TrimSpace(requested))
	if runtime.GOOS == "windows" {
		switch req {
		case "":
			if p := lookPwsh(); p != "" {
				return p, []string{"-NoLogo", "-NoProfile", "-Command", "-"}, nil
			}
			return resolveSystemShellBinary("powershell.exe"), []string{"-NoLogo", "-NoProfile", "-Command", "-"}, nil
		case "powershell", "powershell.exe":
			return resolveSystemShellBinary("powershell.exe"), []string{"-NoLogo", "-NoProfile", "-Command", "-"}, nil
		case "pwsh", "pwsh.exe":
			if p := lookPwsh(); p != "" {
				return p, []string{"-NoLogo", "-NoProfile", "-Command", "-"}, nil
			}
			return resolveSystemShellBinary("powershell.exe"), []string{"-NoLogo", "-NoProfile", "-Command", "-"}, nil
		case "cmd", "cmd.exe":
			return resolveSystemShellBinary("cmd.exe"), []string{"/Q"}, nil
		case "sh":
			if p, err := exec.LookPath("sh"); err == nil && p != "" {
				return p, nil, nil
			}
			return "", nil, errors.New(`shell "sh" is not available on Windows (not found on PATH); use powershell, pwsh, or cmd`)
		default:
			return "", nil, fmt.Errorf("unsupported shell %q on Windows; allowed: powershell, pwsh, cmd, or sh (if installed)", requested)
		}
	}
	switch req {
	case "", "sh":
		return "sh", nil, nil
	case "bash":
		return "bash", nil, nil
	case "zsh":
		return "zsh", nil, nil
	case "pwsh":
		if p := lookPwsh(); p != "" {
			return p, []string{"-NoLogo", "-NoProfile", "-Command", "-"}, nil
		}
		return "", nil, errors.New(`shell "pwsh" is not installed or not on PATH; use sh, bash, or zsh`)
	default:
		return "", nil, fmt.Errorf("unsupported shell %q; allowed: sh, bash, zsh, or pwsh", requested)
	}
}
