package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
)

func TestMacroSaveListRunSubstituteAndDelete(t *testing.T) {
	ctx := t.Context()
	tmpDir := t.TempDir()

	cfg := config.DefaultConfig().Policy
	cfg.AuditLogPath = ""
	cfg.RateLimitPerMin = 0
	pol, err := policy.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pol.Close()

	reg := NewRegistry()
	defer reg.Close()

	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.1.0"}, nil)
	deps := Dependencies{
		Policy:    pol,
		Transport: "stdio",
		DataDir:   tmpDir,
		Registry:  reg,
	}

	var echoed []string
	type echoIn struct {
		Msg string `json:"msg"`
	}
	type echoOut struct {
		Got string `json:"got"`
	}
	Register(srv, deps, &mcp.Tool{
		Name: "echo_test",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint: true,
		},
	}, func(_ context.Context, in echoIn) (echoOut, error) {
		echoed = append(echoed, in.Msg)
		return echoOut{Got: in.Msg}, nil
	})
	RegisterMacros(srv, deps)

	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, t1, nil); err != nil {
		t.Fatal(err)
	}
	cli := mcp.NewClient(&mcp.Implementation{Name: "client", Version: "1.1.0"}, nil)
	sess, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Save parameterized macro
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "macro_save",
		Arguments: map[string]any{
			"name":        "greet_flow",
			"description": "Greets user",
			"calls": []map[string]any{
				{"tool": "echo_test", "args": map[string]any{"msg": "hello {{user}}"}},
				{"tool": "echo_test", "args": map[string]any{"msg": "project {{proj}}"}},
			},
		},
	}); err != nil {
		t.Fatalf("macro_save failed: %v", err)
	}

	// List macros
	listRes, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "macro_list", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("macro_list failed: %v", err)
	}
	var listOut macroListOutput
	if err := json.Unmarshal([]byte(listRes.Content[0].(*mcp.TextContent).Text), &listOut); err != nil {
		t.Fatalf("unmarshal macro_list: %v", err)
	}
	if listOut.Count != 1 || listOut.Macros[0].Name != "greet_flow" {
		t.Fatalf("unexpected macro_list: %+v", listOut)
	}

	// Run macro with params
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name: "macro_run",
		Arguments: map[string]any{
			"name":   "greet_flow",
			"params": map[string]string{"user": "Afzal", "proj": "pc-control"},
		},
	}); err != nil {
		t.Fatalf("macro_run failed: %v", err)
	}
	if len(echoed) != 2 || echoed[0] != "hello Afzal" || echoed[1] != "project pc-control" {
		t.Fatalf("unexpected macro execution results: %+v", echoed)
	}

	// Delete macro
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "macro_delete",
		Arguments: map[string]any{"name": "greet_flow"},
	}); err != nil {
		t.Fatalf("macro_delete failed: %v", err)
	}

	// Hand-edited recursive macro in macros.json must be rejected at execution time.
	recursiveJSON := `{"loop":{"name":"loop","calls":[{"tool":"macro_run","args":{"name":"loop"}}]}}`
	if err := os.WriteFile(filepath.Join(tmpDir, "macros.json"), []byte(recursiveJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{
		Name:      "macro_run",
		Arguments: map[string]any{"name": "loop"},
	})
	if err == nil && (res == nil || !res.IsError) {
		t.Fatalf("expected hand-edited recursive macro_run to be rejected, got ok result: %+v", res)
	}
	if res != nil && len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcp.TextContent); ok && !strings.Contains(tc.Text, "cannot be nested") {
			t.Fatalf("expected nesting error, got %q", tc.Text)
		}
	}
}
