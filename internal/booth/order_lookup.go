package booth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
)

const orderWaitTimeout = 30 * time.Second

var blockedOrderLookupPatterns = []*network.BlockPattern{
	{URLPattern: "https://*.youtube.com/*", Block: true},
	{URLPattern: "https://youtube.com/*", Block: true},
	{URLPattern: "https://*.youtube-nocookie.com/*", Block: true},
	{URLPattern: "https://*.googlevideo.com/*", Block: true},
	{URLPattern: "https://www.google-analytics.com/*", Block: true},
	{URLPattern: "https://analytics.google.com/*", Block: true},
	{URLPattern: "https://www.googletagmanager.com/*", Block: true},
	{URLPattern: "https://www.google.com/g/collect*", Block: true},
	{URLPattern: "https://*.doubleclick.net/*", Block: true},
	{URLPattern: "https://connect.facebook.net/*", Block: true},
}

var reOrderOrGiftURL = regexp.MustCompile(`(?:https://(?:accounts\.)?booth\.pm)?/(orders|gifts)/([\w-]+)`)

type CDPOrderLookup struct {
	CDPURL     string
	HTTPClient *http.Client
	Timeout    time.Duration
}

func NewCDPOrderLookup(cdpURL string) *CDPOrderLookup {
	return &CDPOrderLookup{
		CDPURL: cdpURL,
		HTTPClient: &http.Client{
			Timeout: 10 * time.Second,
		},
		Timeout: orderWaitTimeout,
	}
}

func (l *CDPOrderLookup) GetBoothOrderInfo(ctx context.Context, itemNumber string, sessionCookie string) (bool, string, error) {
	waitTimeout := l.Timeout
	if waitTimeout <= 0 {
		waitTimeout = orderWaitTimeout
	}

	wsURL, err := ResolveCDPWebSocketURL(ctx, l.HTTPClient, l.CDPURL)
	if err != nil {
		return false, "", fmt.Errorf("Chrome CDP 연결 실패: %w", err)
	}

	allocCtx, cancelAlloc := remote.NewAllocator(ctx, wsURL)
	defer cancelAlloc()

	browserCtx, cancelBrowser := chromedp.NewContext(allocCtx)
	defer cancelBrowser()
	defer func() { _ = chromedp.Cancel(browserCtx) }()

	pageURL := fmt.Sprintf("https://booth.pm/ko/items/%s", itemNumber)
	selector := "#js-item-order a[href*='/orders/'], #js-item-gift a[href*='/gifts/']"

	opCtx, cancelOp := context.WithTimeout(browserCtx, waitTimeout+15*time.Second)
	defer cancelOp()

	// Set cookie before navigating so the initial item page load already renders
	// the authenticated order/gift block without needing a second round-trip.
	if _, err := chromedp.Call(opCtx, network.Enable, network.EnableParams{}); err != nil {
		return false, "", fmt.Errorf("Chrome network 도메인 활성화 실패: %w", err)
	}
	// Best-effort block third-party embeds/analytics (YouTube iframes, GA/GTM)
	// that are unneeded for order lookup and emit media/CSP warnings in headless-shell.
	_, _ = chromedp.Call(opCtx, network.SetBlockedURLs, network.SetBlockedURLsParams{
		URLPatterns: blockedOrderLookupPatterns,
	})
	if _, err := chromedp.Call(opCtx, network.SetCookie, network.SetCookieParams{
		Name:   SessionCookieName,
		Value:  sessionCookie,
		URL:    "https://booth.pm",
		Domain: "booth.pm",
		Path:   "/",
	}); err != nil {
		return false, "", fmt.Errorf("BOOTH 쿠키 설정 실패: %w", err)
	}
	if err := chromedp.Do(opCtx, chromedp.Navigate(pageURL)); err != nil {
		return false, "", fmt.Errorf("BOOTH 상품 페이지 로드 실패: %w", err)
	}

	waitCtx, cancelWait := context.WithTimeout(browserCtx, waitTimeout)
	defer cancelWait()

	if err := chromedp.Do(waitCtx, chromedp.WaitReady(chromedp.CSS(selector))); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return false, "", fmt.Errorf("페이지 로딩이 지연되어 주문 정보를 찾지 못했습니다. (%d초 대기)", int(waitTimeout.Seconds()))
		}
		return false, "", err
	}

	pageHTML, err := chromedp.Run(waitCtx, chromedp.OuterHTML(chromedp.CSS("html")))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return false, "", fmt.Errorf("페이지 로딩이 지연되어 주문 정보를 찾지 못했습니다. (%d초 대기)", int(waitTimeout.Seconds()))
		}
		return false, "", err
	}

	return ParseOrderLinkFromHTML(strings.NewReader(pageHTML))
}

// ResolveCDPWebSocketURL resolves an HTTP CDP endpoint (such as
// http://chrome:9222 inside Docker Compose) into a WebSocket debugger URL.
// Chromium rejects /json/version requests whose Host header is a non-IP
// hostname other than localhost, so this rewrites the Host header during
// discovery and rewrites the returned ws:// host back to the original target.
func ResolveCDPWebSocketURL(ctx context.Context, client *http.Client, rawURL string) (string, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", errors.New("chrome_cdp_url is empty")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid chrome_cdp_url %q: %w", rawURL, err)
	}
	if u.Scheme == "ws" || u.Scheme == "wss" {
		return trimmed, nil
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported chrome_cdp_url scheme %q", u.Scheme)
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}

	versionURL := strings.TrimRight(trimmed, "/") + "/json/version"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, versionURL, nil)
	if err != nil {
		return "", err
	}
	if !isLocalhostOrIP(u.Hostname()) {
		if port := u.Port(); port != "" {
			req.Host = "localhost:" + port
		} else {
			req.Host = "localhost"
		}
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", fmt.Errorf("CDP /json/version returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var meta struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&meta); err != nil {
		return "", fmt.Errorf("decode CDP /json/version: %w", err)
	}
	if meta.WebSocketDebuggerURL == "" {
		return "", errors.New("CDP /json/version response missing webSocketDebuggerUrl")
	}

	wsParsed, err := url.Parse(meta.WebSocketDebuggerURL)
	if err != nil {
		return "", fmt.Errorf("parse webSocketDebuggerUrl: %w", err)
	}
	wsParsed.Host = u.Host
	if u.Scheme == "https" && wsParsed.Scheme == "ws" {
		wsParsed.Scheme = "wss"
	}
	return wsParsed.String(), nil
}

func isLocalhostOrIP(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	return net.ParseIP(host) != nil
}

// ParseOrderLinkFromHTML extracts the purchase order or gift link from a BOOTH
// item page, preferring direct purchase orders when both blocks are present.
func ParseOrderLinkFromHTML(r io.Reader) (bool, string, error) {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return false, "", err
	}

	orderLink := doc.Find("#js-item-order a[href*='/orders/']").First()
	if orderLink.Length() == 0 {
		orderLink = doc.Find("#js-item-gift a[href*='/gifts/']").First()
	}
	if orderLink.Length() == 0 {
		return false, "", errors.New("주문/기프트 링크를 찾지 못했습니다. 쿠키 만료 또는 미구매 상품일 수 있습니다.")
	}

	href, _ := orderLink.Attr("href")
	return ParseOrderURL(href)
}

func ParseOrderURL(raw string) (bool, string, error) {
	m := reOrderOrGiftURL.FindStringSubmatch(raw)
	if len(m) < 3 {
		return false, "", errors.New("URL 형식이 잘못되었습니다.")
	}
	return m[1] == "gifts", m[2], nil
}
