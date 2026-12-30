# Security model

Exposing full shell, file, and GUI control of your personal computer over an HTTPS tunnel is high risk. `pc-control-mcp-pro` is built with the assumption that your public tunnel URL will be discovered and probed by automated internet scanners (newly issued Let's Encrypt certificates are published to Certificate Transparency logs within seconds).

## What protects your machine

1. **Loopback-only binding.** The HTTP server binds to `127.0.0.1` by default. `server.host` strictly enforces loopback addresses only (`127.0.0.1`, `localhost`, `::1`, or any other loopback IP) and rejects non-loopback hosts like `0.0.0.0`.
2. **OAuth 2.1 on `/mcp`.** Every request to `/mcp` without a valid bearer token gets `401 Unauthorized`. Tokens are opaque 256-bit random values stored only as SHA-256 hashes, bound to the server's RFC 8707 resource URL, with short 15-minute access token lifetimes and rotating refresh tokens (single-use rotation for public clients; confidential secret-authenticated clients preserve their refresh token across retries).
3. **Pairing PIN / passphrase gate.** Even if someone finds your tunnel URL and registers an OAuth client via RFC 7591 or CIMD, they cannot complete `/oauth/authorize` without the 6-digit pairing PIN printed in your terminal (or your configured passphrase). Verification uses constant-time comparison and adds a 500 ms delay on failure. After 5 wrong guesses across the server, all pending auth requests are cleared, a server-wide 5-minute lockout activates, and a random pairing PIN automatically rotates.
4. **Protected OAuth state.** On Windows, the OAuth state file is encrypted with Windows DPAPI (`CryptProtectData`), bound to your Windows user account. On Linux, it is stored unencrypted in the user config directory (`~/.config/pc-control-mcp-pro/oauth_state.dat`) with owner-only file and directory permissions.
5. **DNS-rebinding and SSRF protection.** `/mcp`, `/oauth/*`, and `/.well-known/*` enforce a strict `Host` header allowlist permitting only loopback hosts (`127.0.0.1`, `localhost`, `::1`, or any loopback IP) and the exact hostname of your active tunnel (`public_url`), without trusting forwarded host headers. CIMD metadata fetches block private/non-global IP ranges at dial time.
6. **Loopback-only admin UI.** `/ui`, `/api/status`, `/api/pause`, and `/api/revoke` reject any request that carries proxy headers (`X-Forwarded-For`, `X-Forwarded-Host`, `X-Forwarded-Proto`, `X-Real-IP`, `Forwarded`, `CF-Connecting-IP`, `Via`) or comes from a non-loopback address or `Host` header. The dashboard also sets `X-Frame-Options: DENY` and `Content-Security-Policy: frame-ancestors 'none'`, and `/api/*` endpoints require same-origin headers and `X-Requested-With: pc-control-mcp-pro`.
7. **Kill-switch and audit trail.** You can cancel active tool calls immediately on Windows by pressing physical `Esc` (works both with and without the visual overlay), pause all tool execution by clicking **pause** at `http://127.0.0.1:8765/ui` or **Pause Remote Access** in the Windows system tray, revoke clients and tokens in `/ui` or with `pc-control-mcp-pro revoke`, or kill the process with `Ctrl+C`. Every call is written to the application's user data directory with owner-only file permissions.

## What this does not protect against

- **Prompt injection.** If you ask an AI model to read an untrusted webpage, email, or document that contains hidden instructions, the model itself could decide to call `shell_exec` or `fs_write` using your legitimate OAuth token. Keep per-tool confirmation prompts enabled for destructive tools unless you understand that trade-off, or switch to `--profile balanced` (recommended for everyday use) or `--profile readonly`.
- **Compromise of your cloud AI account.** Anyone with access to your signed-in Gemini account can invoke your connected app while the daemon is running. Stop `pc-control-mcp-pro` when you are not using it, click **pause** at `http://127.0.0.1:8765/ui`, or toggle **Pause Remote Access** in the Windows system tray.
- **Physical or local malware on your PC.** Anything running as your user already has the same permissions as `pc-control-mcp-pro`.

## Hardening checklist

- Prefer `--profile balanced` for everyday work, and use `allowed_paths` / `denied_paths` in `config.yaml` to block sensitive directories (for example `%USERPROFILE%\.ssh`, password manager vaults, or browser profile directories).
- Prefer a random pairing PIN (default) over a weak static passphrase. If you set `auth.passphrase`, make it long and unique.
- Use `disabled_tools` if you want vision and file access without `shell_exec` or `process_kill`.
- Run `pc-control-mcp-pro revoke` immediately if you suspect a token or connected account was exposed.
