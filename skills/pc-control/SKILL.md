---
name: pc-control-pro
description: Best-practice playbook for controlling Windows/Linux PCs with pc-control-mcp-pro (v1.1.0) — Set-of-Mark visual grounding, native Windows WinRT OCR, direct UIA pattern invocation, icon template matching, diff-only screenshots, smart waits, per-app audio mixer, hardware monitor, rich clipboard, window snapping, and reusable macros.
---

# PC Control Pro Playbook

Follow these rules whenever using the `pc-control` MCP server (`pc-control-mcp-pro` v1.1.0) for maximum speed, accuracy, and minimal wasted turns:

## 1. Pick the Fastest, Most Accurate Tool First
- **Background work (files, git, scripts, processes, ports):** Stay silent and invisible — use `fs_*`, `shell_exec`, `process_list`, `system_monitor`, and `batch_read` / `batch`. Never click around in File Explorer or a terminal GUI when a shell/filesystem tool can do it directly.
- **Visual GUI navigation:** Call `screen_capture(annotate=true, annotate_mode="uia")` (or `"hybrid"` for apps with mixed UIA + canvas text) to get numbered Set-of-Mark badges (`[1]`, `[2]`, …). Then click directly by ID via **`ui_click(mark_id=14)`** or **`gui_batch`** with `{"type": "mark_click", "mark_id": 14}`. Never guess raw pixel coordinates when a mark ID or UIA element exists.
- **Direct control without fighting the cursor:** Prefer **`ui_action`** (`invoke`, `set_value`, `toggle`, `select`, `expand`, `collapse`, `scroll_into_view`) for reliable button clicks, exact Unicode text entry, and checkbox toggles — especially on occluded windows or complex forms. Pass `fallback_to_click: true` if a control might not expose the pattern.
- **Games, Blender, Canvas/OpenGL, remote desktops (no UIA tree):**
  - For visible words/labels: use **`ocr_click(text="Export Now")`** (powered by built-in Windows 10/11 WinRT OCR, zero installs).
  - For unlabeled icons/buttons: use **`image_click(template_path=...)`** to locate and click the exact icon.
- **GPU/DirectX/Electron windows showing black frames:** Pass `prefer_dxgi=true` on `screen_capture`, `ocr_click`, or `image_click`.

## 2. Save Roundtrips & Vision Tokens
- **Batch reads:** Group independent read-only calls (`window_list`, `system_monitor`, `fs_list`, `ui_inspect`) in **`batch_read`**.
- **Batch GUI actions:** Chain multi-step clicks/typing/shortcuts in **`gui_batch`** (`mark_click`, `ui_action`, `ocr_click`, `type_text`, `key_combo`) with `capture_after=true` and `annotate=true`.
- **Avoid redundant full screenshots:** Use **`skip_if_unchanged=true`** or **`diff_only=true`** on follow-up `screen_capture` calls to receive only the changed crop region (coordinates still auto-map 1:1).
- **Never guess sleeps:** Use **`wait_for`** (`condition="ui_element" | "window" | "ocr_text" | "screen_change" | "screen_settle"`) instead of hardcoded `sleep` delays.
- **Save repeated routines:** When the user asks to repeat a multi-step setup often, save it with **`macro_save`** (using `{{param}}` placeholders if needed) and replay it in one call via **`macro_run`**.

## 3. Desktop, Audio, Clipboard & Safety
- **Window layout:** Use `window_manage` with `snap_left`, `snap_right`, `snap_top_left/right`, `snap_bottom_left/right`, `center`, `topmost`, `set_opacity`, `click_through`, or `move_to_display`. Use **`desktop_manage`** for Windows Virtual Desktops.
- **Images & Explorer files:** Use **`clipboard_image_get`**, **`clipboard_image_set`** (paste images directly into Paint/WhatsApp/Discord/PowerPoint), and **`clipboard_files_get`**.
- **Audio & Diagnostics:** Use **`audio_mixer`** to inspect or mute individual apps (e.g. Chrome/Discord) or set exact master volume. Use **`system_monitor`** for live CPU %, battery, Wi-Fi, and listening TCP ports (`port_filter=3000`).
- **Respect user takeover:** If a tool returns `ErrUserCancelled` (`Esc` brake) or `ErrHumanYield` (user physically moved the mouse), stop immediately and ask the user before resuming.
