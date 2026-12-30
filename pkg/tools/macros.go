package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/config"
)

// SavedMacro represents a reusable named sequence of MCP tool calls ("muscle memory").
type SavedMacro struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	StopOnError bool             `json:"stop_on_error,omitempty"`
	Calls       []batchCallInput `json:"calls"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
	LastRunAt   *time.Time       `json:"last_run_at,omitempty"`
	RunCount    int              `json:"run_count"`
}

type macroStore struct {
	mu   sync.Mutex
	path string
}

var macroNameRx = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_\-. ]{0,63}$`)

func newMacroStore(dataDir string) *macroStore {
	if strings.TrimSpace(dataDir) == "" {
		if d, err := config.DataDir(); err == nil {
			dataDir = d
		}
	}
	p := ""
	if dataDir != "" {
		p = filepath.Join(dataDir, "macros.json")
	}
	return &macroStore{path: p}
}

func (s *macroStore) loadLocked() (map[string]SavedMacro, error) {
	if s.path == "" {
		return make(map[string]SavedMacro), nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make(map[string]SavedMacro), nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return make(map[string]SavedMacro), nil
	}
	var m map[string]SavedMacro
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parse macros file: %w", err)
	}
	if m == nil {
		m = make(map[string]SavedMacro)
	}
	return m, nil
}

func (s *macroStore) saveLocked(m map[string]SavedMacro) error {
	if s.path == "" {
		return errors.New("macro storage path unavailable")
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return os.WriteFile(s.path, b, 0o600)
	}
	return nil
}

func normalizeMacroKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// RegisterMacros adds macro_save, macro_list, macro_run, and macro_delete tools.
func RegisterMacros(srv *mcp.Server, deps Dependencies) {
	store := newMacroStore(deps.DataDir)
	registerMacroSave(srv, deps, store)
	registerMacroList(srv, deps, store)
	registerMacroRun(srv, deps, store)
	registerMacroDelete(srv, deps, store)
}

type macroSaveInput struct {
	Name        string           `json:"name" jsonschema:"Short memorable macro name (e.g. dev_workspace, morning_briefing)"`
	Description string           `json:"description,omitempty" jsonschema:"Human-readable summary of what this macro does"`
	Calls       []batchCallInput `json:"calls" jsonschema:"Ordered list of tool calls to replay (max 20 steps; cannot nest batch/macro_run)"`
	StopOnError bool             `json:"stop_on_error,omitempty" jsonschema:"Stop replaying on the first failed step (default true)"`
}

type macroSaveOutput struct {
	Name   string `json:"name"`
	Steps  int    `json:"steps"`
	Status string `json:"status"`
}

func registerMacroSave(srv *mcp.Server, deps Dependencies, store *macroStore) {
	Register(srv, deps, &mcp.Tool{
		Name:        "macro_save",
		Title:       "Save Reusable Workflow Macro",
		Description: "Save a verified multi-step tool sequence as a named shortcut ('muscle memory') that can be replayed in one call via macro_run. String arguments may include {{param}} placeholders filled at runtime via macro_run(params={...}).",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: BoolPtr(false),
			IdempotentHint:  true,
			OpenWorldHint:   BoolPtr(false),
		},
	}, func(_ context.Context, in macroSaveInput) (macroSaveOutput, error) {
		name := strings.TrimSpace(in.Name)
		if !macroNameRx.MatchString(name) {
			return macroSaveOutput{}, fmt.Errorf("invalid macro name %q (use 1-64 letters, digits, spaces, _, -, or .)", in.Name)
		}
		if len(in.Calls) == 0 {
			return macroSaveOutput{}, errors.New("calls list must not be empty")
		}
		if len(in.Calls) > maxBatchCalls {
			return macroSaveOutput{}, fmt.Errorf("macro exceeds maximum of %d steps", maxBatchCalls)
		}
		for i, c := range in.Calls {
			tn := strings.ToLower(strings.TrimSpace(c.Tool))
			if tn == "" {
				return macroSaveOutput{}, fmt.Errorf("step %d: tool name is required", i+1)
			}
			switch tn {
			case "batch", "batch_read", "macro_run", "macro_save", "macro_delete":
				return macroSaveOutput{}, fmt.Errorf("step %d: tool %q cannot be nested inside a macro", i+1, tn)
			}
		}

		store.mu.Lock()
		defer store.mu.Unlock()
		all, err := store.loadLocked()
		if err != nil {
			return macroSaveOutput{}, err
		}
		key := normalizeMacroKey(name)
		now := time.Now().UTC()
		created := now
		runCount := 0
		var lastRun *time.Time
		if existing, ok := all[key]; ok {
			created = existing.CreatedAt
			runCount = existing.RunCount
			lastRun = existing.LastRunAt
		}
		all[key] = SavedMacro{
			Name:        name,
			Description: strings.TrimSpace(in.Description),
			StopOnError: in.StopOnError,
			Calls:       in.Calls,
			CreatedAt:   created,
			UpdatedAt:   now,
			LastRunAt:   lastRun,
			RunCount:    runCount,
		}
		if err := store.saveLocked(all); err != nil {
			return macroSaveOutput{}, err
		}
		return macroSaveOutput{Name: name, Steps: len(in.Calls), Status: "saved"}, nil
	})
}

type macroSummary struct {
	Name        string     `json:"name"`
	Description string     `json:"description,omitempty"`
	Steps       int        `json:"steps"`
	RunCount    int        `json:"run_count"`
	LastRunAt   *time.Time `json:"last_run_at,omitempty"`
}

type macroListInput struct{}

type macroListOutput struct {
	Count  int            `json:"count"`
	Macros []macroSummary `json:"macros"`
}

func registerMacroList(srv *mcp.Server, deps Dependencies, store *macroStore) {
	Register(srv, deps, &mcp.Tool{
		Name:        "macro_list",
		Title:       "List Saved Macros",
		Description: "List all saved reusable PC control macros with their descriptions, step counts, and run counts.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: BoolPtr(false),
		},
	}, func(_ context.Context, _ macroListInput) (macroListOutput, error) {
		store.mu.Lock()
		all, err := store.loadLocked()
		store.mu.Unlock()
		if err != nil {
			return macroListOutput{}, err
		}
		out := make([]macroSummary, 0, len(all))
		for _, m := range all {
			out = append(out, macroSummary{
				Name:        m.Name,
				Description: m.Description,
				Steps:       len(m.Calls),
				RunCount:    m.RunCount,
				LastRunAt:   m.LastRunAt,
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return macroListOutput{Count: len(out), Macros: out}, nil
	})
}

type macroRunInput struct {
	Name   string            `json:"name" jsonschema:"Name of the saved macro to execute"`
	Params map[string]string `json:"params,omitempty" jsonschema:"Optional key-value substitutions for {{key}} placeholders in macro string arguments"`
}

func registerMacroRun(srv *mcp.Server, deps Dependencies, store *macroStore) {
	RegisterRaw(srv, deps, &mcp.Tool{
		Name:        "macro_run",
		Title:       "Run Saved Macro",
		Description: "Replay a saved workflow macro by name in one fast call, with optional {{param}} substitutions. Every step is validated against the active policy, rate limit, and kill-switch.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: BoolPtr(true),
			OpenWorldHint:   BoolPtr(true),
		},
	}, func(ctx context.Context, in macroRunInput) (*mcp.CallToolResult, error) {
		key := normalizeMacroKey(in.Name)
		if key == "" {
			return nil, errors.New("macro name is required")
		}
		store.mu.Lock()
		all, err := store.loadLocked()
		if err != nil {
			store.mu.Unlock()
			return nil, err
		}
		macro, ok := all[key]
		store.mu.Unlock()
		if !ok {
			return nil, fmt.Errorf("macro %q not found; use macro_list to see saved macros", in.Name)
		}
		if len(macro.Calls) == 0 {
			return nil, fmt.Errorf("macro %q has no steps", macro.Name)
		}
		if len(macro.Calls) > maxBatchCalls {
			return nil, fmt.Errorf("macro %q exceeds maximum of %d steps", macro.Name, maxBatchCalls)
		}
		for i, c := range macro.Calls {
			tn := strings.ToLower(strings.TrimSpace(c.Tool))
			if tn == "" {
				return nil, fmt.Errorf("macro %q step %d: tool name is required", macro.Name, i+1)
			}
			switch tn {
			case "batch", "batch_read", "macro_run", "macro_save", "macro_delete":
				return nil, fmt.Errorf("macro %q step %d: tool %q cannot be nested inside a macro", macro.Name, i+1, tn)
			}
		}

		// Substitute {{param}} placeholders into a deep copy of the call arguments.
		calls := make([]batchCallInput, len(macro.Calls))
		for i, c := range macro.Calls {
			calls[i] = batchCallInput{
				Tool: c.Tool,
				Args: substituteMacroArgs(c.Args, in.Params),
			}
		}

		res, err := runBatch(ctx, deps.Registry, batchInput{
			Calls:       calls,
			StopOnError: macro.StopOnError,
		}, false)
		if err != nil {
			return nil, err
		}

		// Update run stats.
		store.mu.Lock()
		if fresh, loadErr := store.loadLocked(); loadErr == nil {
			if cur, exists := fresh[key]; exists {
				now := time.Now().UTC()
				cur.LastRunAt = &now
				cur.RunCount++
				fresh[key] = cur
				_ = store.saveLocked(fresh)
			}
		}
		store.mu.Unlock()

		return res, nil
	})
}

func substituteMacroArgs(args map[string]any, params map[string]string) map[string]any {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		out[k] = substituteMacroVal(v, params)
	}
	return out
}

func substituteMacroVal(v any, params map[string]string) any {
	if len(params) == 0 {
		return v
	}
	switch tv := v.(type) {
	case string:
		res := tv
		for pk, pv := range params {
			res = strings.ReplaceAll(res, "{{"+pk+"}}", pv)
		}
		return res
	case map[string]any:
		return substituteMacroArgs(tv, params)
	case []any:
		cp := make([]any, len(tv))
		for i, item := range tv {
			cp[i] = substituteMacroVal(item, params)
		}
		return cp
	default:
		return v
	}
}

type macroDeleteInput struct {
	Name string `json:"name" jsonschema:"Name of the saved macro to delete"`
}

type macroDeleteOutput struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

func registerMacroDelete(srv *mcp.Server, deps Dependencies, store *macroStore) {
	Register(srv, deps, &mcp.Tool{
		Name:        "macro_delete",
		Title:       "Delete Saved Macro",
		Description: "Delete a saved workflow macro by name.",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: BoolPtr(true),
			OpenWorldHint:   BoolPtr(false),
		},
	}, func(_ context.Context, in macroDeleteInput) (macroDeleteOutput, error) {
		key := normalizeMacroKey(in.Name)
		if key == "" {
			return macroDeleteOutput{}, errors.New("macro name is required")
		}
		store.mu.Lock()
		defer store.mu.Unlock()
		all, err := store.loadLocked()
		if err != nil {
			return macroDeleteOutput{}, err
		}
		if _, ok := all[key]; !ok {
			return macroDeleteOutput{}, fmt.Errorf("macro %q not found", in.Name)
		}
		delete(all, key)
		if err := store.saveLocked(all); err != nil {
			return macroDeleteOutput{}, err
		}
		return macroDeleteOutput{Name: in.Name, Status: "deleted"}, nil
	})
}
