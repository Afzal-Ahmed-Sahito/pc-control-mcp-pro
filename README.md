# PC Control MCP Pro (`pc-control-mcp-pro`)

**Supercharged single-binary pure-Go Windows & Linux/X11 Computer-Use MCP Server.**

Built on top of [`Waddah0-0/gemini-pc-mcp`](https://github.com/Waddah0-0/gemini-pc-mcp) (MIT), **`pc-control-mcp-pro` v2.0.0** combines a blazing-fast pure-Go Win32/COM core with **54 tools + 3 resources** covering every speed, grounding, and background-automation breakthrough:

- **One-Call Parallel Vision (`desktop_snapshot`)** — Gathers open windows, active window, Set-of-Mark annotated screenshot, interactive controls, focused element, cursor/caret, and optional clipboard preview **in parallel in a single call**, cutting agent turns by 2×–3×.
- **250× Faster Instant Paste (`paste_text`)** — Pastes multi-line text, code, or emoji via `Ctrl+V` in ~40 ms while automatically saving and restoring your previous clipboard.
- **Zero-OCR Exact Window Text Reading (`ui_read_text`)** — Extracts 100% exact text (code, chats, terminals, dialogs, or highlighted selection) directly from Windows UI Automation `TextPattern` in <15 ms with zero screenshots and zero OCR typos.
- **True Background Window Control (`window_send`)** — Sends clicks, scrolling, key presses, and Unicode text directly to background Win32 windows **without stealing focus or moving your mouse**.
- **Self-Healing Smart Clicking (`near_text`, Fuzzy Match, `scroll_to_find`)** — Disambiguates duplicate buttons by nearby anchor labels (*"Delete near Drafts"*), tolerates minor label typos, and automatically scrolls off-screen controls into view.
- **Set-of-Mark (SoM) Visual Grounding (`screen_capture(annotate=true)`)** — Overlays crisp numbered tags (`[1]`, `[2]`, …) color-coded by role (`uia`, `ocr`, or `hybrid` mode) directly onto screenshots and stores the mark map so the agent can click or invoke controls via `ui_click(mark_id=14)` or `gui_batch` `mark_click` with near-zero misclicks.
- **Zero-Dependency Native Windows WinRT OCR (`Windows.Media.Ocr`)** — Built into Windows 10/11 (no Tesseract install needed), warm persistent worker (~30–80 ms), returns full text **plus exact word-level physical bounding boxes**, powering `ocr_click`, `ocr_wait`, and `ocr`/`hybrid` Set-of-Mark grounding (falls back to Tesseract on Linux).
- **True Native UIA Pattern Invocation (`ui_action`) + Rich State + 600ms Snapshot Cache** — Directly executes `Invoke`, `ValuePattern.SetValue`, `Toggle`, `SelectionItem.Select`, `ExpandCollapse`, `ScrollIntoView`, and `SetFocus` via pure-Go COM without fighting the mouse cursor or keyboard layout. `ui_inspect` now also exposes `value`, `toggle_state`, `is_selected`, `focused`, `class_name`, `help_text`, `patterns`, `point_x/point_y` element-at-point, and `focused_only` mode.
- **GPU-Safe DXGI 1.2 Desktop Duplication (`prefer_dxgi=true`) + Diff-Only Smart Screenshots** — Hardware-accelerated monitor capture for DirectX/Electron/GPU windows with seamless GDI fallback, <0.1 ms luma fingerprinting (`skip_if_unchanged=true`), AND **`diff_only=true`** which automatically crops follow-up screenshots to **only the area that changed**!
- **Find & Click Unlabeled Icons (`image_click`)** — Pure-Go two-stage coarse-to-fine template matcher locates and clicks any icon or graphic (Blender tools, game buttons, custom toolbars) from a reference PNG/JPEG.
- **Per-App Volume Mixer (`audio_mixer`) & Live Hardware/Ports Monitor (`system_monitor`)** — Pure-Go Windows Core Audio COM lists all apps playing sound, mutes/unmutes individual apps (e.g. mute only Chrome or Discord), and sets exact master volume (0–100%). `system_monitor` reports live CPU %, RAM %, battery status, Wi-Fi SSID/signal, and listening TCP ports with owning process names.
- **Saved Workflow Macros / "Muscle Memory" (`macro_save`, `macro_run`, `macro_list`, `macro_delete`)** — Save any verified multi-step workflow (with optional `{{param}}` variables) and replay it in a single call.
- **Window Snapping, Opacity & Virtual Desktops (`window_manage`, `desktop_manage`)** — `snap_left/right/corners`, `center`, `topmost`, `set_opacity` (`0.1`–`1.0`), `click_through`, `move_to_display`, plus Windows Virtual Desktop switching and window desktop detection.
- **Always-On Esc Panic Brake & Human Auto-Yield (`--auto-yield`)** — Physical `Esc` emergency stop works even when `--no-overlay` is enabled, and moving your mouse (>45 px) automatically yields AI control back to you.
- **Companion Pro Skill ([skills/pc-control/SKILL.md](skills/pc-control/SKILL.md))** — Drop-in playbook teaching Gemini / Antigravity / Claude to use Set-of-Mark, `ui_action`, `ocr_click`, `image_click`, `wait_for`, and `diff_only` automatically.
- **Event-Driven Smart Waiting (`wait_for`)** — Replaces brittle `sleep` guesses with `ui_element` (appear/disappear), `window` (open/close), `ocr_text` (appear/disappear), `screen_change`, and `screen_settle` (waits until animations/loads settle).
- **Rich Image & File Clipboard (`clipboard_image_get`, `clipboard_image_set`, `clipboard_files_get`)** — Pure-Go Win32 `CF_DIB` / `CF_DIBV5` / `CF_HDROP` support to read screenshots from clipboard, paste local PNG/JPEG files directly into Paint/WhatsApp/Discord/PowerPoint, or read copied Explorer file paths.
- **Window Snapping & Always-on-Top (`window_manage`)** — `snap_left`, `snap_right`, `snap_top_left`, `snap_top_right`, `snap_bottom_left`, `snap_bottom_right`, `center` (taskbar-aware work area), `topmost`, `untopmost`, and `move_to_display`.
- **Advanced Input & Cursor/Caret Inspection** — Horizontal scroll (`hscroll`), modifier-mouse combos (`modifiers: ["ctrl"]`), smooth multi-waypoint polyline drags (`drag_path`), per-call `smooth` override, and `cursor_info` (cursor + active text caret rectangle).
- **Human Auto-Yield (`--auto-yield` / `ui.human_auto_yield: true`) + Esc Brake** — Immediately yields control if you physically move the mouse (>45 px) or press `Esc` while the AI is acting.

---

## Tool Inventory (54 Tools + 3 Resources)

| Category | Tools |
|---|---|
| **Vision & Grounding** | `desktop_snapshot` (1-call parallel vision), `screen_info`, `screen_capture` (`annotate`, `ocr`, `prefer_dxgi`, `skip_if_unchanged`, `diff_only`), `cursor_info`, `pixel_inspect`, `image_click` |
| **UI Automation** | `ui_inspect` (rich state, `point_x/y`, `focused_only`, cache), `ui_click` (`mark_id`, `near_text`, fuzzy, `scroll_to_find`, `method=pattern`), `ui_action` (`invoke`, `set_value`, `toggle`, `select`, `expand`, `collapse`, `focus`, `scroll_into_view`), `ui_read_text` (exact zero-OCR text + selection) |
| **OCR & Smart Waits** | `ocr_click` (single/multi-word WinRT OCR click), `wait_for` (`ui_element`, `window`, `ocr_text`, `screen_change`, `screen_settle`) |
| **Mouse, Keyboard & Batch** | `paste_text` (~40ms clipboard-preserving paste), `mouse_action` (`hscroll`, `drag_path`, `modifiers`, `smooth`), `keyboard_action`, `gui_batch` v2 (`paste_text`, `wait_window`, `wait_settle`, `window_focus`, `image_click`, `mark_click`, `ui_action`, `ocr_click`), `batch_read`, `batch` |
| **Saved Macros** | `macro_save`, `macro_list`, `macro_run` (with `{{param}}` substitution), `macro_delete` |
| **Windows, Apps & Desktops** | `window_list`, `window_manage` (snap halves/quadrants, `center`, `topmost`, `set_opacity`, `click_through`, `move_to_display`), `window_send` (background focus-free input), `desktop_manage`, `app_list` (desktop + Store AppIDs), `app_launch` |
| **Rich Clipboard** | `clipboard_get`, `clipboard_set`, `clipboard_image_get`, `clipboard_image_set`, `clipboard_files_get`, `clipboard_history` |
| **Audio, Monitor, Index & Registry** | `audio_mixer` (master + per-app mute/sessions), `system_monitor` (CPU, RAM, battery, Wi-Fi, listening ports), `file_search_fast` (Windows Search Index), `registry_read`, `system_info`, `notify`, `media_control`, `system_power` |
| **Shell & Files** | `shell_exec`, `shell_session_start/send/close`, `process_list`, `process_kill`, `fs_read/write/edit/list/search/manage` |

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
