# PC Control MCP Pro (`pc-control-mcp-pro`)

**Single-binary Go Computer-Use MCP Server for Windows (full feature set) and Linux/X11 (core desktop, shell, files, Set-of-Mark, and Tesseract OCR).**

Built on top of [`Waddah0-0/gemini-pc-mcp`](https://github.com/Waddah0-0/gemini-pc-mcp) (MIT), **`pc-control-mcp-pro` v2.1.0** packs **54 tools + 3 resources** into a single `CGO_ENABLED=0` Go binary with zero Python, Node, or Docker dependencies:

- **One-Call Parallel Vision (`desktop_snapshot`)** — Gathers open windows, active window, Set-of-Mark annotated screenshot, interactive controls, focused element, cursor/caret (Windows), and optional clipboard preview **in parallel in a single call**, cutting agent turns by 2×–3×.
- **Instant Clipboard-Preserving Paste (`paste_text`)** — Pastes multi-line text, code, or emoji via `Ctrl+V` in ~40 ms while automatically saving and restoring your previous clipboard.
- **Zero-OCR Exact Window Text Reading (`ui_read_text`, Windows)** — Extracts full, untruncated text (code, chats, terminals, WinForms/Edit dialogs, or highlighted selection) directly via Windows UI Automation `TextPattern` + `ValuePattern` strictly scoped to the target window.
- **Background Window Control & Occluded Capture (`window_send`, `screen_capture(window_handle=...)`, Windows)** — Sends clicks (`coord_space="screen"` or `"client"`), scrolling, key presses, and Unicode text directly to background Win32 windows without stealing focus or moving your cursor, and captures window contents via `PrintWindow` even when covered by other windows.
- **Self-Healing Smart Clicking (`near_text`, Fuzzy Match, `scroll_to_find`) + `gui_batch` Assertions (`assert_ui`, `assert_ocr`)** — Disambiguates duplicate buttons by nearby anchor labels (*"Delete near Drafts"*), tolerates minor label typos, hit-tests clipped/offscreen buttons via `ElementFromPoint` + `ScrollIntoView` + smart container scrolling, and verifies mid-batch UI/OCR state before clicking the next step.
- **Set-of-Mark (SoM) Visual Grounding (`screen_capture(annotate=true)`)** — Overlays numbered tags (`[1]`, `[2]`, …) color-coded by role (`uia`, `ocr`, or `hybrid` mode) directly onto screenshots so agents click or invoke controls via `mark_id` with near-zero misclicks.
- **Zero-Install Windows WinRT OCR + Linux Tesseract TSV OCR (`ocr_click`, `wait_for(ocr_text)`)** — On Windows 10/11, runs built-in `Windows.Media.Ocr` through a persistent hidden Windows PowerShell 5.1 WinRT worker (zero extra installs, ~30–80 ms warm) returning full text and word-level physical bounding boxes. On Linux/X11, uses `tesseract --psm 3 tsv` when installed so `screen_capture(ocr=true)`, `ocr_click`, `wait_for(ocr_text)`, and `ocr`/`hybrid` Set-of-Mark all work cross-platform.
- **Native UIA Control Patterns (`ui_action`, Windows) + Rich State + 600 ms Cache** — Directly invokes `Invoke`, `ValuePattern.SetValue`, `Toggle`, `SelectionItem.Select`, `ExpandCollapse`, `ScrollIntoView`, and `SetFocus` via Go COM without fighting the cursor or keyboard layout. `ui_inspect` exposes `value`, `toggle_state`, `is_selected`, `focused`, `class_name`, `help_text`, `patterns`, `point_x`/`point_y`, and `focused_only`.
- **GPU-Safe DXGI 1.2 Desktop Duplication (`prefer_dxgi=true`, Windows) + Diff-Only Smart Screenshots** — Hardware-accelerated monitor capture for DirectX/Electron/GPU windows with seamless GDI fallback, <0.1 ms luma fingerprinting (`skip_if_unchanged=true`), and **`diff_only=true`** cropping to only the changed area.
- **Find & Click Unlabeled Icons (`image_click`)** — Pure-Go two-stage coarse-to-fine template matcher (with 10 MB / 4096×4096 input guards) locates and clicks unlabeled icons from a reference PNG/JPEG.
- **Per-App Volume Mixer (`audio_mixer`, Windows) & Hardware/Ports Monitor (`system_monitor`, Windows)** — Lists audio sessions, sets exact master **and per-app** volume (0–100%), mutes/unmutes individual apps, and reports live CPU %, RAM %, battery, Wi-Fi SSID/signal, and listening TCP ports.
- **Saved Workflow Macros (`macro_save`, `macro_run`, `macro_list`, `macro_delete`)** — Saves verified multi-step workflows with `{{param}}` variables and replays them in one call (nesting/recursion is blocked at both save time and runtime).
- **Window Snapping, Opacity & Virtual Desktops (`window_manage`, `desktop_manage`)** — `snap_left/right/corners`, `center`, `topmost`, `move_to_display` (plus Windows `set_opacity`, `click_through`, and Virtual Desktop management).
- **Event-Driven Smart Waiting (`wait_for`)** — Waits for `ui_element`, `window`, `ocr_text`, `screen_change`, or `screen_settle` instead of hardcoded sleeps.
- **Rich Clipboard & History (`clipboard_image_get/set`, `clipboard_files_get`, `clipboard_history`)** — Reads/writes Windows `CF_DIB`/`CF_DIBV5` images (with 20 MB / 8192×8192 guards), reads Explorer `CF_HDROP` file lists, and keeps a 15-item clipboard history ring.
- **Physical Esc Panic Brake & Human Auto-Yield** — On Windows, pressing physical `Esc` cancels any running tool call immediately — even with `--no-overlay`, listening for the entire duration of every active tool call plus a 10 s post-activity window. Human Auto-Yield (`human_auto_yield: true` by default) pauses AI input automatically if you move your physical mouse >45 px.
- **Companion Skill ([skills/pc-control/SKILL.md](skills/pc-control/SKILL.md))** — Playbook teaching Gemini / Antigravity / Claude to use Set-of-Mark, `desktop_snapshot`, `paste_text`, `ui_action`, `ocr_click`, `wait_for`, reversible deletes, and strict safety hygiene.

---

## Security & Permission Profiles

> [!IMPORTANT]
> The built-in server default profile is **`full`** (inherited from upstream for personal desktop automation), which allows unrestricted shell execution, file read/write, and GUI control. If your AI client reads untrusted web pages, emails, or documents (prompt-injection risk), **use `--profile balanced` for everyday use** and configure `policy.denied_paths` in `config.yaml` (e.g., `~/.ssh`, browser profiles, password vaults). See [docs/security.md](docs/security.md).

---

## Tool Inventory & OS Support (54 Tools + 3 Resources)

| Category | Tools | OS Support |
|---|---|---|
| **Vision & Grounding** | `desktop_snapshot`, `screen_info`, `screen_capture` (`annotate`, `ocr`, `skip_if_unchanged`, `diff_only`), `image_click` | **Windows & Linux/X11** (`prefer_dxgi` is Windows-only) |
| **Cursor & Pixel Inspection** | `cursor_info`, `pixel_inspect` | **Windows only** |
| **UI Automation** | `ui_inspect`, `ui_click` (`mark_id`, `near_text`, fuzzy, `scroll_to_find`) | **Windows (UIA) & Linux/X11 (AT-SPI)** |
| **Native UIA Patterns & Text** | `ui_action`, `ui_read_text` | **Windows only** |
| **OCR & Smart Waits** | `ocr_click`, `wait_for` (`ui_element`, `window`, `ocr_text`, `screen_change`, `screen_settle`) | **Windows (built-in WinRT) & Linux/X11 (`tesseract`)** |
| **Mouse, Keyboard & Batch** | `paste_text`, `mouse_action` (`hscroll`, `drag_path`, `modifiers`, `smooth`), `keyboard_action`, `gui_batch` v2, `batch_read`, `batch` | **Windows & Linux/X11** |
| **Saved Macros** | `macro_save`, `macro_list`, `macro_run`, `macro_delete` | **Windows & Linux/X11** |
| **Windows & Apps** | `window_list`, `window_manage`, `app_launch` | **Windows & Linux/X11** (`set_opacity`/`click_through` Windows-only) |
| **Background Input, Desktops & App Discovery** | `window_send`, `desktop_manage`, `app_list` | **Windows only** |
| **Clipboard (Text & History)** | `clipboard_get`, `clipboard_set`, `clipboard_history` | **Windows & Linux/X11 (`xclip`)** |
| **Clipboard (Images & Files)** | `clipboard_image_get`, `clipboard_image_set`, `clipboard_files_get` | **Windows only** |
| **System, Audio, Index & Registry** | `system_info`, `notify`, `media_control`, `system_power` | **Windows & Linux/X11** |
| **Windows Diagnostics & Audio Mixer** | `audio_mixer`, `system_monitor`, `file_search_fast`, `registry_read` | **Windows only** |
| **Shell & Files** | `shell_exec`, `shell_session_start/send/close`, `process_list`, `process_kill`, `fs_read/write/edit/list/search/manage` | **Windows & Linux** |

*Note: Linux GUI automation requires an active **X11** session (Wayland is unsupported). macOS (`darwin`) is currently stubbed (shell/files only). Windows-only tools cleanly return `ErrUnsupported` on Linux.*

Resources: `host://system/summary`, `host://windows/open`, `host://clipboard/text`.

---

## Build from Source

Requires Go 1.27+ (`CGO_ENABLED=0` compatible):

```powershell
git clone https://github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro.git
cd pc-control-mcp-pro
go build -ldflags="-s -w" -o bin\pc-control-mcp-pro.exe .\cmd\gemini-pc-mcp
go test ./...
```

Linux/X11:

```sh
CGO_ENABLED=0 go build -ldflags="-s -w" -o bin/pc-control-mcp-pro ./cmd/gemini-pc-mcp
```

## Quick Start (Local Stdio MCP Client)

Recommended everyday config (`--profile balanced`):

```json
{
  "mcpServers": {
    "pc-control": {
      "command": "C:\\path\\to\\pc-control-mcp-pro.exe",
      "args": ["start", "--transport", "stdio", "--profile", "balanced"]
    }
  }
}
```

Use `--profile full` when you explicitly want unrestricted shell/filesystem access. Built-in defaults already enable `human_auto_yield: true`, `hide_overlay_in_capture: true`, and instant cursor (`smooth_mouse: false`) matching [config.example.yaml](config.example.yaml).

## Quick Start (Remote / Mobile Gemini App)

```powershell
.\bin\pc-control-mcp-pro.exe start --tunnel tailscale --tray --profile balanced
```

## License & Credits

MIT ([LICENSE](LICENSE)). Forked from and built on [`Waddah0-0/gemini-pc-mcp`](https://github.com/Waddah0-0/gemini-pc-mcp) by Waddah Ali.
