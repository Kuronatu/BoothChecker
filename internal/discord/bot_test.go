package discord

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bwmarrin/discordgo"

	"github.com/Kuronatu/BoothChecker/internal/booth"
)

func restErr(status int) error {
	return &discordgo.RESTError{
		Response: &http.Response{StatusCode: status},
	}
}

func TestClassifyDiscordError(t *testing.T) {
	for _, code := range []int{400, 403, 404} {
		if got := ClassifyDiscordError(restErr(code)); got != DeliveryRejected {
			t.Errorf("status %d -> %q, want %q", code, got, DeliveryRejected)
		}
	}
	for _, err := range []error{restErr(429), restErr(500), restErr(503), errors.New("network timeout")} {
		if got := ClassifyDiscordError(err); got != DeliveryFailed {
			t.Errorf("err %v -> %q, want %q", err, got, DeliveryFailed)
		}
	}
}

func TestClipField(t *testing.T) {
	t.Run("fits limit at line boundary", func(t *testing.T) {
		var names []string
		for i := 0; i < 60; i++ {
			names = append(names, fmt.Sprintf("Outfit_for_Avatar%02d_v1.2.3.zip", i))
		}
		clipped := ClipField(strings.Join(names, "\n"), EmbedFieldLimit)
		if utf8.RuneCountInString(clipped) > EmbedFieldLimit {
			t.Fatalf("clipped length %d exceeds limit %d", utf8.RuneCountInString(clipped), EmbedFieldLimit)
		}
		lines := strings.Split(clipped, "\n")
		keptCount := len(lines) - 1
		for i := 0; i < keptCount; i++ {
			if lines[i] != names[i] {
				t.Fatalf("line %d = %q, want %q", i, lines[i], names[i])
			}
		}
		wantLast := fmt.Sprintf("… 외 %d개", 60-keptCount)
		if lines[len(lines)-1] != wantLast {
			t.Fatalf("last line = %q, want %q", lines[len(lines)-1], wantLast)
		}
	})

	t.Run("leaves short values alone", func(t *testing.T) {
		if got := ClipField("a\nb", EmbedFieldLimit); got != "a\nb" {
			t.Fatalf("got %q, want a\\nb", got)
		}
	})

	t.Run("handles single oversized line", func(t *testing.T) {
		clipped := ClipField(strings.Repeat("x", 5000), EmbedFieldLimit)
		if utf8.RuneCountInString(clipped) > EmbedFieldLimit {
			t.Fatalf("exceeds limit: %d", utf8.RuneCountInString(clipped))
		}
		if clipped != "… 외 1개" {
			t.Fatalf("got %q, want … 외 1개", clipped)
		}
	})
}

func TestBuildUpdateEmbedLimitsAndAuthor(t *testing.T) {
	now := time.Date(2026, 12, 17, 9, 30, 0, 0, time.FixedZone("KST", 9*3600))

	// Omits unknown author
	e1 := BuildUpdateEmbed(UpdateMessage{
		Name:             "Item",
		URL:              "https://booth.pm/ja/items/1",
		ThumbURL:         "https://thumb",
		ItemNumber:       "1",
		DownloadNameList: "a.zip",
		NumberShow:       true,
		ChangelogShow:    true,
	}, now)
	if e1.Author != nil {
		t.Fatalf("expected nil Author, got %+v", e1.Author)
	}

	// Includes known author with trailing space matching legacy format
	e2 := BuildUpdateEmbed(UpdateMessage{
		Name:             strings.Repeat("가", 300),
		URL:              "https://booth.pm/ja/items/1",
		ThumbURL:         "https://thumb",
		ItemNumber:       "1",
		DownloadNameList: "a.zip",
		Author:           &booth.AuthorInfo{IconURL: "https://icon", Name: "Shop"},
		NumberShow:       true,
		ChangelogShow:    true,
	}, now)
	if e2.Author == nil || e2.Author.Name != "Shop " || e2.Author.IconURL != "https://icon" {
		t.Fatalf("unexpected author: %+v", e2.Author)
	}
	if utf8.RuneCountInString(e2.Title) != EmbedTitleLimit {
		t.Fatalf("title rune count = %d, want %d", utf8.RuneCountInString(e2.Title), EmbedTitleLimit)
	}

	// Oversized file list fits Discord limit
	var names []string
	for i := 0; i < 60; i++ {
		names = append(names, fmt.Sprintf("Outfit_for_Avatar%02d_v1.2.3.zip", i))
	}
	e3 := BuildUpdateEmbed(UpdateMessage{
		Name:             "Item",
		URL:              "https://booth.pm/ja/items/1",
		ThumbURL:         "https://thumb",
		ItemNumber:       "1",
		DownloadNameList: strings.Join(names, "\n"),
		NumberShow:       true,
		ChangelogShow:    true,
	}, now)
	for _, f := range e3.Fields {
		if utf8.RuneCountInString(f.Value) > EmbedFieldLimit {
			t.Fatalf("field %s length %d exceeds %d", f.Name, utf8.RuneCountInString(f.Value), EmbedFieldLimit)
		}
	}
}
