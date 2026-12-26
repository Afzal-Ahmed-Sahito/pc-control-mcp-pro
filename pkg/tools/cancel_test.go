package tools

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestNormalizeClientLabel(t *testing.T) {
	cases := []struct {
		name      string
		client    string
		redirects []string
		ua        string
		want      string
	}{
		{"gemini oauth redirect", "", []string{"https://oauth-redirect.googleusercontent.com/r/abc"}, "", "Gemini"},
		{"gemini client name", "Gemini CLI", nil, "", "Gemini"},
		{"chatgpt client name", "ChatGPT", nil, "", "ChatGPT"},
		{"openai user agent", "", nil, "OpenAI-MCP/1.0", "ChatGPT"},
		{"claude desktop", "claude-desktop", nil, "", "Claude"},
		{"cursor ide", "Cursor", nil, "", "Cursor"},
		{"antigravity", "Antigravity Agent", nil, "", "Antigravity"},
		{"google antigravity", "Google Antigravity", nil, "", "Antigravity"},
		{"custom client", "MyAgent", nil, "", "MyAgent"},
		{"utf8 truncation", "وكيل الذكاء الاصطناعي الطويل", nil, "", "وكيل الذكاء الاص"},
		{"generic fallback", "Static OAuth Client", nil, "", "AI"},
		{"empty fallback", "", nil, "", "AI"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeClientLabel(tc.client, tc.redirects, tc.ua); got != tc.want {
				t.Fatalf("NormalizeClientLabel(%q, %v, %q) = %q, want %q", tc.client, tc.redirects, tc.ua, got, tc.want)
			}
		})
	}
}

func TestClientLabelFromContext(t *testing.T) {
	// Stdio session client name
	ctx := WithSessionClientName(context.Background(), "claude-desktop")
	if got := ClientLabelFromContext(ctx); got != "Claude" {
		t.Fatalf("stdio label = %q, want Claude", got)
	}

	// Empty context falls back to "AI"
	if got := ClientLabelFromContext(context.Background()); got != "AI" {
		t.Fatalf("empty ctx label = %q, want AI", got)
	}
}

func TestCancelControllerLifecycle(t *testing.T) {
	cc := NewCancelController(60 * time.Millisecond)

	callCtx, done, err := cc.Begin(context.Background())
	if err != nil {
		t.Fatalf("Begin failed: %v", err)
	}
	if !cc.HasActive() {
		t.Fatal("expected HasActive() == true")
	}

	if n := cc.Trigger(); n != 1 {
		t.Fatalf("Trigger cancelled %d calls, want 1", n)
	}
	if callCtx.Err() == nil {
		t.Fatal("expected active call context to be cancelled")
	}
	done()

	// During cooldown, new calls must be rejected with ErrUserCancelled.
	if _, _, err := cc.Begin(context.Background()); !errors.Is(err, ErrUserCancelled) {
		t.Fatalf("expected ErrUserCancelled during cooldown, got %v", err)
	}

	// After cooldown expires, new calls succeed cleanly without manual unpausing.
	time.Sleep(80 * time.Millisecond)
	_, done2, err := cc.Begin(context.Background())
	if err != nil {
		t.Fatalf("expected Begin to succeed after cooldown, got %v", err)
	}
	done2()
}

func TestCancelControllerCancelActiveNoCooldown(t *testing.T) {
	var nilCC *CancelController
	if n := nilCC.CancelActive(); n != 0 {
		t.Fatalf("nil CancelActive() = %d, want 0", n)
	}

	cc := NewCancelController(5 * time.Second)
	ctx1, done1, err := cc.Begin(context.Background())
	if err != nil {
		t.Fatalf("Begin 1: %v", err)
	}
	ctx2, done2, err := cc.Begin(context.Background())
	if err != nil {
		t.Fatalf("Begin 2: %v", err)
	}

	if n := cc.CancelActive(); n != 2 {
		t.Fatalf("CancelActive() = %d, want 2", n)
	}
	if ctx1.Err() == nil || ctx2.Err() == nil {
		t.Fatal("expected both active contexts to be cancelled")
	}
	done1()
	done2()

	// CancelActive must NOT engage the 5s Esc cooldown.
	ctx3, done3, err := cc.Begin(context.Background())
	if err != nil {
		t.Fatalf("Begin immediately after CancelActive failed: %v", err)
	}
	if ctx3.Err() != nil {
		t.Fatal("expected new context to be active")
	}
	done3()
}
