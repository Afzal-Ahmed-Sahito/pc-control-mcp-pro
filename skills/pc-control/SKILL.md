---
name: pc-control-pro
description: Elite playbook for controlling Windows/Linux PCs with pc-control-mcp-pro (v2.0.0, 54 tools) — 1-call parallel desktop_snapshot, ~40ms clipboard-preserving paste_text, zero-OCR ui_read_text, background focus-free window_send, fuzzy/near_text/scroll_to_find smart clicking, Set-of-Mark grounding, native Windows WinRT OCR, icon template matching, diff-only screenshots, smart waits, app discovery, Windows Search Index lookup, pixel color inspector, registry reader, per-app audio mixer, hardware/ports monitor, clipboard history, and saved macros.
---

# PC Control Pro v2.0.0 Playbook

Follow these rules whenever using the `pc-control` MCP server (`pc-control-mcp-pro` v2.0.0) for maximum speed, zero-miss accuracy, and minimal interruption to the user:

## 1. Zero-GUI First (Fastest & Invisible)
- **Files, scripts, git, processes, ports, settings:** Use `fs_*`, `shell_exec`, `file_search_fast` (instant Windows Search Index lookup), `system_monitor` (CPU, RAM, battery, Wi-Fi, listening ports), `registry_read`, `audio_mixer`, and `app_list` (discovers desktop + Microsoft Store AppIDs so `app_launch` never guesses wrong names).
- **Reading text from any app:** Call **`ui_read_text`** instead of taking a screenshot + OCR! It extracts 100% exact, typo-free text (code, chats, emails, terminals, dialogs, or `selection_only=true`) directly via UIA `TextPattern` in <15ms.
- **Background window automation (don't steal the user's mouse!):** When clicking, scrolling, or typing into a background Win32 window, try **`window_send`** (`click`, `scroll`, `key_press`, `type_text`) or **`ui_action`** (`invoke`, `set_value`, `toggle`, `select`) before hijacking focus.

## 2. One-Call Observation & 250x Faster Input
- **Observe in 1 turn:** Start GUI tasks with **`desktop_snapshot`** instead of calling `window_list` + `screen_capture` + `ui_inspect` + `cursor_info` separately. It runs all of them in parallel and returns numbered Set-of-Mark badges (`[1]`, `[2]`, …) ready for immediate `mark_id` clicks.
- **Type long text in 40ms:** For anything longer than a few characters (messages, code, URLs, paragraphs, emojis), ALWAYS prefer **`paste_text`** (or `gui_batch` `{"type": "paste_text", ...}`) over character-by-character `type_text`! It automatically saves and restores the user's clipboard.
- **Chain everything in `gui_batch` v2:** Combine `window_focus`, `wait_window`, `mark_click`, `ui_click` (with `near_text` / `scroll_to_find`), `ui_action`, `paste_text`, `ocr_click`, `image_click`, and `wait_settle` with `capture_after=true, annotate=true` into a single roundtrip!

## 3. Self-Healing Grounding (Never Guess Blind Coordinates)
- **Normal Windows / Electron / Browser UI:** Click by `mark_id` from `desktop_snapshot` / `screen_capture(annotate=true)`, OR use `ui_click` with **`near_text`** (disambiguates duplicate buttons like *"Delete near Drafts"*), **`occurrence`**, **`scroll_to_find=true`** (auto-scrolls offscreen buttons into view), and built-in fuzzy matching.
- **Games, Blender, Canvas/OpenGL, remote desktops:**
  - Visible text → **`ocr_click(text="...")`** (built-in Windows 10/11 WinRT OCR, zero installs).
  - Unlabeled icons → **`image_click(template_path=...)`**.
  - Status dots / color checks → **`pixel_inspect(x, y)`** (exact RGB/HEX/luminance).
  - Black GPU frames → pass **`prefer_dxgi=true`**.

## 4. Save Tokens, Time & Respect User Takeover
- Use **`screen_capture(diff_only=true)`** or **`skip_if_unchanged=true`** on follow-up checks to receive only the changed region.
- Use **`wait_for`** (`ui_element`, `window`, `ocr_text`, `screen_change`, `screen_settle`) instead of hardcoded sleeps.
- Save repeated routines with **`macro_save`** (with `{{param}}` placeholders) and replay them in 1 call via **`macro_run`**.
- Use **`clipboard_image_get/set`**, **`clipboard_files_get`**, and **`clipboard_history`** (recover any overwritten clipboard item).
- If a tool returns `ErrUserCancelled` (`Esc` brake — works even with `--no-overlay`) or `ErrHumanYield` (user moved their mouse), **stop immediately** and ask the user before resuming.
