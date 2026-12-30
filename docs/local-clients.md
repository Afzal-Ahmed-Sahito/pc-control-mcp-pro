# Local MCP clients (stdio mode)

When running locally with Gemini CLI, Claude Desktop, Cursor, or Antigravity, you do not need a tunnel or OAuth. Run `pc-control-mcp-pro` with `--transport stdio` so the client launches it directly over stdin/stdout. Published release archives target Windows and Linux/X11; Wayland desktop control and macOS desktop control are currently unsupported (the macOS backend is stubbed). On Linux, use the Linux binary path and start the client from your X11 desktop session for GUI tools.

Linux command example:

```json
{
  "mcpServers": {
    "pc-control": {
      "command": "/home/your-user/bin/pc-control-mcp-pro",
      "args": ["start", "--transport", "stdio", "--profile", "balanced"]
    }
  }
}
```

## Gemini CLI

Add an entry to `~/.gemini/settings.json`:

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

## Claude Desktop

Add the same block to `%APPDATA%\Claude\claude_desktop_config.json`:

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

## Cursor / VS Code / Antigravity

Point your MCP config (`mcp.json` or `mcp_config.json`) at:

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

## Permission profiles & safety

- `--profile balanced` (**recommended for everyday use**): safer default against prompt injection while allowing desktop inspection, safe reads, and controlled actions.
- `--profile full`: unrestricted shell, filesystem, GUI, window, and system control (the built-in server default when no `--profile` flag or config is set).
- `--profile readonly`: strictly read-only inspection tools only.

You can also restrict filesystem access with `policy.allowed_paths` / `policy.denied_paths` in `config.yaml`. All calls in stdio mode are logged to the application's user data directory (for example `%LOCALAPPDATA%\pc-control-mcp-pro\audit.jsonl` on Windows).
