package booth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseOrderLinkFromHTMLPrefersDirectOrder(t *testing.T) {
	htmlBoth := `
	<div id="js-item-order"><a href="https://accounts.booth.pm/orders/12345">Order</a></div>
	<div id="js-item-gift"><a href="https://booth.pm/gifts/abc-def">Gift</a></div>
	`
	isGift, orderNum, err := ParseOrderLinkFromHTML(strings.NewReader(htmlBoth))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if isGift || orderNum != "12345" {
		t.Fatalf("got (%v, %q), want (false, 12345)", isGift, orderNum)
	}

	htmlGiftOnly := `<div id="js-item-gift"><a href="/gifts/abc-123">Gift</a></div>`
	isGift, orderNum, err = ParseOrderLinkFromHTML(strings.NewReader(htmlGiftOnly))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !isGift || orderNum != "abc-123" {
		t.Fatalf("got (%v, %q), want (true, abc-123)", isGift, orderNum)
	}

	if _, _, err := ParseOrderLinkFromHTML(strings.NewReader(`<div>nothing</div>`)); err == nil {
		t.Fatalf("expected error when neither order nor gift link is present")
	}
}

func TestResolveCDPWebSocketURL(t *testing.T) {
	// Pass-through for ws:// URLs
	got, err := ResolveCDPWebSocketURL(context.Background(), nil, "ws://chrome:9222/devtools/browser/abc")
	if err != nil || got != "ws://chrome:9222/devtools/browser/abc" {
		t.Fatalf("ws passthrough got (%q, %v)", got, err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"webSocketDebuggerUrl": "ws://localhost:9222/devtools/browser/uuid-1"}`))
	}))
	defer srv.Close()

	got, err = ResolveCDPWebSocketURL(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatalf("ResolveCDPWebSocketURL failed: %v", err)
	}
	wantHost := strings.TrimPrefix(srv.URL, "http://")
	want := "ws://" + wantHost + "/devtools/browser/uuid-1"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
