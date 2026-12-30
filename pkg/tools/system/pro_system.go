package system

import (
	"context"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/platform"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
)

func registerProSystemTools(srv *mcp.Server, deps tools.Dependencies) {
	registerAudioMixer(srv, deps)
	registerSystemMonitor(srv, deps)
}

type audioMixerInput struct {
	Action  string `json:"action,omitempty" jsonschema:"Action: list (default), set_volume (master 0-100), mute, unmute, or toggle_mute"`
	Process string `json:"process,omitempty" jsonschema:"Optional app/process substring (e.g. chrome, spotify, discord) to mute/unmute just that app; omit to control system master audio"`
	PID     uint32 `json:"pid,omitempty" jsonschema:"Optional exact process ID to mute/unmute"`
	Volume  *int   `json:"volume,omitempty" jsonschema:"Master volume percentage 0-100 (required when action=set_volume)"`
}

func registerAudioMixer(srv *mcp.Server, deps tools.Dependencies) {
	tools.Register(srv, deps, &mcp.Tool{
		Name:        "audio_mixer",
		Title:       "Per-App Volume Mixer & Master Audio",
		Description: "Inspect master volume and every app currently using audio (with PID, volume %, muted state, and active/inactive state), set exact system master volume (0-100%), or mute/unmute/toggle system audio or any individual application (e.g. mute only Chrome or Discord).",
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
