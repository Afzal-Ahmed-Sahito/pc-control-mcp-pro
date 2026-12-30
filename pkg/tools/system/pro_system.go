package system

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

func registerProSystemTools(srv *mcp.Server, deps tools.Dependencies) {
	registerAudioMixer(srv, deps)
	registerSystemMonitor(srv, deps)
	registerFileSearchFast(srv, deps)
	registerRegistryRead(srv, deps)
	registerClipboardHistory(srv, deps)
}

// --- In-memory Clipboard History Ring (last 15 unique entries) ---

type clipboardHistoryEntry struct {
	Index     int       `json:"index"`
	Preview   string    `json:"preview"`
	Length    int       `json:"length"`
	Timestamp time.Time `json:"timestamp"`
	full      string
}

var clipHistory = struct {
	mu      sync.Mutex
	entries []clipboardHistoryEntry
}{}

func recordClipboardHistory(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	const maxEntries = 15
	clipHistory.mu.Lock()
	defer clipHistory.mu.Unlock()
	// Deduplicate if identical to most recent entry.
	if len(clipHistory.entries) > 0 && clipHistory.entries[0].full == text {
		return
	}
	prev := text
	if len(prev) > 160 {
		prev = prev[:160] + "..."
	}
	entry := clipboardHistoryEntry{
		Preview:   prev,
		Length:    len(text),
		Timestamp: time.Now().UTC(),
		full:      text,
	}
	clipHistory.entries = append([]clipboardHistoryEntry{entry}, clipHistory.entries...)
	if len(clipHistory.entries) > maxEntries {
		clipHistory.entries = clipHistory.entries[:maxEntries]
	}
}

type clipboardHistoryInput struct {
	RestoreIndex *int `json:"restore_index,omitempty" jsonschema:"Optional 1-based history index to restore back onto the active clipboard"`
}

type clipboardHistoryOutput struct {
	Count    int                     `json:"count"`
	Restored bool                    `json:"restored,omitempty"`
	Entries  []clipboardHistoryEntry `json:"entries"`
}

func registerClipboardHistory(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "clipboard_history",
		Title:       "List or Restore Clipboard History",
		Description: "Inspect the in-memory ring of the last 15 text items seen or written by clipboard_get/clipboard_set, or restore a previous item back onto the active clipboard via restore_index (1-based).",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(false),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in clipboardHistoryInput) (clipboardHistoryOutput, error) {
		clipHistory.mu.Lock()
		snap := make([]clipboardHistoryEntry, len(clipHistory.entries))
		for i, e := range clipHistory.entries {
			e.Index = i + 1
			snap[i] = e
		}
		clipHistory.mu.Unlock()

		restored := false
		if in.RestoreIndex != nil {
			idx := *in.RestoreIndex
			if idx < 1 || idx > len(snap) {
				return clipboardHistoryOutput{}, fmt.Errorf("restore_index %d out of range (have %d history entries)", idx, len(snap))
			}
			if err := deps.Platform.ClipboardSet(ctx, snap[idx-1].full); err != nil {
				return clipboardHistoryOutput{}, err
			}
			restored = true
		}
		return clipboardHistoryOutput{
			Count:    len(snap),
			Restored: restored,
			Entries:  snap,
		}, nil
	})
}

// --- Audio Mixer ---

type audioMixerInput struct {
	Action  string `json:"action,omitempty" jsonschema:"Action: list (default), set_volume (master or per-app 0-100), mute, unmute, or toggle_mute"`
	Process string `json:"process,omitempty" jsonschema:"Optional app/process substring (e.g. chrome, spotify, discord) to control just that app; omit to control system master audio"`
	PID     uint32 `json:"pid,omitempty" jsonschema:"Optional exact process ID to control"`
	Volume  *int   `json:"volume,omitempty" jsonschema:"Volume percentage 0-100 for system master or targeted app (required when action=set_volume)"`
}

func registerAudioMixer(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "audio_mixer",
		Title:       "Per-App Volume Mixer & Master Audio",
		Description: "Inspect master volume and every app currently using audio (with PID, volume %, muted state, and active/inactive state), set exact master OR per-app volume (0-100%), or mute/unmute/toggle system audio or any individual application (e.g. set Chrome to 30% or mute Discord).",
		InputSchema: tools.InputSchemaWithEnums[audioMixerInput](map[string][]any{
			"action": {"list", "set_volume", "mute", "unmute", "toggle_mute"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:    false,
			DestructiveHint: tools.BoolPtr(false),
			OpenWorldHint:   tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in audioMixerInput) (*platform.AudioMixerState, error) {
		act := strings.ToLower(strings.TrimSpace(in.Action))
		if act == "" {
			act = "list"
		}
		vol := 0
		if act == "set_volume" {
			if in.Volume == nil {
				return nil, errors.New("volume (0-100) is required when action is set_volume")
			}
			vol = *in.Volume
		}
		return deps.Platform.AudioMixer(ctx, platform.AudioMixerRequest{
			Action:  act,
			Process: in.Process,
			PID:     in.PID,
			Volume:  vol,
		})
	})
}

// --- Hardware & Ports Monitor ---

type systemMonitorInput struct {
	PortFilter    int    `json:"port_filter,omitempty" jsonschema:"Optional TCP port number to check (e.g. 3000, 8080) to see which process is listening on it"`
	ProcessFilter string `json:"process_filter,omitempty" jsonschema:"Optional process name substring filter for listening ports (e.g. node, python)"`
}

func registerSystemMonitor(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "system_monitor",
		Title:       "Live Hardware, Battery, Wi-Fi & Listening Ports",
		Description: "Return live CPU utilization %, RAM usage %, laptop battery charge & status, active Wi-Fi SSID/signal strength, and listening TCP ports with owning PID and process name (great for checking 'what is using port 3000?' or 'why is my laptop slow?').",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in systemMonitorInput) (*platform.SystemMonitorReport, error) {
		return deps.Platform.SystemMonitor(ctx, in.PortFilter, in.ProcessFilter)
	})
}

// --- Instant Windows Search Index File Finder ---

type fileSearchFastInput struct {
	Query string `json:"query" jsonschema:"Filename substring to search across Windows Search Index (e.g. invoice, resume.pdf, config)"`
	Scope string `json:"scope,omitempty" jsonschema:"Optional directory path to restrict the search scope (e.g. C:\\Users\\Hp\\Documents)"`
	Limit int    `json:"limit,omitempty" jsonschema:"Maximum matches to return (default 50, max 200)"`
}

type fileSearchFastOutput struct {
	Count   int                      `json:"count"`
	Matches []platform.FastFileMatch `json:"matches"`
}

func registerFileSearchFast(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "file_search_fast",
		Title:       "Instant Windows Search Index File Lookup",
		Description: "Query the built-in Windows Search Index to find files by name across indexed drives in milliseconds (much faster than recursive fs_search across large directories).",
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in fileSearchFastInput) (fileSearchFastOutput, error) {
		if scope := strings.TrimSpace(in.Scope); scope != "" && deps.Policy != nil {
			if err := deps.Policy.CheckPath(scope, false); err != nil {
				return fileSearchFastOutput{}, err
			}
		}
		matches, err := deps.Platform.FastFileSearch(ctx, in.Query, in.Scope, in.Limit)
		if err != nil {
			return fileSearchFastOutput{}, err
		}
		filtered := make([]platform.FastFileMatch, 0, len(matches))
		for _, m := range matches {
			if deps.Policy != nil && deps.Policy.CheckPath(m.Path, false) != nil {
				continue
			}
			filtered = append(filtered, m)
		}
		return fileSearchFastOutput{Count: len(filtered), Matches: filtered}, nil
	})
}

// --- Safe Read-Only Windows Registry Reader ---

type registryReadInput struct {
	Hive      string `json:"hive" jsonschema:"Registry hive: HKCU, HKLM, HKCR, HKU, or HKCC"`
	SubKey    string `json:"sub_key" jsonschema:"Registry key path (e.g. Software\\Microsoft\\Windows\\CurrentVersion\\Run)"`
	ValueName string `json:"value_name,omitempty" jsonschema:"Optional specific value name to read (omit to list all values and subkeys)"`
}

func registerRegistryRead(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "registry_read",
		Title:       "Read Windows Registry Key (Read-Only)",
		Description: "Safely read Windows Registry values and subkeys (read-only) for checking startup programs, OS theme/settings, file associations, or installed software metadata.",
		InputSchema: tools.InputSchemaWithEnums[registryReadInput](map[string][]any{
			"hive": {"HKCU", "HKLM", "HKCR", "HKU", "HKCC"},
		}),
		Annotations: &mcp.ToolAnnotations{
			ReadOnlyHint:  true,
			OpenWorldHint: tools.BoolPtr(false),
		},
	}, func(ctx context.Context, in registryReadInput) (*platform.RegistryReadResult, error) {
		return deps.Platform.ReadRegistry(ctx, in.Hive, in.SubKey, in.ValueName)
	})
}
