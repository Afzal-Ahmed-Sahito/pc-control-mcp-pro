# PC Control MCP Pro (`pc-control-mcp-pro`)

**Supercharged single-binary pure-Go Windows & Linux/X11 Computer-Use MCP Server.**

Built on top of [`Waddah0-0/gemini-pc-mcp`](https://github.com/Waddah0-0/gemini-pc-mcp) (MIT), **`pc-control-mcp-pro`** combines a blazing-fast pure-Go Win32/COM core with modern computer-use breakthroughs that previously required multiple separate Python/C# servers:

- **Set-of-Mark (SoM) Visual Grounding (`screen_capture(annotate=true)`)** — Overlays crisp numbered tags (`[1]`, `[2]`, …) color-coded by role (`uia`, `ocr`, or `hybrid` mode) directly onto screenshots and stores the mark map so the agent can click or invoke controls via `ui_click(mark_id=14)` or `gui_batch` `mark_click` with near-zero misclicks.
- **Zero-Dependency Native Windows WinRT OCR (`Windows.Media.Ocr`)** — Built into Windows 10/11 (no Tesseract install needed), warm persistent worker (~30–80 ms), returns full text **plus exact word-level physical bounding boxes**, powering `ocr_click`, `ocr_wait`, and `ocr`/`hybrid` Set-of-Mark grounding (falls back to Tesseract on Linux).
- **True Native UIA Pattern Invocation (`ui_action`) + Rich State + 600ms Snapshot Cache** — Directly executes `Invoke`, `ValuePattern.SetValue`, `Toggle`, `SelectionItem.Select`, `ExpandCollapse`, `ScrollIntoView`, and `SetFocus` via pure-Go COM without fighting the mouse cursor or keyboard layout. `ui_inspect` now also exposes `value`, `toggle_state`, `is_selected`, `focused`, `class_name`, `help_text`, `patterns`, `point_x/point_y` element-at-point, and `focused_only` mode.
- **GPU-Safe DXGI 1.2 Desktop Duplication (`prefer_dxgi=true`) + Frame-Diff Skipping** — Hardware-accelerated monitor capture for DirectX/Electron/GPU windows with seamless GDI fallback, plus <0.1 ms luma fingerprinting (`frame_hash`) enabling `skip_if_unchanged=true` to skip redundant screenshot tokens.
- **Event-Driven Smart Waiting (`wait_for`)** — Replaces brittle `sleep` guesses with `ui_element` (appear/disappear), `window` (open/close), `ocr_text` (appear/disappear), `screen_change`, and `screen_settle` (waits until animations/loads settle).
- **Rich Image & File Clipboard (`clipboard_image_get`, `clipboard_image_set`, `clipboard_files_get`)** — Pure-Go Win32 `CF_DIB` / `CF_DIBV5` / `CF_HDROP` support to read screenshots from clipboard, paste local PNG/JPEG files directly into Paint/WhatsApp/Discord/PowerPoint, or read copied Explorer file paths.
- **Window Snapping & Always-on-Top (`window_manage`)** — `snap_left`, `snap_right`, `snap_top_left`, `snap_top_right`, `snap_bottom_left`, `snap_bottom_right`, `center` (taskbar-aware work area), `topmost`, `untopmost`, and `move_to_display`.
- **Advanced Input & Cursor/Caret Inspection** — Horizontal scroll (`hscroll`), modifier-mouse combos (`modifiers: ["ctrl"]`), smooth multi-waypoint polyline drags (`drag_path`), per-call `smooth` override, and `cursor_info` (cursor + active text caret rectangle).
- **Human Auto-Yield (`--auto-yield` / `ui.human_auto_yield: true`) + Esc Brake** — Immediately yields control if you physically move the mouse (>45 px) or press `Esc` while the AI is acting.

---

## Tool Inventory (37 Tools + 3 Resources)

| Category | Tools |
|---|---|
| **Vision & Grounding** | `screen_info`, `screen_capture` (`annotate`, `ocr`, `prefer_dxgi`, `skip_if_unchanged`), `cursor_info` |
| **UI Automation** | `ui_inspect` (rich state, `point_x/y`, `focused_only`, cache), `ui_click` (`mark_id` / `name` / `method=pattern`), `ui_action` (`invoke`, `set_value`, `toggle`, `select`, `expand`, `collapse`, `focus`, `scroll_into_view`) |
| **OCR & Smart Waits** | `ocr_click` (single/multi-word WinRT OCR click), `wait_for` (`ui_element`, `window`, `ocr_text`, `screen_change`, `screen_settle`) |
| **Mouse, Keyboard & Batch** | `mouse_action` (`hscroll`, `drag_path`, `modifiers`, `smooth`), `keyboard_action`, `gui_batch` (`mark_click`, `ui_action`, `ocr_click`, `ocr_wait`, `hscroll`, `drag_path`, `annotate`), `batch_read`, `batch` |
| **Windows & Apps** | `window_list`, `window_manage` (snap halves/quadrants, `center`, `topmost`, `move_to_display`), `app_launch` |
| **Rich Clipboard** | `clipboard_get`, `clipboard_set`, `clipboard_image_get`, `clipboard_image_set`, `clipboard_files_get` |
| **Shell, Files & System** | `shell_exec`, `shell_session_start/send/close`, `process_list`, `process_kill`, `fs_read/write/edit/list/search/manage`, `system_info`, `notify`, `media_control`, `system_power` |

Resources: `host://system/summary`, `host://windows/open`, `host://clipboard/text`.

---

## Build from Source

Requires Go 1.27+ (pure Go, `CGO_ENABLED=0` compatible):

```powershell
git clone https://github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro.git
cd pc-control-mcp-pro
go build -ldflags="-s -w" -o bin\pc-control-mcp-pro.exe .\cmd\gemini-pc-mcp
go test ./...
```

## Quick Start (Local Stdio MCP Client)

```json
{
  "mcpServers": {
    "pc-control": {
      "command": "D:\\Download\\pc-control-mcp-pro\\bin\\pc-control-mcp-pro.exe",
      "args": ["start", "--transport", "stdio", "--no-smooth-mouse", "--auto-yield"]
    }
  }
}
```

## Quick Start (Remote / Mobile Gemini App)

```powershell
.\bin\pc-control-mcp-pro.exe start --tunnel tailscale --tray --auto-yield
```

## License & Credits

MIT ([LICENSE](LICENSE)). Forked from and built on [`Waddah0-0/gemini-pc-mcp`](https://github.com/Waddah0-0/gemini-pc-mcp).
