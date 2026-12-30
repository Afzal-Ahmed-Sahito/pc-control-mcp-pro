package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
)

func TestRunBatchSkipsImagesOnErrorSubcall(t *testing.T) {
	reg := NewRegistry()
	reg.add("fail_with_image", true, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{
				&mcp.TextContent{Text: "something broke"},
				&mcp.ImageContent{Data: []byte{1, 2, 3}, MIMEType: "image/png"},
			},
		}, nil
	})
	reg.add("ok_with_image", true, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{
				&mcp.TextContent{Text: `{"ok":true}`},
				&mcp.ImageContent{Data: []byte{4, 5, 6}, MIMEType: "image/png"},
			},
		}, nil
	})

	res, err := runBatch(context.Background(), reg, batchInput{
		Calls: []batchCallInput{
			{Tool: "fail_with_image"},
			{Tool: "ok_with_image"},
		},
	}, true)
	if err != nil {
		t.Fatalf("runBatch: %v", err)
	}

	var out batchOutput
	if err := json.Unmarshal(res.StructuredContent.(json.RawMessage), &out); err != nil {
		t.Fatalf("unmarshal batch output: %v", err)
	}
	if len(out.Results) != 2 || out.Results[0].OK || out.Results[0].Error != "something broke" || !out.Results[1].OK {
		t.Fatalf("unexpected batch results: %+v", out.Results)
	}

	imgCount := 0
	for _, c := range res.Content {
		if img, ok := c.(*mcp.ImageContent); ok {
			imgCount++
			if len(img.Data) != 3 || img.Data[0] != 4 {
				t.Fatalf("forwarded wrong image payload: %v", img.Data)
			}
		}
	}
	if imgCount != 1 {
		t.Fatalf("expected exactly 1 image (from ok_with_image only), got %d", imgCount)
	}
}

func TestRunBatchEmptyErrorTextAndStopOnError(t *testing.T) {
	reg := NewRegistry()
	calledSecond := false
	reg.add("empty_err", true, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{IsError: true}, nil
	})
	reg.add("second", true, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		calledSecond = true
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"ok":true}`}}}, nil
	})

	res, err := runBatch(context.Background(), reg, batchInput{
		Calls:       []batchCallInput{{Tool: "empty_err"}, {Tool: "second"}},
		StopOnError: true,
	}, true)
	if err != nil {
		t.Fatalf("runBatch: %v", err)
	}
	if calledSecond {
		t.Fatal("StopOnError=true should not invoke second call")
	}
	var out batchOutput
	if err := json.Unmarshal(res.StructuredContent.(json.RawMessage), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 || out.Results[0].OK || out.Results[0].Error == "" {
		t.Fatalf("expected non-empty fallback error message, got %+v", out.Results)
	}
}

func TestBatchPropagatesEscCancelOnLastSubcallAndPause(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	cc := NewCancelController(50 * time.Millisecond)
	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Cancel: cc, Registry: reg, Transport: "stdio"}

	RegisterBatch(srv, deps)
	Register(srv, deps, &mcp.Tool{
		Name:        "slow_read",
		Title:       "Slow Read",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ struct{}) (map[string]bool, error) {
		go func() {
			time.Sleep(15 * time.Millisecond)
			cc.Trigger()
		}()
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch_read",
		Arguments: map[string]any{
			"calls": []any{map[string]any{"tool": "slow_read"}},
		},
	})
	if err != nil {
		t.Fatalf("CallTool transport error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected batch_read to return error on Esc cancel of last subcall, got %+v", res)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "cancelled by user") {
		t.Fatalf("expected ErrUserCancelled message, got %q", text)
	}
}

func TestAuditArgsRedactionAndReadOnlyBatchContext(t *testing.T) {
	raw := []byte(`{"path":"/tmp/a","content":"super-secret-body","env":{"API_KEY":"123","TOKEN":"xyz"},"actions":[{"type":"type_text","text":"my-password"}]}`)
	summary := summarizeAuditArgs(raw)
	for _, leaked := range []string{"super-secret-body", "123", "xyz", "my-password"} {
		if strings.Contains(summary, leaked) {
			t.Fatalf("audit summary leaked secret %q: %s", leaked, summary)
		}
	}
	if !strings.Contains(summary, "[redacted 17 bytes]") || !strings.Contains(summary, "[redacted keys: API_KEY,TOKEN]") {
		t.Fatalf("unexpected redacted audit summary: %s", summary)
	}

	if IsReadOnlyBatch(context.Background()) {
		t.Fatal("plain context should not be read-only batch")
	}
	if !IsReadOnlyBatch(WithReadOnlyBatch(context.Background())) {
		t.Fatal("WithReadOnlyBatch context should report true")
	}
}

func TestDecodeInvokerSchemaValidationAndResourcePolicy(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.DisabledTools = []string{"clipboard_get"}
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Registry: reg, Cancel: NewCancelController(50 * time.Millisecond), Transport: "stdio"}

	type reqIn struct {
		Path string `json:"path"`
	}
	Register(srv, deps, &mcp.Tool{
		Name:        "need_path",
		Title:       "Need Path",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, in reqIn) (map[string]string, error) {
		return map[string]string{"path": in.Path}, nil
	})
	RegisterBatch(srv, deps)

	// batch and batch_read must not self-register in deps.Registry.
	if _, found, _ := reg.invoke(context.Background(), "batch", nil, false); found {
		t.Fatal("batch should not be registered in Registry")
	}

	// Missing required field must fail schema validation via decodeInvoker.
	if _, _, err := reg.invoke(context.Background(), "need_path", map[string]any{}, true); err == nil {
		t.Fatal("expected schema validation error for missing required path")
	}
	if res, found, err := reg.invoke(context.Background(), "need_path", map[string]any{"path": "/ok"}, true); !found || err != nil || res == nil {
		t.Fatalf("expected valid invoke to succeed, found=%v err=%v", found, err)
	}

	// Register a resource paired with disabled clipboard_get (must be hidden) and an enabled resource.
	RegisterResource(srv, deps, &mcp.Resource{URI: "host://clipboard/text", Name: "clip"}, "resource:clipboard", "clipboard_get",
		func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "host://clipboard/text", Text: "secret"}}}, nil
		})
	RegisterResource(srv, deps, &mcp.Resource{URI: "host://system/summary", Name: "sys"}, "resource:system_summary", "system_info",
		func(_ context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "host://system/summary", Text: "{}"}}}, nil
		})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	listRes, err := sess.ListResources(ctx, &mcp.ListResourcesParams{})
	if err != nil {
		t.Fatal(err)
	}
	if len(listRes.Resources) != 1 || listRes.Resources[0].URI != "host://system/summary" {
		t.Fatalf("disabled paired tool resource should be hidden; got %+v", listRes.Resources)
	}

	// Reading enabled resource must record an audit event and honor Pause kill-switch.
	if _, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "host://system/summary"}); err != nil {
		t.Fatalf("ReadResource failed: %v", err)
	}
	recent := pol.RecentAudit(10)
	foundAudit := false
	for _, ev := range recent {
		if ev.Tool == "resource:system_summary" && ev.OK {
			foundAudit = true
		}
	}
	if !foundAudit {
		t.Fatalf("expected audit event for resource:system_summary, got %+v", recent)
	}

	pol.SetPaused(true)
	if _, err := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "host://system/summary"}); err == nil {
		t.Fatal("expected paused policy to reject ReadResource")
	}
	pol.SetPaused(false)

	// Nil policy guard must not panic.
	nilSrv := mcp.NewServer(&mcp.Implementation{Name: "nil-pol", Version: "1.0.0"}, nil)
	nilReg := NewRegistry()
	Register(nilSrv, Dependencies{Registry: nilReg}, &mcp.Tool{
		Name:        "ping",
		Title:       "Ping",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ struct{}) (string, error) {
		return "pong", nil
	})
	if _, found, err := nilReg.invoke(context.Background(), "ping", nil, true); !found || err != nil {
		t.Fatalf("nil policy tool invoke failed: found=%v err=%v", found, err)
	}

	// batch_read must reject write tools.
	reg.add("writer", false, func(_ context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
		return nil, errors.New("should not run")
	})
	if _, _, err := reg.invoke(context.Background(), "writer", nil, true); err == nil {
		t.Fatal("expected readOnlyOnly invoke to reject write tool")
	}
}

func TestRegistryCleanupOrderAndIdempotency(t *testing.T) {
	var nilReg *Registry
	nilReg.RegisterCleanup(func() { t.Fatal("should not run on nil registry") })
	nilReg.Close()

	reg := NewRegistry()
	var order []string
	reg.RegisterCleanup(nil)
	reg.RegisterCleanup(func() { order = append(order, "first") })
	reg.RegisterCleanup(func() { order = append(order, "second") })

	reg.Close()
	reg.Close() // idempotent

	if len(order) != 2 || order[0] != "second" || order[1] != "first" {
		t.Fatalf("unexpected cleanup order: %v", order)
	}

	// Registering after Close runs immediately.
	lateRan := false
	reg.RegisterCleanup(func() { lateRan = true })
	if !lateRan {
		t.Fatal("expected cleanup registered after Close to run immediately")
	}
}

func TestBatchFullPreValidationBeforeFirstCall(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Registry: reg, Transport: "stdio"}

	sideEffects := 0
	type reqIn struct {
		Path string `json:"path"`
	}
	Register(srv, deps, &mcp.Tool{
		Name:        "side_effect_write",
		Title:       "Side Effect Write",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: false},
	}, func(_ context.Context, in reqIn) (map[string]string, error) {
		sideEffects++
		return map[string]string{"path": in.Path}, nil
	})
	Register(srv, deps, &mcp.Tool{
		Name:        "read_ok",
		Title:       "Read OK",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, in reqIn) (map[string]string, error) {
		sideEffects++
		return map[string]string{"path": in.Path}, nil
	})

	// 1. Trailing unknown tool must reject BEFORE call #1 executes.
	if _, err := runBatch(context.Background(), reg, batchInput{
		Calls: []batchCallInput{
			{Tool: "side_effect_write", Args: map[string]any{"path": "/a"}},
			{Tool: "does_not_exist"},
		},
	}, false); err == nil {
		t.Fatal("expected trailing unknown tool to fail pre-validation")
	}
	if sideEffects != 0 {
		t.Fatalf("call #1 ran despite trailing unknown tool (sideEffects=%d)", sideEffects)
	}

	// 2. Trailing invalid schema args must reject BEFORE call #1 executes.
	if _, err := runBatch(context.Background(), reg, batchInput{
		Calls: []batchCallInput{
			{Tool: "side_effect_write", Args: map[string]any{"path": "/a"}},
			{Tool: "read_ok", Args: map[string]any{}}, // missing required path
		},
	}, false); err == nil {
		t.Fatal("expected trailing invalid args to fail pre-validation")
	}
	if sideEffects != 0 {
		t.Fatalf("call #1 ran despite trailing schema error (sideEffects=%d)", sideEffects)
	}

	// 3. Trailing write tool in batch_read must reject BEFORE call #1 executes.
	if _, err := runBatch(context.Background(), reg, batchInput{
		Calls: []batchCallInput{
			{Tool: "read_ok", Args: map[string]any{"path": "/a"}},
			{Tool: "side_effect_write", Args: map[string]any{"path": "/b"}},
		},
	}, true); err == nil {
		t.Fatal("expected trailing write tool in batch_read to fail pre-validation")
	}
	if sideEffects != 0 {
		t.Fatalf("call #1 ran despite trailing write tool in batch_read (sideEffects=%d)", sideEffects)
	}
}

func TestBatchRateLimitNoDoubleChargeAndShortCircuit(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 2 // exactly enough for 2 subcalls, NOT 2+1!
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Registry: reg, Transport: "stdio"}
	RegisterBatch(srv, deps)

	runs := 0
	Register(srv, deps, &mcp.Tool{
		Name:        "ping_ro",
		Title:       "Ping RO",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ struct{}) (map[string]int, error) {
		runs++
		return map[string]int{"n": runs}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// 2 subcalls with RateLimitPerMin=2 must succeed (wrapper must not consume a 3rd token).
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch_read",
		Arguments: map[string]any{
			"calls": []any{
				map[string]any{"tool": "ping_ro"},
				map[string]any{"tool": "ping_ro"},
			},
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("expected 2-call batch_read with limit=2 to succeed, err=%v res=%+v", err, res)
	}
	if runs != 2 {
		t.Fatalf("expected 2 subcall runs, got %d", runs)
	}

	// Next batch with 3 calls hits rate limit on call 1 and short-circuits immediately.
	res2, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "batch_read",
		Arguments: map[string]any{
			"calls": []any{
				map[string]any{"tool": "ping_ro"},
				map[string]any{"tool": "ping_ro"},
				map[string]any{"tool": "ping_ro"},
			},
		},
	})
	if err != nil {
		t.Fatalf("CallTool transport err: %v", err)
	}
	if !res2.IsError {
		t.Fatalf("expected batch_read to abort with ErrRateLimited, got %+v", res2)
	}
	if !strings.Contains(res2.Content[0].(*mcp.TextContent).Text, "rate limit") {
		t.Fatalf("expected rate limit error text, got %q", res2.Content[0].(*mcp.TextContent).Text)
	}
}

func TestReadOnlyDestructiveHintFalseAndEnumSchema(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Registry: reg, Transport: "stdio"}

	type modeInput struct {
		Mode string `json:"mode" jsonschema:"Mode to use"`
	}
	Register(srv, deps, &mcp.Tool{
		Name:        "ro_no_hint",
		Title:       "RO Tool",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ struct{}) (string, error) {
		return "ok", nil
	})
	Register(srv, deps, &mcp.Tool{
		Name:  "enum_tool",
		Title: "Enum Tool",
		InputSchema: InputSchemaWithEnums[modeInput](map[string][]any{
			"mode": {"fast", "safe"},
		}),
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, in modeInput) (string, error) {
		return in.Mode, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	listRes, err := sess.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range listRes.Tools {
		if tl.Name == "ro_no_hint" {
			if tl.Annotations == nil || tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint {
				t.Fatalf("expected ro_no_hint to emit destructiveHint=false, got %+v", tl.Annotations)
			}
		}
		if tl.Name == "enum_tool" {
			raw, _ := json.Marshal(tl.InputSchema)
			if !strings.Contains(string(raw), `"enum":["fast","safe"]`) {
				t.Fatalf("expected enum_tool InputSchema to contain enum, got %s", string(raw))
			}
		}
	}

	// Invalid enum value must fail in batch pre-validation as well.
	if _, err := runBatch(ctx, reg, batchInput{
		Calls: []batchCallInput{{Tool: "enum_tool", Args: map[string]any{"mode": "invalid"}}},
	}, true); err == nil {
		t.Fatal("expected invalid enum value to fail batch pre-validation")
	}
	if _, err := runBatch(ctx, reg, batchInput{
		Calls: []batchCallInput{{Tool: "enum_tool", Args: map[string]any{"mode": "fast"}}},
	}, true); err != nil {
		t.Fatalf("expected valid enum value to pass batch: %v", err)
	}
}

func TestAuditRedactionFastPathAndUnicodeEscape(t *testing.T) {
	// Non-sensitive payload hits zero-unmarshal fast path.
	plain := []byte(`{"path":"/tmp/file.go","limit":50}`)
	if got := summarizeAuditArgs(plain); got != string(plain) {
		t.Fatalf("plain payload altered: got %q want %q", got, string(plain))
	}

	// Unicode-escaped sensitive key (\u0074ext -> "text") must still be redacted!
	escaped := []byte(`{"\u0074ext":"hidden-secret-value"}`)
	got := summarizeAuditArgs(escaped)
	if strings.Contains(got, "hidden-secret-value") || !strings.Contains(got, "[redacted 19 bytes]") {
		t.Fatalf("unicode-escaped sensitive key was not redacted: %q", got)
	}
}

func TestIsGUIToolAndActivityLabel(t *testing.T) {
	guiTools := []string{
		"screen_capture", "mouse_action", "keyboard_action", "gui_batch",
		"ui_inspect", "ui_click", "window_manage", "app_launch",
	}
	for _, name := range guiTools {
		if !IsGUITool(name) {
			t.Errorf("IsGUITool(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"fs_read", "shell_exec", "system_info", "batch_read"} {
		if IsGUITool(name) {
			t.Errorf("IsGUITool(%q) = true, want false", name)
		}
	}

	ctx := WithSessionClientName(context.Background(), "Cursor")
	allTools := []*mcp.Tool{
		{Name: "screen_capture"},
		{Name: "screen_info"},
		{Name: "mouse_action"},
		{Name: "keyboard_action"},
		{Name: "gui_batch"},
		{Name: "batch"},
		{Name: "batch_read"},
		{Name: "ui_inspect"},
		{Name: "ui_click"},
		{Name: "window_list"},
		{Name: "window_manage"},
		{Name: "app_launch"},
		{Name: "shell_exec"},
		{Name: "shell_session_start"},
		{Name: "fs_read"},
		{Name: "clipboard_get"},
		{Name: "notify"},
		{Name: "media_control"},
		{Name: "custom_titled", Title: "Custom Action"},
		{Name: "custom_plain"},
	}
	for _, tl := range allTools {
		lbl := activityLabel(ctx, tl)
		if !strings.HasPrefix(lbl, "Cursor · ") {
			t.Fatalf("activityLabel(%q) = %q, missing client prefix", tl.Name, lbl)
		}
	}
}

func TestHTTPDisconnectCancelsToolWithoutEscCooldown(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	cc := NewCancelController(5 * time.Second)
	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Cancel: cc, Registry: reg, Transport: "http"}

	started := make(chan struct{}, 2)
	Register(srv, deps, &mcp.Tool{
		Name:        "slow_http",
		Title:       "Slow HTTP",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ struct{}) (string, error) {
		started <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	})

	// Simulate detached outer context (like go-sdk xcontext.Detach) with WithHTTPRequestDone.
	httpDone := make(chan struct{})
	detachedCtx := WithHTTPRequestDone(context.Background(), httpDone)

	errCh := make(chan error, 1)
	go func() {
		_, _, invErr := reg.invoke(detachedCtx, "slow_http", nil, true)
		errCh <- invErr
	}()

	<-started
	close(httpDone)

	select {
	case invErr := <-errCh:
		if !errors.Is(invErr, context.Canceled) {
			t.Fatalf("expected context.Canceled on HTTP disconnect, got %v", invErr)
		}
		if errors.Is(invErr, ErrUserCancelled) {
			t.Fatalf("HTTP disconnect must NOT return ErrUserCancelled, got %v", invErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for HTTP disconnect cancellation")
	}

	// HTTP disconnect must NOT engage the 5s Esc cooldown.
	if _, done, err := cc.Begin(context.Background()); err != nil {
		t.Fatalf("HTTP disconnect unexpectedly triggered Esc cooldown: %v", err)
	} else {
		done()
	}

	// Pre-closed httpDone must fail immediately without running handler.
	preClosed := make(chan struct{})
	close(preClosed)
	_, _, preErr := reg.invoke(WithHTTPRequestDone(context.Background(), preClosed), "slow_http", nil, true)
	if !errors.Is(preErr, context.Canceled) {
		t.Fatalf("expected immediate context.Canceled on pre-closed httpDone, got %v", preErr)
	}
}

func TestMidFlightPauseReturnsErrPausedNotEsc(t *testing.T) {
	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	cc := NewCancelController(50 * time.Millisecond)
	reg := NewRegistry()
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil)
	deps := Dependencies{Policy: pol, Cancel: cc, Registry: reg, Transport: "http"}

	toolStarted := make(chan struct{}, 2)
	Register(srv, deps, &mcp.Tool{
		Name:        "wait_tool",
		Title:       "Wait Tool",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(ctx context.Context, _ struct{}) (string, error) {
		toolStarted <- struct{}{}
		<-ctx.Done()
		return "", ctx.Err()
	})

	resStarted := make(chan struct{}, 1)
	RegisterResource(srv, deps, &mcp.Resource{URI: "host://wait/res", Name: "wait"}, "resource:wait", "",
		func(ctx context.Context, _ *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			resStarted <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		})

	// 1. Mid-flight pause must return policy.ErrPaused (NOT ErrUserCancelled).
	errCh := make(chan error, 1)
	go func() {
		_, _, invErr := reg.invoke(context.Background(), "wait_tool", nil, true)
		errCh <- invErr
	}()
	<-toolStarted
	pol.SetPaused(true)
	cc.CancelActive()
	if invErr := <-errCh; !errors.Is(invErr, policy.ErrPaused) {
		t.Fatalf("mid-flight pause returned %v, want policy.ErrPaused", invErr)
	}

	// Unpause and verify Esc Trigger() still returns ErrUserCancelled.
	pol.SetPaused(false)
	go func() {
		_, _, invErr := reg.invoke(context.Background(), "wait_tool", nil, true)
		errCh <- invErr
	}()
	<-toolStarted
	cc.Trigger()
	if invErr := <-errCh; !errors.Is(invErr, ErrUserCancelled) {
		t.Fatalf("mid-flight Esc returned %v, want ErrUserCancelled", invErr)
	}
	time.Sleep(65 * time.Millisecond) // let 50ms Esc cooldown expire

	// 2. Resource mid-flight pause also returns policy.ErrPaused.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	sess, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	resErrCh := make(chan error, 1)
	go func() {
		_, rErr := sess.ReadResource(ctx, &mcp.ReadResourceParams{URI: "host://wait/res"})
		resErrCh <- rErr
	}()
	<-resStarted
	pol.SetPaused(true)
	cc.CancelActive()
	rErr := <-resErrCh
	if rErr == nil || !strings.Contains(rErr.Error(), "paused") {
		t.Fatalf("mid-flight resource pause returned %v, want paused error", rErr)
	}
}
