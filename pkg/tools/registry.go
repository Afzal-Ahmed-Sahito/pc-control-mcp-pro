package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
)

// Dependencies bundles shared runtime services injected into every tool pack.
type Dependencies struct {
	Policy     *policy.Engine
	Platform   platform.Platform
	Transport  string // "http" or "stdio"
	PublicURL  string // optional external HTTPS base URL (used for icon URLs)
	DataDir    string // optional data directory for persistent macros.json
	OnActivity func(toolName, label string)
	Cancel     *CancelController // optional user-interrupt controller (Esc key on Windows)
	Registry   *Registry         // populated by Register, used by the batch tool
}

// ToolInvoker executes a registered tool with decoded JSON-style arguments.
type ToolInvoker func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error)

type preparedToolCall func(ctx context.Context) (*mcp.CallToolResult, error)
type toolPreparer func(args map[string]any) (preparedToolCall, error)

type registeredTool struct {
	prepare  toolPreparer
	readOnly bool
}

// Registry maps tool names to their policy-wrapped invokers so meta-tools can dispatch calls,
// and tracks shutdown cleanup callbacks registered by tool packs.
type Registry struct {
	mu       sync.RWMutex
	invokers map[string]registeredTool
	cleanups []func()
	closed   bool
}

// NewRegistry creates an empty tool registry.
func NewRegistry() *Registry {
	return &Registry{invokers: make(map[string]registeredTool)}
}

// RegisterCleanup registers a cleanup function to be invoked when Close is called.
// If the registry is already closed, fn is invoked immediately.
func (r *Registry) RegisterCleanup(fn func()) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		fn()
		return
	}
	r.cleanups = append(r.cleanups, fn)
	r.mu.Unlock()
}

// Close invokes all registered cleanup functions safely in reverse registration order.
// It is idempotent and safe to call multiple times or on a nil Registry.
func (r *Registry) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	fns := r.cleanups
	r.cleanups = nil
	r.mu.Unlock()

	for i := len(fns) - 1; i >= 0; i-- {
		if fn := fns[i]; fn != nil {
			fn()
		}
	}
}

func (r *Registry) add(name string, readOnly bool, inv ToolInvoker) {
	if r == nil {
		return
	}
	r.addPrepared(name, readOnly, func(args map[string]any) (preparedToolCall, error) {
		return func(ctx context.Context) (*mcp.CallToolResult, error) {
			return inv(ctx, args)
		}, nil
	})
}

func (r *Registry) addPrepared(name string, readOnly bool, prep toolPreparer) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.invokers[name] = registeredTool{prepare: prep, readOnly: readOnly}
	r.mu.Unlock()
}

// prepareCall validates that name is registered, permitted under readOnlyOnly, and that args
// satisfy the tool's input JSON schema, returning a ready-to-run closure.
func (r *Registry) prepareCall(name string, args map[string]any, readOnlyOnly bool) (call preparedToolCall, found bool, err error) {
	if r == nil {
		return nil, false, nil
	}
	r.mu.RLock()
	entry, ok := r.invokers[name]
	r.mu.RUnlock()
	if !ok {
		return nil, false, nil
	}
	if readOnlyOnly && !entry.readOnly {
		return nil, true, fmt.Errorf("tool %q is not read-only; use batch for write or exec tools", name)
	}
	call, err = entry.prepare(args)
	return call, true, err
}

// invoke runs a registered tool by name. found is false when the tool is not registered
// (unknown name or hidden by the active policy profile). When readOnlyOnly is true,
// non-read-only tools are rejected before execution.
func (r *Registry) invoke(ctx context.Context, name string, args map[string]any, readOnlyOnly bool) (res *mcp.CallToolResult, found bool, err error) {
	call, found, err := r.prepareCall(name, args, readOnlyOnly)
	if !found || err != nil {
		return nil, found, err
	}
	res, err = call(ctx)
	return res, true, err
}

// IsGUITool reports whether a tool performs active screen/GUI computer use.
func IsGUITool(name string) bool {
	switch name {
	case "screen_capture", "desktop_snapshot", "mouse_action", "keyboard_action", "paste_text",
		"gui_batch", "ui_inspect", "ui_click", "ui_action", "ui_read_text", "ocr_click",
		"image_click", "wait_for", "cursor_info", "pixel_inspect", "window_manage",
		"window_send", "desktop_manage", "app_launch":
		return true
	default:
		return false
	}
}

func activityLabel(ctx context.Context, tool *mcp.Tool) string {
	client := ClientLabelFromContext(ctx)
	var action string
	switch tool.Name {
	case "screen_capture":
		action = "Viewing screen"
	case "screen_info":
		action = "Checking displays"
	case "mouse_action":
		action = "Moving mouse"
	case "keyboard_action":
		action = "Typing / key input"
	case "gui_batch":
		action = "Running GUI sequence"
	case "batch":
		action = "Running tool batch"
	case "batch_read":
		action = "Reading data in batch"
	case "ui_inspect":
		action = "Inspecting UI"
	case "ui_click":
		action = "Clicking UI element"
	case "ui_action":
		action = "Invoking UI pattern"
	case "ocr_click":
		action = "Clicking OCR text"
	case "image_click":
		action = "Finding icon on screen"
	case "desktop_snapshot":
		action = "Capturing desktop snapshot"
	case "paste_text":
		action = "Pasting text"
	case "ui_read_text":
		action = "Reading window text"
	case "pixel_inspect":
		action = "Inspecting pixel color"
	case "window_send":
		action = "Sending background input"
	case "app_list":
		action = "Listing installed apps"
	case "file_search_fast":
		action = "Searching Windows index"
	case "registry_read":
		action = "Reading registry"
	case "clipboard_history":
		action = "Checking clipboard history"
	case "wait_for":
		action = "Waiting for UI state"
	case "cursor_info":
		action = "Checking cursor"
	case "desktop_manage":
		action = "Switching virtual desktop"
	case "audio_mixer":
		action = "Adjusting audio mixer"
	case "system_monitor":
		action = "Checking system monitor"
	case "macro_save", "macro_run", "macro_list", "macro_delete":
		action = "Running saved macro"
	case "window_list":
		action = "Checking windows"
	case "window_manage":
		action = "Managing window"
	case "app_launch":
		action = "Opening app"
	case "shell_exec":
		action = "Running command"
	case "shell_session_start", "shell_session_send", "shell_session_close":
		action = "Interactive terminal"
	case "fs_read", "fs_write", "fs_edit", "fs_list", "fs_search", "fs_manage":
		action = "Working with files"
	case "clipboard_get", "clipboard_set", "clipboard_image_get", "clipboard_image_set", "clipboard_files_get":
		action = "Using clipboard"
	case "notify":
		action = "Sending notification"
	case "media_control":
		action = "Adjusting media"
	default:
		if tool.Title != "" {
			action = tool.Title
		} else {
			action = tool.Name
		}
	}
	return client + " · " + action
}

// BoolPtr returns a pointer to b (convenience for ToolAnnotations.DestructiveHint / OpenWorldHint).
func BoolPtr(b bool) *bool { return &b }

// InputSchemaWithEnums generates the JSON Schema for In and attaches "enum" constraints
// to the named top-level properties. Use this on mcp.Tool.InputSchema so both tools/list
// and server-side validation enforce allowed literal values.
func InputSchemaWithEnums[In any](enums map[string][]any) *jsonschema.Schema {
	s, err := jsonschema.For[In](nil)
	if err != nil || s == nil {
		return nil
	}
	for prop, vals := range enums {
		if ps, ok := s.Properties[prop]; ok && ps != nil {
			ps.Enum = vals
		}
	}
	return s
}

// normalizeToolMetadata removes the duplicated annotations.title (top-level Tool.Title wins per MCP spec)
// and ensures all read-only tools emit destructiveHint: false consistently.
func normalizeToolMetadata(tool *mcp.Tool) *mcp.Tool {
	t := *tool
	if t.Annotations != nil {
		a := *t.Annotations
		a.Title = ""
		if a.ReadOnlyHint && a.DestructiveHint == nil {
			a.DestructiveHint = BoolPtr(false)
		}
		t.Annotations = &a
	}
	return &t
}

func clientIDFromContext(ctx context.Context) string {
	if ti := mcpauth.TokenInfoFromContext(ctx); ti != nil && ti.UserID != "" {
		return ti.UserID
	}
	return "local-stdio"
}

var sensitiveAuditKeyNeedles = []string{
	"text",
	"content",
	"password",
	"passphrase",
	"secret",
	"token",
	"env",
}

func containsFoldASCII(haystack []byte, lowerNeedle string) bool {
	n := len(lowerNeedle)
	if n == 0 || len(haystack) < n {
		return false
	}
	limit := len(haystack) - n
	first := lowerNeedle[0]
	for i := 0; i <= limit; i++ {
		c := haystack[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != first {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			hc := haystack[i+j]
			if hc >= 'A' && hc <= 'Z' {
				hc += 'a' - 'A'
			}
			if hc != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func hasSensitiveAuditKey(raw []byte) bool {
	// Fall back to full JSON unmarshaling if unicode escapes appear (e.g. \u0074ext).
	if bytes.Contains(raw, []byte(`\u`)) {
		return true
	}
	for _, needle := range sensitiveAuditKeyNeedles {
		if containsFoldASCII(raw, needle) {
			return true
		}
	}
	return false
}

// summarizeAuditArgs formats tool input arguments for audit logs with sensitive fields redacted.
func summarizeAuditArgs(raw []byte) string {
	if len(raw) == 0 || bytes.Equal(raw, []byte("{}")) || bytes.Equal(raw, []byte("null")) {
		return "{}"
	}
	if !hasSensitiveAuditKey(raw) {
		return string(raw)
	}
	var obj any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return string(raw)
	}
	redacted, changed := redactAuditValue(obj)
	if !changed {
		return string(raw)
	}
	b, err := json.Marshal(redacted)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

func cloneForRedaction(v any) any {
	switch val := v.(type) {
	case map[string]any:
		cp := make(map[string]any, len(val))
		for k, fv := range val {
			cp[k] = cloneForRedaction(fv)
		}
		return cp
	case []any:
		cp := make([]any, len(val))
		for i, elem := range val {
			cp[i] = cloneForRedaction(elem)
		}
		return cp
	default:
		return v
	}
}

func summarizeAuditMap(args map[string]any, raw []byte) string {
	if len(args) == 0 {
		return "{}"
	}
	if !hasSensitiveAuditKey(raw) {
		return string(raw)
	}
	redacted, changed := redactAuditValue(cloneForRedaction(args))
	if !changed {
		return string(raw)
	}
	b, err := json.Marshal(redacted)
	if err != nil {
		return string(raw)
	}
	return string(b)
}

func redactAuditValue(v any) (any, bool) {
	switch val := v.(type) {
	case map[string]any:
		changed := false
		for k, fv := range val {
			low := strings.ToLower(k)
			switch low {
			case "text", "content", "old_text", "new_text", "password", "passphrase", "secret", "token":
				if s, ok := fv.(string); ok && s != "" {
					val[k] = fmt.Sprintf("[redacted %d bytes]", len(s))
					changed = true
				}
			case "env":
				if m, ok := fv.(map[string]any); ok && len(m) > 0 {
					keys := make([]string, 0, len(m))
					for ek := range m {
						keys = append(keys, ek)
					}
					sort.Strings(keys)
					val[k] = "[redacted keys: " + strings.Join(keys, ",") + "]"
					changed = true
				}
			default:
				nv, subChanged := redactAuditValue(fv)
				if subChanged {
					val[k] = nv
					changed = true
				}
			}
		}
		return val, changed
	case []any:
		changed := false
		for i, elem := range val {
			nv, subChanged := redactAuditValue(elem)
			if subChanged {
				val[i] = nv
				changed = true
			}
		}
		return val, changed
	default:
		return v, false
	}
}

// decodePreparer validates raw map arguments against the tool's JSON Schema (including custom
// InputSchema enum constraints) and decodes them into In once, returning a ready-to-run closure.
func decodePreparer[In any](
	name string,
	customSchema any,
	run func(context.Context, In, []byte, string) (*mcp.CallToolResult, error),
) toolPreparer {
	var resolved *jsonschema.Resolved
	var schemaErr error
	if s, ok := customSchema.(*jsonschema.Schema); ok && s != nil {
		resolved, schemaErr = s.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	} else {
		rt := reflect.TypeFor[In]()
		for rt.Kind() == reflect.Pointer {
			rt = rt.Elem()
		}
		if rt != reflect.TypeFor[any]() {
			var schema *jsonschema.Schema
			schema, schemaErr = jsonschema.ForType(rt, &jsonschema.ForOptions{})
			if schemaErr == nil && schema != nil {
				resolved, schemaErr = schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
			}
		}
	}

	return func(args map[string]any) (preparedToolCall, error) {
		if schemaErr != nil {
			return nil, fmt.Errorf("invalid schema for %s: %w", name, schemaErr)
		}
		if len(args) == 0 {
			if resolved != nil {
				if err := resolved.Validate(map[string]any{}); err != nil {
					return nil, fmt.Errorf("validating arguments for %s: %w", name, err)
				}
			}
			var zero In
			return func(ctx context.Context) (*mcp.CallToolResult, error) {
				return run(ctx, zero, []byte("{}"), "{}")
			}, nil
		}
		if resolved != nil {
			if err := resolved.Validate(args); err != nil {
				return nil, fmt.Errorf("validating arguments for %s: %w", name, err)
			}
		}
		b, err := json.Marshal(args)
		if err != nil {
			return nil, fmt.Errorf("encode arguments for %s: %w", name, err)
		}
		var input In
		if err := json.Unmarshal(b, &input); err != nil {
			return nil, fmt.Errorf("invalid arguments for %s: %w", name, err)
		}
		summary := summarizeAuditMap(args, b)
		return func(ctx context.Context) (*mcp.CallToolResult, error) {
			return run(ctx, input, b, summary)
		}, nil
	}
}

// beginToolContext starts a cancellable tool/resource context tied to CancelController
// and (when present) the outer HTTP request's Done() channel.
func beginToolContext(ctx context.Context, cc *CancelController) (context.Context, func(), *atomic.Bool, error) {
	callCtx, cancelDone, err := cc.Begin(ctx)
	if err != nil {
		return nil, func() {}, nil, err
	}
	var httpDisconnected atomic.Bool
	httpDone := HTTPRequestDone(ctx)
	if httpDone == nil {
		return callCtx, cancelDone, &httpDisconnected, nil
	}

	select {
	case <-httpDone:
		httpDisconnected.Store(true)
		cancelDone()
		return nil, func() {}, &httpDisconnected, context.Canceled
	default:
	}

	reqCtx, reqCancel := context.WithCancel(callCtx)
	watchStop := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-httpDone:
			httpDisconnected.Store(true)
			reqCancel()
		case <-watchStop:
		}
	}()

	cleanup := func() {
		close(watchStop)
		<-watchDone
		reqCancel()
		cancelDone()
	}
	return reqCtx, cleanup, &httpDisconnected, nil
}

func classifyCancelError(outerCtx, callCtx context.Context, httpDisconnected *atomic.Bool, pol *policy.Engine, err error) error {
	if err == nil {
		return nil
	}
	if httpDisconnected != nil && httpDisconnected.Load() {
		return context.Canceled
	}
	if callCtx.Err() != nil && outerCtx.Err() == nil {
		if pol != nil && pol.Paused() {
			return policy.ErrPaused
		}
		return ErrUserCancelled
	}
	return err
}

func registerTool[In any](
	srv *mcp.Server,
	deps Dependencies,
	tool *mcp.Tool,
	handler func(ctx context.Context, input In) (*mcp.CallToolResult, error),
) {
	readOnly := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	if deps.Policy != nil && !deps.Policy.ToolAllowed(tool.Name, readOnly) {
		return
	}

	recordAudit := func(ev policy.AuditEvent) {
		if deps.Policy != nil {
			deps.Policy.RecordAudit(ev)
		}
	}

	isBatch := tool.Name == "batch" || tool.Name == "batch_read"

	invokeWithRaw := func(ctx context.Context, input In, rawArgs []byte, precomputedSummary string) (*mcp.CallToolResult, error) {
		start := time.Now()
		clientID := clientIDFromContext(ctx)

		argsSummary := precomputedSummary
		if argsSummary == "" {
			if rawArgs == nil {
				if b, err := json.Marshal(input); err == nil {
					rawArgs = b
				}
			}
			argsSummary = summarizeAuditArgs(rawArgs)
		}

		if deps.Policy != nil {
			var polErr error
			if isBatch {
				// Outer batch wrappers enforce pause/profile/disabled without consuming a
				// rate-limit token; each subcall consumes its own token (N instead of N+1).
				polErr = deps.Policy.CheckToolNoRateLimit(tool.Name, readOnly)
			} else {
				polErr = deps.Policy.CheckTool(tool.Name, readOnly)
			}
			if polErr != nil {
				recordAudit(policy.AuditEvent{
					ClientID:   clientID,
					Transport:  deps.Transport,
					Tool:       tool.Name,
					Args:       argsSummary,
					DurationMs: time.Since(start).Milliseconds(),
					OK:         false,
					Error:      polErr.Error(),
				})
				return nil, polErr
			}
		}

		callCtx, done, httpDisconnected, cancelErr := beginToolContext(ctx, deps.Cancel)
		if cancelErr != nil {
			recordAudit(policy.AuditEvent{
				ClientID:   clientID,
				Transport:  deps.Transport,
				Tool:       tool.Name,
				Args:       argsSummary,
				DurationMs: time.Since(start).Milliseconds(),
				OK:         false,
				Error:      cancelErr.Error(),
			})
			return nil, cancelErr
		}
		defer done()

		if deps.OnActivity != nil {
			deps.OnActivity(tool.Name, activityLabel(ctx, tool))
		}

		res, err := handler(callCtx, input)
		err = classifyCancelError(ctx, callCtx, httpDisconnected, deps.Policy, err)
		ev := policy.AuditEvent{
			ClientID:   clientID,
			Transport:  deps.Transport,
			Tool:       tool.Name,
			Args:       argsSummary,
			DurationMs: time.Since(start).Milliseconds(),
			OK:         err == nil,
		}
		if err != nil {
			ev.Error = err.Error()
		}
		recordAudit(ev)
		return res, err
	}

	if !isBatch {
		deps.Registry.addPrepared(tool.Name, readOnly, decodePreparer(tool.Name, tool.InputSchema, invokeWithRaw))
	}

	mcp.AddTool(srv, normalizeToolMetadata(tool), func(ctx context.Context, req *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		ctx = attachSessionClient(ctx, req)
		var rawArgs []byte
		if req != nil && req.Params != nil && len(req.Params.Arguments) > 0 {
			rawArgs = req.Params.Arguments
		}
		res, err := invokeWithRaw(ctx, input, rawArgs, "")
		return res, nil, err
	})
}

// Register adds a typed MCP tool wrapped with policy enforcement and structured audit logging.
// It omits outputSchema from tools/list (Gemini never uses it) and still returns both text JSON
// content and structured content.
func Register[In, Out any](
	srv *mcp.Server,
	deps Dependencies,
	tool *mcp.Tool,
	handler func(ctx context.Context, input In) (Out, error),
) {
	registerTool(srv, deps, tool, func(ctx context.Context, input In) (*mcp.CallToolResult, error) {
		out, err := handler(ctx, input)
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(out)
		if err != nil {
			return nil, fmt.Errorf("marshaling output: %w", err)
		}
		return &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: string(b)}},
			StructuredContent: json.RawMessage(b),
		}, nil
	})
}

// RegisterRaw adds a typed MCP tool that returns a full *mcp.CallToolResult (e.g. ImageContent + TextContent),
// still wrapped with policy enforcement, kill-switch, rate limiting, and audit logging.
func RegisterRaw[In any](
	srv *mcp.Server,
	deps Dependencies,
	tool *mcp.Tool,
	handler func(ctx context.Context, input In) (*mcp.CallToolResult, error),
) {
	registerTool(srv, deps, tool, handler)
}

// RegisterResource adds a read-only MCP resource wrapped with policy enforcement
// (checking both policyName and pairedTool), user cancellation, and audit logging.
// If either policyName or pairedTool is statically disabled, the resource is not advertised.
func RegisterResource(
	srv *mcp.Server,
	deps Dependencies,
	res *mcp.Resource,
	policyName string,
	pairedTool string,
	handler func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error),
) {
	if deps.Policy != nil {
		if !deps.Policy.ToolAllowed(policyName, true) {
			return
		}
		if pairedTool != "" && !deps.Policy.ToolAllowed(pairedTool, true) {
			return
		}
	}

	srv.AddResource(res, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		start := time.Now()
		clientID := clientIDFromContext(ctx)
		uri := res.URI
		if req != nil && req.Params != nil && req.Params.URI != "" {
			uri = req.Params.URI
		}

		recordAudit := func(err error) {
			if deps.Policy == nil {
				return
			}
			ev := policy.AuditEvent{
				ClientID:   clientID,
				Transport:  deps.Transport,
				Tool:       policyName,
				Args:       uri,
				DurationMs: time.Since(start).Milliseconds(),
				OK:         err == nil,
			}
			if err != nil {
				ev.Error = err.Error()
			}
			deps.Policy.RecordAudit(ev)
		}

		if deps.Policy != nil {
			if err := deps.Policy.CheckTool(policyName, true); err != nil {
				recordAudit(err)
				return nil, err
			}
		}

		callCtx, done, httpDisconnected, cancelErr := beginToolContext(ctx, deps.Cancel)
		if cancelErr != nil {
			recordAudit(cancelErr)
			return nil, cancelErr
		}
		defer done()

		out, err := handler(callCtx, req)
		err = classifyCancelError(ctx, callCtx, httpDisconnected, deps.Policy, err)
		recordAudit(err)
		return out, err
	})
}

func attachSessionClient(ctx context.Context, req *mcp.CallToolRequest) context.Context {
	if req == nil || req.Session == nil {
		return ctx
	}
	if init := req.Session.InitializeParams(); init != nil && init.ClientInfo != nil && init.ClientInfo.Name != "" {
		return WithSessionClientName(ctx, init.ClientInfo.Name)
	}
	return ctx
}
