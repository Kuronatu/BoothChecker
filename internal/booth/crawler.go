package booth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"golang.org/x/net/html"
)

const (
	SessionCookieName = "_plaza_session_nktz7u"
	DefaultBaseURL    = "https://booth.pm"
	AccountsBaseURL   = "https://accounts.booth.pm"
)

var (
	reDownloadableID = regexp.MustCompile(`/downloadables/(\d+)`)
	reItemID         = regexp.MustCompile(`/items/(\d+)`)
)

type DownloadEntry struct {
	ID       string
	Filename string
}

type ProductInfo struct {
	Name string
	URL  string
}

type AuthorInfo struct {
	IconURL string
	Name    string
}

type CrawlResult struct {
	Downloads  []DownloadEntry
	Products   []ProductInfo
	ShortList  []string
	Thumbnails []string
}

type Client struct {
	HTTPClient      *http.Client
	DownloadClient  *http.Client
	BaseURL         string
	AccountsBaseURL string
}

func NewClient() *Client {
	return &Client{
		HTTPClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		DownloadClient: &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 60 * time.Second,
			},
		},
		BaseURL:         DefaultBaseURL,
		AccountsBaseURL: AccountsBaseURL,
	}
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *Client) downloadClient() *http.Client {
	if c != nil && c.DownloadClient != nil {
		return c.DownloadClient
	}
	return &http.Client{
		Transport: &http.Transport{
			ResponseHeaderTimeout: 60 * time.Second,
		},
	}
}

func (c *Client) baseURL() string {
	if c != nil && c.BaseURL != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return DefaultBaseURL
}

func (c *Client) accountsBaseURL() string {
	if c != nil && c.AccountsBaseURL != "" {
		return strings.TrimRight(c.AccountsBaseURL, "/")
	}
	return AccountsBaseURL
}

func (c *Client) Crawling(ctx context.Context, orderNum string, productOnly []string, sessionCookie string) (*CrawlResult, error) {
	u := fmt.Sprintf("%s/orders/%s", c.accountsBaseURL(), orderNum)
	body, err := c.fetchHTML(ctx, u, sessionCookie)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return ParseOrderHTML(body, productOnly)
}

func (c *Client) CrawlingGift(ctx context.Context, orderNum string, sessionCookie string) (*CrawlResult, error) {
	u := fmt.Sprintf("%s/gifts/%s", c.baseURL(), orderNum)
	body, err := c.fetchHTML(ctx, u, sessionCookie)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return ParseGiftHTML(body)
}

// DownloadItem streams a BOOTH downloadable directly to disk without buffering
// the full archive in memory.
func (c *Client) DownloadItem(ctx context.Context, downloadNumber, filepath, sessionCookie string) error {
	u := fmt.Sprintf("%s/downloadables/%s", c.baseURL(), downloadNumber)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	if sessionCookie != "" {
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionCookie})
	}

	resp, err := c.downloadClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download %s returned HTTP %d", downloadNumber, resp.StatusCode)
	}

	f, err := os.Create(filepath)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(f, resp.Body)
	closeErr := f.Close()
	if copyErr != nil {
		_ = os.Remove(filepath)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(filepath)
		return closeErr
	}
	return nil
}

// CrawlingProduct fetches optional shop author metadata from a product page.
// Errors and private/deleted pages return nil so notifications are never blocked.
func (c *Client) CrawlingProduct(ctx context.Context, productURL string) *AuthorInfo {
	if strings.TrimSpace(productURL) == "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, productURL, nil)
	if err != nil {
		return nil
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	return ParseProductAuthorHTML(resp.Body)
}

func (c *Client) fetchHTML(ctx context.Context, targetURL, sessionCookie string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	if sessionCookie != "" {
		req.AddCookie(&http.Cookie{Name: SessionCookieName, Value: sessionCookie})
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s returned HTTP %d", targetURL, resp.StatusCode)
	}
	return resp.Body, nil
}

func ParseOrderHTML(r io.Reader, productOnly []string) (*CrawlResult, error) {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return nil, err
	}

	filterSet := make(map[string]struct{}, len(productOnly))
	for _, id := range productOnly {
		filterSet[id] = struct{}{}
	}

	res := &CrawlResult{}
	orderDivClasses := []string{"sheet", "sheet--p400", "mobile:pt-[13px]", "mobile:px-16", "mobile:pb-8"}

	doc.Find("div").Each(func(_ int, productDiv *goquery.Selection) {
		if !hasAllClasses(productDiv, orderDivClasses...) {
			return
		}
		links := productDiv.Find("a")
		if links.Length() <= 1 {
			return
		}
		productInfo := links.Eq(1)
		productName := productInfo.Text()
		productURL, _ := productInfo.Attr("href")

		if len(filterSet) > 0 {
			m := reItemID.FindStringSubmatch(productURL)
			if len(m) < 2 {
				return
			}
			if _, ok := filterSet[m[1]]; !ok {
				return
			}
		}

		res.Products = append(res.Products, ProductInfo{Name: productName, URL: productURL})

		if thumb := productDiv.Find("img").First(); thumb.Length() > 0 {
			if src, ok := thumb.Attr("src"); ok {
				res.Thumbnails = append(res.Thumbnails, src)
			}
		}

		productDiv.Find(`div.js-download-button[data-test="downloadable"][data-href*="/downloadables/"], a.nav-reverse[href*="/downloadables/"]`).Each(func(_ int, dlLink *goquery.Selection) {
			filenameSel := findDownloadFilename(dlLink, productDiv, true)
			if entry, ok := extractDownloadInfo(dlLink, filenameSel); ok {
				res.Downloads = append(res.Downloads, entry)
				res.ShortList = append(res.ShortList, entry.ID)
			}
		})
	})

	return res, nil
}

func ParseGiftHTML(r io.Reader) (*CrawlResult, error) {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return nil, err
	}

	res := &CrawlResult{}
	giftDivClasses := []string{
		"rounded-16", "bg-white", "p-40",
		"mobile:px-16", "mobile:pt-24", "mobile:pb-40", "mobile:rounded-none",
	}

	doc.Find("div").Each(func(_ int, productDiv *goquery.Selection) {
		if !hasAllClasses(productDiv, giftDivClasses...) {
			return
		}

		var productInfo *goquery.Selection
		productDiv.Find("div.mt-24.text-left a").First().Each(func(_ int, s *goquery.Selection) {
			productInfo = s
		})
		if productInfo == nil || productInfo.Length() == 0 {
			return
		}

		productName := productInfo.Text()
		productURL, _ := productInfo.Attr("href")
		res.Products = append(res.Products, ProductInfo{Name: productName, URL: productURL})

		if thumb := productDiv.Find("img").First(); thumb.Length() > 0 {
			if src, ok := thumb.Attr("src"); ok {
				res.Thumbnails = append(res.Thumbnails, src)
			}
		}

		productDiv.Find(`div.js-download-button[data-test="downloadable"][data-href*="/downloadables/"]`).Each(func(_ int, dlLink *goquery.Selection) {
			filenameSel := findDownloadFilename(dlLink, productDiv, false)
			if entry, ok := extractDownloadInfo(dlLink, filenameSel); ok {
				res.Downloads = append(res.Downloads, entry)
				res.ShortList = append(res.ShortList, entry.ID)
			}
		})
	})

	return res, nil
}

func ParseProductAuthorHTML(r io.Reader) *AuthorInfo {
	doc, err := goquery.NewDocumentFromReader(r)
	if err != nil {
		return nil
	}

	authorClasses := []string{
		"flex", "gap-4", "items-center", "no-underline",
		"preserve-half-leading", "!text-current", "typography-16", "w-fit",
	}

	var authorDiv *goquery.Selection
	doc.Find("a").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		if hasAllClasses(s, authorClasses...) {
			authorDiv = s
			return false
		}
		return true
	})
	if authorDiv == nil {
		return nil
	}

	img := authorDiv.Find("img").First()
	if img.Length() == 0 {
		return nil
	}
	iconURL, _ := img.Attr("src")
	name, _ := img.Attr("alt")
	if iconURL == "" || name == "" {
		return nil
	}
	return &AuthorInfo{IconURL: iconURL, Name: name}
}

func extractDownloadInfo(dlLink, filenameSel *goquery.Selection) (DownloadEntry, bool) {
	if filenameSel == nil || filenameSel.Length() == 0 {
		return DownloadEntry{}, false
	}
	href, _ := dlLink.Attr("data-href")
	if href == "" {
		href, _ = dlLink.Attr("href")
	}
	filename := strings.TrimSpace(filenameSel.Text())
	if href == "" || filename == "" {
		return DownloadEntry{}, false
	}
	m := reDownloadableID.FindStringSubmatch(href)
	if len(m) < 2 {
		return DownloadEntry{}, false
	}
	return DownloadEntry{ID: m[1], Filename: filename}, true
}

// findDownloadFilename walks ancestor containers from download_link up to
// (excluding) productDiv, returning the first matching filename element in DOM order.
func findDownloadFilename(dlLink, productDiv *goquery.Selection, allowFlex1 bool) *goquery.Selection {
	if productDiv.Length() == 0 {
		return nil
	}
	stopNode := productDiv.Get(0)
	for container := dlLink.Parent(); container.Length() > 0 && container.Get(0) != stopNode; container = container.Parent() {
		if found := findFilenameInContainer(container, allowFlex1); found != nil {
			return found
		}
	}
	return nil
}

func findFilenameInContainer(container *goquery.Selection, allowFlex1 bool) *goquery.Selection {
	rootNode := container.Get(0)
	var match *goquery.Selection

	container.Find("div, b").EachWithBreak(func(_ int, s *goquery.Selection) bool {
		n := s.Get(0)
		if n == nil || n.Type != html.ElementNode {
			return true
		}
		switch n.Data {
		case "div":
			if hasAllClasses(s, "min-w-0", "break-words", "whitespace-pre-line") {
				match = s
				return false
			}
		case "b":
			if hasMatchingDivAncestorWithin(n, rootNode, allowFlex1) {
				match = s
				return false
			}
		}
		return true
	})

	return match
}

func hasMatchingDivAncestorWithin(node, stopExclusive *html.Node, allowFlex1 bool) bool {
	for p := node.Parent; p != nil && p != stopExclusive; p = p.Parent {
		if p.Type == html.ElementNode && p.Data == "div" {
			classes := nodeClassSet(p)
			if classes["min-w-0"] && classes["u-text-wrap"] {
				return true
			}
			if allowFlex1 && classes["flex-[1]"] {
				return true
			}
		}
	}
	return false
}

func hasAllClasses(sel *goquery.Selection, required ...string) bool {
	if sel == nil || sel.Length() == 0 {
		return false
	}
	return nodeHasAllClasses(sel.Get(0), required...)
}

func nodeHasAllClasses(n *html.Node, required ...string) bool {
	if n == nil {
		return false
	}
	set := nodeClassSet(n)
	for _, cls := range required {
		if !set[cls] {
			return false
		}
	}
	return true
}

func nodeClassSet(n *html.Node) map[string]bool {
	set := make(map[string]bool)
	for _, attr := range n.Attr {
		if attr.Key == "class" {
			for _, tok := range strings.Fields(attr.Val) {
				set[tok] = true
			}
			break
		}
	}
	return set
}
