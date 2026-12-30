package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
)

const (
	maxBatchCalls      = 20
	maxBatchImageBytes = 32 * 1024 * 1024
)

type batchCallInput struct {
	Tool string         `json:"tool" jsonschema:"Tool name to call"`
	Args map[string]any `json:"args,omitempty" jsonschema:"Arguments object for that tool"`
}

type batchInput struct {
	Calls       []batchCallInput `json:"calls" jsonschema:"Ordered list of tool calls to run in one request (max 20); never nest batch or batch_read"`
	StopOnError bool             `json:"stop_on_error,omitempty" jsonschema:"Stop at the first failed call instead of continuing"`
}

type batchCallResult struct {
	Tool   string          `json:"tool"`
	OK     bool            `json:"ok"`
	Output json.RawMessage `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type batchOutput struct {
	Results []batchCallResult `json:"results"`
}

// RegisterBatch adds batch_read (read-only) and batch (write/mixed) meta-tools that run multiple
// registered tool calls in one MCP request, collapsing model roundtrips and repeated context cost.
func RegisterBatch(srv *mcp.Server, deps Dependencies) {
	RegisterRaw(srv, deps, &mcp.Tool{
		Name:  "batch_read",
		Title: "Run Multiple Read-Only Tools in One Call",
		Description: "Run several read-only tool calls sequentially in one request and return each result. " +
			"Prefer this over batch whenever every subcall is read-only (for example fs_list + fs_read, " +
			"window_list + ui_inspect, screen_info + screen_capture) because it runs without write approval prompts. " +
			"Each entry is {\"tool\": \"<name>\", \"args\": {...}} matching that tool's input schema. " +
			"Write or exec tools are rejected. Failures are reported per call unless stop_on_error=true.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    true,
			DestructiveHint: BoolPtr(false),
			OpenWorldHint:   BoolPtr(false),
		},
	}, func(ctx context.Context, in batchInput) (*mcp.CallToolResult, error) {
		return runBatch(ctx, deps.Registry, in, true)
	})

	RegisterRaw(srv, deps, &mcp.Tool{
		Name:  "batch",
		Title: "Run Multiple Tools in One Call",
		Description: "Run several tool calls sequentially in one request and return each result. " +
			"Use this when combining steps that include writes, edits, or commands (for example multiple fs_edit calls). " +
			"When all calls are read-only, use batch_read instead. " +
			"Each entry is {\"tool\": \"<name>\", \"args\": {...}} matching that tool's input schema. " +
			"Failures are reported per call unless stop_on_error=true. Do not nest batch or batch_read.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: BoolPtr(true),
			OpenWorldHint:   BoolPtr(true),
		},
	}, func(ctx context.Context, in batchInput) (*mcp.CallToolResult, error) {
		return runBatch(ctx, deps.Registry, in, false)
	})
}

func runBatch(ctx context.Context, reg *Registry, in batchInput, readOnlyOnly bool) (*mcp.CallToolResult, error) {
	if len(in.Calls) == 0 {
		return nil, errors.New("calls list must not be empty")
	}
	if len(in.Calls) > maxBatchCalls {
		return nil, fmt.Errorf("calls list exceeds maximum of %d calls", maxBatchCalls)
	}
	// Pre-validate every entry (tool existence, read-only constraint, and input schema)
	// before executing any call so invalid trailing entries never leave partial side effects.
	type preparedEntry struct {
		name string
		call preparedToolCall
	}
	prepared := make([]preparedEntry, 0, len(in.Calls))
	for i, call := range in.Calls {
		name := strings.TrimSpace(call.Tool)
		if name == "" {
			return nil, fmt.Errorf("call %d needs a tool name", i+1)
		}
		if name == "batch" || name == "batch_read" || name == "macro_run" || name == "macro_save" || name == "macro_delete" {
			return nil, fmt.Errorf("tool %q cannot be nested inside batch or macro execution", name)
		}
		fn, found, err := reg.prepareCall(name, call.Args, readOnlyOnly)
		if !found {
			return nil, fmt.Errorf("call %d: unknown or unavailable tool %q", i+1, name)
		}
		if err != nil {
			return nil, fmt.Errorf("call %d (%s): %w", i+1, name, err)
		}
		prepared = append(prepared, preparedEntry{name: name, call: fn})
	}

	if readOnlyOnly {
		ctx = WithReadOnlyBatch(ctx)
	}

	out := batchOutput{Results: make([]batchCallResult, 0, len(prepared))}
	var images []mcp.Content
	var totalImageBytes int

	for _, entry := range prepared {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		name := entry.name
		res, err := entry.call(ctx)

		// Immediately abort the batch on user cancellation, global kill-switch pause,
		// or rate-limit exhaustion instead of continuing subsequent subcalls.
		if errors.Is(err, ErrUserCancelled) || errors.Is(err, policy.ErrPaused) || errors.Is(err, policy.ErrRateLimited) {
			return nil, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}

		item := batchCallResult{Tool: name}
		if err != nil {
			item.Error = err.Error()
		} else {
			item.OK = true
			var texts []string
			var subImages []mcp.Content
			var subImageBytes int
			if res != nil {
				for _, c := range res.Content {
					switch tc := c.(type) {
					case *mcp.TextContent:
						texts = append(texts, tc.Text)
					case *mcp.ImageContent:
						cp := *tc
						subImageBytes += len(cp.Data)
						subImages = append(subImages, &cp)
					}
				}
			}
			if res != nil && res.IsError {
				item.OK = false
				item.Error = strings.Join(texts, "\n")
				if item.Error == "" {
					item.Error = "tool returned error"
				}
			} else if totalImageBytes+subImageBytes > maxBatchImageBytes {
				item.OK = false
				item.Error = fmt.Sprintf("batch image payload exceeds %d MB limit", maxBatchImageBytes/(1024*1024))
			} else {
				totalImageBytes += subImageBytes
				images = append(images, subImages...)
				switch {
				case len(texts) == 1 && json.Valid([]byte(texts[0])):
					item.Output = json.RawMessage(texts[0])
				case len(texts) > 0:
					if b, mErr := json.Marshal(strings.Join(texts, "\n")); mErr == nil {
						item.Output = b
					}
				}
			}
		}

		out.Results = append(out.Results, item)
		if !item.OK && in.StopOnError {
			break
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	content := make([]mcp.Content, 0, 1+len(images))
	content = append(content, &mcp.TextContent{Text: string(b)})
	content = append(content, images...)
	return &mcp.CallToolResult{
		Content:           content,
		StructuredContent: json.RawMessage(b),
	}, nil
}
