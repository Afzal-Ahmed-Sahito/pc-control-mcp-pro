package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/auth"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/internal/policy"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools/fs"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools/gui"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools/shell"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools/system"
	"github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro/pkg/tools/window"
)

// Version is overridden at build time via -ldflags.
var Version = "2.1.0"

func init() {
	info, ok := debug.ReadBuildInfo()
	Version = resolveVersion(Version, info, ok)
}

func resolveVersion(current string, info *debug.BuildInfo, ok bool) string {
	if !strings.HasSuffix(current, "-dev") || !ok || info == nil {
		return current
	}
	v := strings.TrimSpace(info.Main.Version)
	if v == "" || v == "(devel)" {
		return current
	}
	return strings.TrimPrefix(v, "v")
}

// HTTPHandlerOptions configures optional hooks on the HTTP router.
type HTTPHandlerOptions struct {
	OnPause func(paused bool)
}

// NewMCPServer constructs the MCP server and registers all tool packs and resources.
func NewMCPServer(deps tools.Dependencies) *mcp.Server {
	if deps.Registry == nil {
		deps.Registry = tools.NewRegistry()
	}
	srv := mcp.NewServer(&mcp.Implementation{
		Name:        "pc-control-mcp-pro",
		Title:       "PC Control Pro",
		Description: "Supercharged Go Windows & Linux/X11 PC Control MCP server with Set-of-Mark visual grounding, zero-install Windows WinRT OCR (and Linux Tesseract TSV OCR), UIA control pattern invocation, GPU-safe DXGI capture, smart event-driven waiting, rich image clipboard, window snapping, and Human Auto-Yield.",
		Version:     Version,
		WebsiteURL:  "https://github.com/Afzal-Ahmed-Sahito/pc-control-mcp-pro",
		Icons:       serverIcons(deps.PublicURL),
	}, &mcp.ServerOptions{
		Instructions: "Supercharged Windows & Linux/X11 PC Control MCP server (pc-control-mcp-pro v2.1.0, 54 tools). Start GUI workflows with desktop_snapshot (parallel 1-call windows + Set-of-Mark screenshot + focused control + cursor) and click by mark_id via ui_click/ui_action/gui_batch. Use paste_text for instant ~40ms clipboard-preserving text entry. Use ui_read_text for exact untruncated zero-OCR window text reading (TextPattern + ValuePattern). Use window_send (supports coord_space=screen or client) to click/type into background Win32 windows without stealing focus. Use screen_capture(window_handle=...) for occluded background window capture (PrintWindow). Use ui_click(near_text=..., scroll_to_find=true) for disambiguated/offscreen controls, gui_batch assert_ui/assert_ocr for mid-batch verification, ocr_click for non-UIA apps, image_click for unlabeled icons, screen_capture(diff_only=true) to save tokens, wait_for instead of sleeps, plus app_list (with UWP shell:AppsFolder launch support), file_search_fast, system_monitor, audio_mixer (master + per-app volume %), pixel_inspect, registry_read, clipboard_history, and macro_save/macro_run.",
		// Tools and resources are static for the lifetime of the server, so clients that support
		// MCP list caching can avoid refetching them while the daemon runs.
		SetCacheable: func(_ context.Context, req mcp.Request, c *mcp.Cacheable) {
			switch req.(type) {
			case *mcp.ListToolsRequest, *mcp.ListResourcesRequest, *mcp.ListResourceTemplatesRequest:
				c.TTLMs = 300000
				c.CacheScope = "private"
			}
		},
	})

	tools.RegisterBatch(srv, deps)
	tools.RegisterMacros(srv, deps)
	shell.Register(srv, deps)
	fs.Register(srv, deps)
	gui.Register(srv, deps)
	window.Register(srv, deps)
	system.Register(srv, deps)
	return srv
}

// RunStdio serves the MCP protocol over stdin/stdout for local clients (Gemini CLI, Claude Desktop, Cursor).
func RunStdio(ctx context.Context, srv *mcp.Server) error {
	return srv.Run(ctx, &mcp.StdioTransport{})
}

// NewHTTPHandler builds the full HTTP router combining OAuth 2.1, Streamable HTTP /mcp, and local-only /ui.
func NewHTTPHandler(mcpSrv *mcp.Server, authSrv *auth.Server, pol *policy.Engine, opts ...HTTPHandlerOptions) http.Handler {
	var onPause func(bool)
	for _, opt := range opts {
		if opt.OnPause != nil {
			onPause = opt.OnPause
		}
	}
	mux := http.NewServeMux()

	// 1. OAuth 2.1 + RFC 9728 / RFC 8414 discovery endpoints (protected against DNS rebinding).
	oauthMux := http.NewServeMux()
	authSrv.RegisterRoutes(oauthMux)
	oauthHandler := allowedHostMiddleware(authSrv, oauthMux)
	mux.Handle("/.well-known/", oauthHandler)
	mux.Handle("/oauth/", oauthHandler)

	// 2. Streamable HTTP MCP endpoint protected by OAuth 2.1 Bearer verification + strict Host allowlist.
	// DisableLocalhostProtection is set because tunnels (ngrok/cloudflared/tailscale/serveo) deliver
	// requests over loopback with the public tunnel Host header; allowedHostMiddleware enforces
	// DNS-rebinding protection against the configured public URL host and loopback hosts.
	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(_ *http.Request) *mcp.Server {
			return mcpSrv
		},
		&mcp.StreamableHTTPOptions{
			Stateless:                    true,
			DisableLocalhostProtection:   true,
			PropagateRequestCancellation: true,
		},
	)
	mcpWithCancel := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Propagate the live HTTP request cancellation channel via context value so
		// tool execution still cancels promptly even when go-sdk detaches req.Context()
		// for MCP protocol versions older than 2026-07-28.
		r = r.WithContext(tools.WithHTTPRequestDone(r.Context(), r.Context().Done()))
		mcpHandler.ServeHTTP(w, r)
	})
	mux.Handle("/mcp", allowedHostMiddleware(authSrv, authSrv.RequireBearerMiddleware(mcpWithCancel)))

	// 3. Health check and icon/favicon routes (Host-validated against DNS rebinding).
	wrapHost := func(h http.Handler) http.Handler {
		return allowedHostMiddleware(authSrv, h)
	}
	registerIconRoutes(mux, wrapHost)
	mux.Handle("/healthz", wrapHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if isDirectLoopback(r) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status":  "ok",
				"version": Version,
				"paused":  pol.Paused(),
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
		})
	})))

	// 4. Local-only admin dashboard and control APIs (strictly blocked through any tunnel).
	mux.Handle("/ui", loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		_, _ = w.Write(localDashboardHTMLBytes)
	})))

	mux.Handle("/api/status", loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setLocalAPIHeaders(w)
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !hasLocalAPIHeader(r) {
			http.Error(w, "forbidden: missing X-Requested-With header", http.StatusForbidden)
			return
		}
		pin, isPass := authSrv.PairingSecret()
		if isPass {
			pin = "(custom passphrase configured)"
		}
		clientsCount, accessCount, refreshCount := authSrv.Store().Stats()
		rawClients := authSrv.Store().ListClients()
		clients := make([]statusClientDTO, 0, len(rawClients))
		for _, c := range rawClients {
			clients = append(clients, statusClientDTO{
				ClientID:                c.ClientID,
				ClientName:              c.ClientName,
				RedirectURIs:            c.RedirectURIs,
				TokenEndpointAuthMethod: c.TokenEndpointAuthMethod,
				CreatedAt:               c.CreatedAt,
				Source:                  c.Source,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version":        Version,
			"profile":        pol.Profile(),
			"paused":         pol.Paused(),
			"public_url":     authSrv.PublicURL(),
			"mcp_url":        mcpURLFromPublic(authSrv.PublicURL()),
			"pairing_pin":    pin,
			"clients":        clients,
			"clients_count":  clientsCount,
			"access_tokens":  accessCount,
			"refresh_tokens": refreshCount,
			"recent_audit":   pol.RecentAudit(50),
		})
	})))

	mux.Handle("/api/pause", loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setLocalAPIHeaders(w)
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !hasLocalAPIHeader(r) {
			http.Error(w, "forbidden: missing X-Requested-With header", http.StatusForbidden)
			return
		}
		var req struct {
			Paused bool `json:"paused"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		wasPaused := pol.Paused()
		pol.SetPaused(req.Paused)
		if onPause != nil && req.Paused != wasPaused {
			onPause(req.Paused)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"paused": pol.Paused()})
	})))

	mux.Handle("/api/revoke", loopbackOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setLocalAPIHeaders(w)
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !hasLocalAPIHeader(r) {
			http.Error(w, "forbidden: missing X-Requested-With header", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) > 0 {
			var req struct {
				ClientID string `json:"client_id"`
			}
			if err := json.Unmarshal(trimmed, &req); err != nil {
				http.Error(w, "invalid json", http.StatusBadRequest)
				return
			}
			cid := strings.TrimSpace(req.ClientID)
			if cid != "" {
				if err := authSrv.Store().RevokeClient(cid); err != nil {
					if errors.Is(err, auth.ErrClientNotFound) {
						http.Error(w, "client not found", http.StatusNotFound)
						return
					}
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "revoked", "client_id": cid})
				return
			}
		}
		if err := authSrv.Store().RevokeAll(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "revoked"})
	})))

	mux.Handle("/", wrapHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if isDirectLoopback(r) {
			http.Redirect(w, r, "/ui", http.StatusFound)
			return
		}
		if strings.Contains(r.Header.Get("Accept"), "text/html") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><meta charset="utf-8"><title>PC Control</title><link rel="icon" type="image/png" href="/icon.png"><link rel="icon" type="image/svg+xml" href="/icon.svg"><link rel="apple-touch-icon" href="/icon.png"></head><body>PC Control MCP (%s)</body></html>`, html.EscapeString(Version))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":    "pc-control-mcp-pro",
			"version": Version,
			"mcp":     "/mcp",
		})
	})))

	return withRequestLog(mux)
}

type statusClientDTO struct {
	ClientID                string    `json:"client_id"`
	ClientName              string    `json:"client_name,omitempty"`
	RedirectURIs            []string  `json:"redirect_uris"`
	TokenEndpointAuthMethod string    `json:"token_endpoint_auth_method"`
	CreatedAt               time.Time `json:"created_at"`
	Source                  string    `json:"source"`
}

func setLocalAPIHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (sr *statusRecorder) WriteHeader(code int) {
	if !sr.wroteHeader {
		sr.status = code
		sr.wroteHeader = true
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

func withRequestLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Skip noisy local dashboard polling logs.
		if r.URL.Path == "/api/status" || r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		fmt.Fprintf(os.Stderr, "[%s] %s %q -> %d (%s)\n",
			time.Now().Format("15:04:05"),
			r.Method,
			r.URL.Path,
			rec.status,
			time.Since(start).Round(time.Millisecond),
		)
	})
}

func mcpURLFromPublic(pub string) string {
	if pub == "" {
		return ""
	}
	return strings.TrimRight(pub, "/") + "/mcp"
}

func isLoopbackRequestHost(reqHost string) bool {
	if reqHost == "127.0.0.1" || reqHost == "localhost" || reqHost == "::1" {
		return true
	}
	ip := net.ParseIP(reqHost)
	return ip != nil && ip.IsLoopback()
}

// allowedHostMiddleware prevents DNS rebinding while permitting the active HTTPS tunnel host.
func allowedHostMiddleware(authSrv *auth.Server, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqHost := r.Host
		if h, _, err := net.SplitHostPort(reqHost); err == nil {
			reqHost = h
		}
		reqHost = strings.ToLower(strings.Trim(reqHost, "[]"))

		allowed := reqHost == "127.0.0.1" || reqHost == "localhost" || reqHost == "::1"
		if !allowed {
			if pubHost := authSrv.PublicHost(); pubHost != "" && reqHost == pubHost {
				allowed = true
			} else if ip := net.ParseIP(reqHost); ip != nil && ip.IsLoopback() {
				allowed = true
			}
		}
		if !allowed {
			http.Error(w, "forbidden: invalid Host header", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loopbackOnly ensures admin endpoints can NEVER be accessed via ngrok/cloudflared/reverse proxies
// or via cross-origin requests from untrusted browser tabs.
func loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isDirectLoopback(r) || !isSameOriginLoopback(r) {
			http.Error(w, "forbidden: local dashboard is only accessible directly on 127.0.0.1", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func hasLocalAPIHeader(r *http.Request) bool {
	v := strings.TrimSpace(r.Header.Get("X-Requested-With"))
	return strings.EqualFold(v, "pc-control-mcp-pro") || strings.EqualFold(v, "gemini-pc-mcp")
}

func isSameOriginLoopback(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
		// Permit top-level navigation to /ui from external links (e.g. README/docs),
		// while blocking cross-site requests to all /api/* endpoints.
		mode := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")))
		dest := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")))
		isTopLevelUINav := r.Method == http.MethodGet && r.URL.Path == "/ui" &&
			(mode == "" || mode == "navigate") && (dest == "" || dest == "document")
		if !isTopLevelUINav {
			return false
		}
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return false
		}
		if !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func isDirectLoopback(r *http.Request) bool {
	// Reject any proxied/tunneled request.
	if r.Header.Get("X-Forwarded-For") != "" ||
		r.Header.Get("X-Forwarded-Host") != "" ||
		r.Header.Get("X-Forwarded-Proto") != "" ||
		r.Header.Get("X-Real-IP") != "" ||
		r.Header.Get("Forwarded") != "" ||
		r.Header.Get("CF-Connecting-IP") != "" ||
		r.Header.Get("Via") != "" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	reqHost := r.Host
	if h, _, err := net.SplitHostPort(reqHost); err == nil {
		reqHost = h
	}
	reqHost = strings.ToLower(strings.Trim(reqHost, "[]"))
	return isLoopbackRequestHost(reqHost)
}

var localDashboardHTMLBytes = []byte(localDashboardHTML)

const localDashboardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>pc-control-mcp-pro</title>
<style>
  :root {
    --bg: #ffffff;
    --fg: #111111;
    --muted: #666666;
    --line: #e5e5e5;
    --ok: #15803d;
    --err: #b91c1c;
    --sans: "Segoe UI", -apple-system, BlinkMacSystemFont, Arial, sans-serif;
    --mono: "Cascadia Mono", Consolas, ui-monospace, Menlo, monospace;
  }
  @media (prefers-color-scheme: dark) {
    :root {
      --bg: #111111;
      --fg: #eeeeee;
      --muted: #888888;
      --line: #262626;
      --ok: #4ade80;
      --err: #f87171;
    }
  }
  * { box-sizing: border-box; }
  body {
    margin: 0;
    background: var(--bg);
    color: var(--fg);
    font-family: var(--sans);
    font-size: 13.5px;
    line-height: 1.5;
  }
  main {
    max-width: 760px;
    margin: 40px auto;
    padding: 0 20px;
  }
  header {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    gap: 16px;
    padding-bottom: 12px;
    border-bottom: 1px solid var(--line);
  }
  h1 {
    margin: 0;
    font-size: 15px;
    font-weight: 600;
    font-family: var(--mono);
  }
  .ver { font-family: var(--mono); font-size: 11.5px; color: var(--muted); margin-left: 8px; }
  .status { font-family: var(--mono); font-size: 12px; color: var(--ok); margin-left: 10px; }
  .status.paused { color: var(--err); }
  .actions { display: flex; gap: 14px; }
  .feedback {
    margin: 10px 0 0;
    font-family: var(--mono);
    font-size: 12px;
    color: var(--muted);
    min-height: 0;
  }
  .feedback.err { color: var(--err); }
  button {
    padding: 0;
    border: none;
    background: none;
    color: var(--fg);
    font-family: var(--mono);
    font-size: 12px;
    cursor: pointer;
    text-decoration: underline;
    text-underline-offset: 3px;
  }
  button:hover { opacity: 0.7; }
  button:disabled { opacity: 0.4; cursor: default; text-decoration: none; }
  button.danger { color: var(--err); }

  dl {
    margin: 18px 0 22px;
    display: grid;
    grid-template-columns: 110px 1fr;
    row-gap: 8px;
    column-gap: 16px;
    font-size: 13px;
  }
  dt { color: var(--muted); }
  dd {
    margin: 0;
    font-family: var(--mono);
    display: flex;
    align-items: baseline;
    gap: 12px;
    min-width: 0;
    word-break: break-all;
  }
  .copy { color: var(--muted); font-size: 11.5px; flex-shrink: 0; }

  .sec-bar {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    padding-bottom: 6px;
    border-bottom: 1px solid var(--line);
    margin: 0 0 4px;
    font-size: 12px;
    color: var(--muted);
    font-family: var(--mono);
  }
  .clients { margin-bottom: 22px; }
  .c-name { word-break: break-word; }
  .c-src { color: var(--muted); white-space: nowrap; width: 64px; }
  .c-act { text-align: right; white-space: nowrap; width: 92px; padding-right: 0; }

  .log-bar {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    padding-bottom: 8px;
    border-bottom: 1px solid var(--line);
    margin-bottom: 4px;
  }
  .log-bar span { font-size: 12px; color: var(--muted); font-family: var(--mono); }
  input {
    border: none;
    border-bottom: 1px solid var(--line);
    background: transparent;
    color: var(--fg);
    font-family: var(--mono);
    font-size: 12px;
    padding: 2px 0;
    width: 180px;
    outline: none;
  }
  input:focus { border-bottom-color: var(--fg); }

  table { width: 100%; border-collapse: collapse; font-family: var(--mono); font-size: 12px; }
  td {
    padding: 7px 8px 7px 0;
    border-bottom: 1px solid var(--line);
    vertical-align: top;
  }
  tr:last-child td { border-bottom: none; }
  .t { color: var(--muted); white-space: nowrap; width: 70px; }
  .s-ok { color: var(--ok); white-space: nowrap; width: 38px; }
  .s-err { color: var(--err); white-space: nowrap; width: 38px; }
  .n { white-space: nowrap; width: 150px; }
  .d { color: var(--muted); text-align: right; white-space: nowrap; width: 62px; padding-right: 12px; }
  .a { color: var(--muted); word-break: break-word; }
  .a.err { color: var(--err); }
  .empty { padding: 14px 0; color: var(--muted); font-family: var(--mono); font-size: 12px; }
</style>
</head>
<body>
<main>
  <header>
    <div>
      <h1 style="display:inline">pc-control-mcp-pro</h1>
      <span id="ver" class="ver"></span>
      <span id="status" class="status">running</span>
    </div>
    <div class="actions">
      <button id="pauseBtn" onclick="togglePause()">pause</button>
      <button id="revokeAllBtn" class="danger" onclick="revokeAll()">revoke all</button>
    </div>
  </header>
  <div id="feedback" class="feedback" hidden></div>

  <dl>
    <dt>endpoint</dt>
    <dd><span id="mcpUrl">-</span><button class="copy" id="cUrl" onclick="copyEl('mcpUrl','cUrl')" hidden>copy</button></dd>
    <dt>pairing pin</dt>
    <dd><span id="pin">-</span><button class="copy" id="cPin" onclick="copyEl('pin','cPin')" hidden>copy</button></dd>
    <dt>session</dt>
    <dd id="meta">-</dd>
  </dl>

  <div class="clients">
    <div class="sec-bar"><span id="clientsLabel">paired clients (0)</span></div>
    <table>
      <tbody id="clientsBody">
        <tr><td class="empty">no paired clients</td></tr>
      </tbody>
    </table>
  </div>

  <div class="log-bar">
    <span id="logLabel">activity (0)</span>
    <input id="q" type="search" placeholder="filter..." oninput="renderAudit()">
  </div>
  <table>
    <tbody id="auditBody">
      <tr><td class="empty">no tool calls yet</td></tr>
    </tbody>
  </table>
</main>
<script>
let paused = false;
let offline = false;
let rows = [];
let lastAuditSig = '';
let lastClientsSig = '';
let feedbackTimer = null;
const PLACEHOLDERS = new Set(['', '-', 'localhost only', '(custom passphrase configured)']);
const esc = s => String(s).replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));

function showFeedback(msg, isErr) {
  const el = document.getElementById('feedback');
  if (!msg) {
    el.hidden = true;
    el.textContent = '';
    el.className = 'feedback';
    return;
  }
  el.hidden = false;
  el.textContent = msg;
  el.className = 'feedback' + (isErr ? ' err' : '');
  if (feedbackTimer) clearTimeout(feedbackTimer);
  feedbackTimer = setTimeout(() => { el.hidden = true; }, isErr ? 5000 : 2500);
}

function setOffline(isOffline) {
  offline = isOffline;
  const st = document.getElementById('status');
  const pb = document.getElementById('pauseBtn');
  const rb = document.getElementById('revokeAllBtn');
  pb.disabled = isOffline;
  rb.disabled = isOffline;
  document.querySelectorAll('#clientsBody button').forEach(btn => {
    btn.disabled = isOffline;
  });
  if (isOffline) {
    st.textContent = 'offline';
    st.className = 'status paused';
  }
}

async function copyEl(id, btnId) {
  const b = document.getElementById(btnId);
  if (b.hidden || b.disabled) return;
  const v = document.getElementById(id).textContent.trim();
  if (PLACEHOLDERS.has(v)) return;
  try {
    await navigator.clipboard.writeText(v);
    b.textContent = 'copied';
    setTimeout(() => b.textContent = 'copy', 1000);
  } catch (e) {
    showFeedback('clipboard copy failed', true);
  }
}

function renderClients(clients) {
  const list = Array.isArray(clients) ? clients : [];
  const sig = JSON.stringify(list.map(c => [c.client_id, c.client_name, c.source]));
  if (sig === lastClientsSig) return;
  lastClientsSig = sig;
  document.getElementById('clientsLabel').textContent = 'paired clients (' + list.length + ')';
  const tb = document.getElementById('clientsBody');
  if (!list.length) {
    tb.innerHTML = '<tr><td class="empty">no paired clients</td></tr>';
    return;
  }
  tb.innerHTML = list.map(c => {
    const label = c.client_name ? c.client_name + ' (' + c.client_id + ')' : c.client_id;
    const actionLabel = c.source === 'static' ? 'clear tokens' : 'revoke';
    return '<tr>' +
      '<td class="c-name">' + esc(label) + '</td>' +
      '<td class="c-src">' + esc(c.source || '-') + '</td>' +
      '<td class="c-act"><button class="danger" data-cid="' + esc(c.client_id) + '"' + (offline ? ' disabled' : '') + ' onclick="revokeClient(this.dataset.cid)">' + actionLabel + '</button></td>' +
    '</tr>';
  }).join('');
}

function renderAudit() {
  const q = (document.getElementById('q').value || '').trim().toLowerCase();
  const list = q ? rows.filter(e =>
    (e.tool || '').toLowerCase().includes(q) ||
    (e.args || '').toLowerCase().includes(q) ||
    (e.error || '').toLowerCase().includes(q)
  ) : rows;
  const sig = q + '|' + list.length + '|' + (list.length ? [list[0].ts, list[0].tool, list[0].duration_ms, list[0].ok, list[list.length - 1].ts, list[list.length - 1].tool].join('|') : '');
  if (sig === lastAuditSig) return;
  lastAuditSig = sig;
  document.getElementById('logLabel').textContent = 'activity (' + list.length + ')';
  const tb = document.getElementById('auditBody');
  if (!list.length) {
    tb.innerHTML = '<tr><td class="empty">' + (q ? 'no matches' : 'no tool calls yet') + '</td></tr>';
    return;
  }
  tb.innerHTML = list.map(e => {
    const t = new Date(e.ts).toLocaleTimeString([], { hour12: false });
    const sc = e.ok ? 's-ok' : 's-err';
    const st = e.ok ? 'ok' : 'err';
    const detail = e.error ? esc(e.error) : esc(e.args || '');
    return '<tr>' +
      '<td class="t">' + esc(t) + '</td>' +
      '<td class="' + sc + '">' + st + '</td>' +
      '<td class="n">' + esc(e.tool) + '</td>' +
      '<td class="d">' + e.duration_ms + 'ms</td>' +
      '<td class="a' + (e.error ? ' err' : '') + '">' + detail + '</td>' +
    '</tr>';
  }).join('');
}

async function refresh() {
  if (document.hidden) return;
  try {
    const res = await fetch('/api/status', { headers: {'X-Requested-With':'pc-control-mcp-pro'} });
    if (!res.ok) {
      setOffline(true);
      return;
    }
    const d = await res.json();
    setOffline(false);
    paused = !!d.paused;
    document.getElementById('ver').textContent = d.version ? 'v' + String(d.version).replace(/^v/, '') : '';
    const st = document.getElementById('status');
    st.textContent = paused ? 'paused' : 'running';
    st.className = 'status' + (paused ? ' paused' : '');
    document.getElementById('pauseBtn').textContent = paused ? 'resume' : 'pause';

    const urlText = d.mcp_url || 'localhost only';
    document.getElementById('mcpUrl').textContent = urlText;
    const canCopyUrl = !PLACEHOLDERS.has(urlText);
    const cUrl = document.getElementById('cUrl');
    cUrl.hidden = !canCopyUrl;
    cUrl.disabled = !canCopyUrl;

    const pinText = d.pairing_pin || '-';
    document.getElementById('pin').textContent = pinText;
    const canCopyPin = !PLACEHOLDERS.has(pinText);
    const cPin = document.getElementById('cPin');
    cPin.hidden = !canCopyPin;
    cPin.disabled = !canCopyPin;

    document.getElementById('meta').textContent =
      (d.profile || '-') + '  /  ' + (d.clients_count || 0) + ' clients  /  ' + (d.access_tokens || 0) + ' active tokens';
    renderClients(d.clients);
    rows = (d.recent_audit || []).slice().reverse();
    renderAudit();
  } catch (e) {
    setOffline(true);
  }
}

async function togglePause() {
  if (offline) return;
  try {
    const target = !paused;
    const res = await fetch('/api/pause', {
      method: 'POST',
      headers: {'Content-Type':'application/json','X-Requested-With':'pc-control-mcp-pro'},
      body: JSON.stringify({ paused: target })
    });
    if (!res.ok) {
      showFeedback('failed to update pause state (HTTP ' + res.status + ')', true);
      return;
    }
    showFeedback(target ? 'remote access paused' : 'remote access resumed', false);
    refresh();
  } catch (e) {
    setOffline(true);
    showFeedback('daemon unreachable while toggling pause', true);
  }
}

async function revokeAll() {
  if (offline) return;
  if (!confirm('Revoke all paired clients and tokens?')) return;
  try {
    const res = await fetch('/api/revoke', { method: 'POST', headers: {'X-Requested-With':'pc-control-mcp-pro'} });
    if (!res.ok) {
      showFeedback('failed to revoke clients (HTTP ' + res.status + ')', true);
      return;
    }
    showFeedback('all clients and tokens revoked', false);
    refresh();
  } catch (e) {
    setOffline(true);
    showFeedback('daemon unreachable while revoking', true);
  }
}

async function revokeClient(clientId) {
  if (offline || !clientId) return;
  if (!confirm('Revoke access for ' + clientId + '?')) return;
  try {
    const res = await fetch('/api/revoke', {
      method: 'POST',
      headers: {'Content-Type':'application/json','X-Requested-With':'pc-control-mcp-pro'},
      body: JSON.stringify({ client_id: clientId })
    });
    if (!res.ok) {
      showFeedback('failed to revoke client (HTTP ' + res.status + ')', true);
      return;
    }
    showFeedback('revoked ' + clientId, false);
    refresh();
  } catch (e) {
    setOffline(true);
    showFeedback('daemon unreachable while revoking client', true);
  }
}
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh(); });
refresh();
setInterval(refresh, 2000);
</script>
</body>
</html>`
