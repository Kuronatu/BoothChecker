package booth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestGiftCrawlingCollectsEveryDownloadItem(t *testing.T) {
	baseHTML := `
	<div class="rounded-16 bg-white p-40 mobile:px-16 mobile:pt-24 mobile:pb-40 mobile:rounded-none">
	  <div class="mt-24 text-left">
	    <a href="https://booth.pm/items/123">Milltina</a>
	  </div>
	  <img src="https://example.com/thumb.png">
	  <div class="mt-16">
	    <div class="mt-16 desktop:flex desktop:justify-between desktop:items-center">
	      <div class="min-w-0 break-words whitespace-pre-line">
	        <div class="text-14">Milltina_FTsetting_v1.13.zip</div>
	      </div>
	      <div class="mt-8 desktop:mt-0 shrink-0 flex items-center gap-8">
	        <div></div>
	        <div>
	          <div class="js-download-button"
	               data-href="https://booth.pm/downloadables/8740518"
	               data-test="downloadable"><div><button>Download</button></div></div>
	        </div>
	        <div class="js-download-button w-full"
	             data-dropdown-items='[{"deeplinkDownloadableUrl":"https://booth.pm/downloadables/8740518/deeplink?client=vroid"}]'
	             data-test="other-downloads-button"><div><button>Other Downloads</button></div></div>
	      </div>
	    </div>
	    <div class="gift-download-row">
	      <div class="min-w-0 break-words whitespace-pre-line">
	        <div class="text-14">Milltina_FTsetting_v1.2.1.zip</div>
	      </div>
	      <div class="mt-8 desktop:mt-0 shrink-0 flex items-center gap-8">
	        <div></div>
	        <div>
	          <div class="js-download-button"
	               data-href="https://booth.pm/downloadables/9691232"
	               data-test="downloadable"><div><button>Download</button></div></div>
	        </div>
	        <div class="js-download-button w-full"
	             data-dropdown-items='[{"deeplinkDownloadableUrl":"https://booth.pm/downloadables/9691232/deeplink?client=vroid"}]'
	             data-test="other-downloads-button"><div><button>Other Downloads</button></div></div>
	      </div>
	    </div>
	  </div>
	</div>
	`

	for _, rowClass := range []string{
		"mt-16 desktop:flex desktop:justify-between desktop:items-center",
		"gift-download-row",
	} {
		t.Run(rowClass, func(t *testing.T) {
			htmlBody := strings.ReplaceAll(baseHTML, "gift-download-row", rowClass)
			var gotPath, gotCookie string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				if c, err := r.Cookie(SessionCookieName); err == nil {
					gotCookie = c.Value
				}
				_, _ = w.Write([]byte(htmlBody))
			}))
			defer srv.Close()

			c := NewClient()
			c.BaseURL = srv.URL

			res, err := c.CrawlingGift(context.Background(), "gift-token", "cookie-val")
			if err != nil {
				t.Fatalf("CrawlingGift failed: %v", err)
			}
			if gotPath != "/gifts/gift-token" {
				t.Errorf("request path = %q, want /gifts/gift-token", gotPath)
			}
			if gotCookie != "cookie-val" {
				t.Errorf("cookie = %q, want cookie-val", gotCookie)
			}

			wantDownloads := []DownloadEntry{
				{ID: "8740518", Filename: "Milltina_FTsetting_v1.13.zip"},
				{ID: "9691232", Filename: "Milltina_FTsetting_v1.2.1.zip"},
			}
			if !reflect.DeepEqual(res.Downloads, wantDownloads) {
				t.Errorf("Downloads = %+v, want %+v", res.Downloads, wantDownloads)
			}
			if !reflect.DeepEqual(res.ShortList, []string{"8740518", "9691232"}) {
				t.Errorf("ShortList = %+v", res.ShortList)
			}
			wantProducts := []ProductInfo{{Name: "Milltina", URL: "https://booth.pm/items/123"}}
			if !reflect.DeepEqual(res.Products, wantProducts) {
				t.Errorf("Products = %+v, want %+v", res.Products, wantProducts)
			}
			if !reflect.DeepEqual(res.Thumbnails, []string{"https://example.com/thumb.png"}) {
				t.Errorf("Thumbnails = %+v", res.Thumbnails)
			}
		})
	}
}

func TestOrderCrawlingLegacyAndCurrentWithProductFilter(t *testing.T) {
	htmlBody := `
	<div class="sheet sheet--p400 mobile:pt-[13px] mobile:px-16 mobile:pb-8">
	  <a href="https://example.com/shop">Shop</a>
	  <a href="https://booth.pm/items/123">Item</a>
	  <div class="legacy-list-item__center">
	    <div class="min-w-0 u-text-wrap"><b>legacy.zip</b></div>
	    <a class="nav-reverse" href="https://booth.pm/downloadables/100">Download</a>
	  </div>
	  <div class="mt-16 desktop:flex desktop:justify-between desktop:items-center">
	    <div class="min-w-0 break-words whitespace-pre-line">current.zip</div>
	    <div><div class="js-download-button" data-test="downloadable"
	              data-href="https://booth.pm/downloadables/200"></div></div>
	    <div class="js-download-button" data-test="other-downloads-button"></div>
	  </div>
	  <div class="legacy-list-item__center">
	    <div class="flex-[1]"><b>alternate.zip</b></div>
	    <a class="nav-reverse" href="https://booth.pm/downloadables/300">Download</a>
	  </div>
	</div>
	`

	cases := []struct {
		name     string
		filter   []string
		included bool
	}{
		{name: "no filter", filter: nil, included: true},
		{name: "matching filter", filter: []string{"123"}, included: true},
		{name: "non-matching filter", filter: []string{"456"}, included: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ParseOrderHTML(strings.NewReader(htmlBody), tc.filter)
			if err != nil {
				t.Fatalf("ParseOrderHTML: %v", err)
			}
			if tc.included {
				wantDownloads := []DownloadEntry{
					{ID: "100", Filename: "legacy.zip"},
					{ID: "200", Filename: "current.zip"},
					{ID: "300", Filename: "alternate.zip"},
				}
				if !reflect.DeepEqual(res.Downloads, wantDownloads) {
					t.Errorf("Downloads = %+v, want %+v", res.Downloads, wantDownloads)
				}
				if !reflect.DeepEqual(res.ShortList, []string{"100", "200", "300"}) {
					t.Errorf("ShortList = %+v", res.ShortList)
				}
				if !reflect.DeepEqual(res.Products, []ProductInfo{{Name: "Item", URL: "https://booth.pm/items/123"}}) {
					t.Errorf("Products = %+v", res.Products)
				}
			} else {
				if len(res.Downloads) != 0 || len(res.ShortList) != 0 || len(res.Products) != 0 {
					t.Errorf("expected empty result for non-matching filter, got %+v", res)
				}
			}
		})
	}
}

func TestCrawlingProductErrorsAndSuccess(t *testing.T) {
	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv404.Close()

	c := NewClient()
	if got := c.CrawlingProduct(context.Background(), srv404.URL); got != nil {
		t.Errorf("expected nil on 404, got %+v", got)
	}

	if got := c.CrawlingProduct(context.Background(), "http://127.0.0.1:1/unreachable"); got != nil {
		t.Errorf("expected nil on connection error, got %+v", got)
	}

	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<a class="flex gap-4 items-center no-underline preserve-half-leading !text-current typography-16 w-fit"><img src="https://icon.example/a.png" alt="MyShop"></a>`))
	}))
	defer srvOK.Close()

	got := c.CrawlingProduct(context.Background(), srvOK.URL)
	if got == nil || got.IconURL != "https://icon.example/a.png" || got.Name != "MyShop" {
		t.Errorf("CrawlingProduct = %+v, want MyShop", got)
	}
}

func TestDownloadItemStreamsToFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/downloadables/555" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("binary-payload"))
	}))
	defer srv.Close()

	c := NewClient()
	c.BaseURL = srv.URL

	dest := filepath.Join(t.TempDir(), "item.zip")
	if err := c.DownloadItem(context.Background(), "555", dest, "cookie"); err != nil {
		t.Fatalf("DownloadItem failed: %v", err)
	}
	data, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "binary-payload" {
		t.Errorf("downloaded content = %q, want binary-payload", string(data))
	}
}
