package summary

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/genai"

	"github.com/Kuronatu/BoothChecker/internal/config"
)

type fakeGenerator struct {
	gotModel string
	resp     *genai.GenerateContentResponse
	err      error
}

func (f *fakeGenerator) GenerateContent(_ context.Context, model string, _ []*genai.Content, _ *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	f.gotModel = model
	return f.resp, f.err
}

func TestNewFromConfigValidation(t *testing.T) {
	invalidRaws := []json.RawMessage{
		nil,
		json.RawMessage(`null`),
		json.RawMessage(`""`),
		json.RawMessage(`"  \t"`),
		json.RawMessage(`123`),
		json.RawMessage(`false`),
		json.RawMessage(`[]`),
		json.RawMessage(`{}`),
	}

	for _, raw := range invalidRaws {
		called := false
		cfg := &config.Config{GeminiAPIKey: "test-key", GeminiModelRaw: raw}
		s, err := newFromConfigWithFactory(context.Background(), cfg, nil, func(context.Context, string) (contentGenerator, error) {
			called = true
			return &fakeGenerator{}, nil
		})
		if err != nil {
			t.Fatalf("unexpected error for %s: %v", string(raw), err)
		}
		if s != nil || called {
			t.Fatalf("expected disabled summary for model=%s, got s=%v called=%v", string(raw), s, called)
		}
	}

	// Model without API key
	called := false
	cfg := &config.Config{GeminiModelRaw: json.RawMessage(`"configured-model"`)}
	s, err := newFromConfigWithFactory(context.Background(), cfg, nil, func(context.Context, string) (contentGenerator, error) {
		called = true
		return &fakeGenerator{}, nil
	})
	if err != nil || s != nil || called {
		t.Fatalf("expected disabled summary without api key")
	}
}

func TestSummarizeSendsConfiguredModelAndTruncates(t *testing.T) {
	fg := &fakeGenerator{
		resp: &genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{Content: &genai.Content{Parts: []*genai.Part{{Text: "변경: Body.fbx"}}}},
			},
		},
	}
	var gotKey string
	cfg := &config.Config{
		GeminiAPIKey:   "test-key",
		GeminiModelRaw: json.RawMessage(`"  configured-model  "`),
	}
	s, err := newFromConfigWithFactory(context.Background(), cfg, nil, func(_ context.Context, key string) (contentGenerator, error) {
		gotKey = key
		return fg, nil
	})
	if err != nil || s == nil {
		t.Fatalf("expected enabled summary, err=%v", err)
	}
	if gotKey != "test-key" {
		t.Errorf("gotKey = %q, want test-key", gotKey)
	}
	if got := s.Summarize(context.Background(), "Body.fbx (Changed)"); got != "변경: Body.fbx" {
		t.Errorf("Summarize = %q, want 변경: Body.fbx", got)
	}
	if fg.gotModel != "configured-model" {
		t.Errorf("model = %q, want configured-model", fg.gotModel)
	}

	// Long Korean output gets truncated safely at 1021 runes + "..." (1024 total).
	fg.resp = &genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			{Content: &genai.Content{Parts: []*genai.Part{{Text: strings.Repeat("가", 1500)}}}},
		},
	}
	clipped := s.Summarize(context.Background(), "Body.fbx (Changed)")
	if utf8.RuneCountInString(clipped) != 1024 || !strings.HasSuffix(clipped, "...") {
		t.Errorf("unexpected clipped summary length=%d", utf8.RuneCountInString(clipped))
	}

	// API errors fail silently with empty string.
	fg.err = errors.New("quota exceeded")
	if got := s.Summarize(context.Background(), "Body.fbx (Changed)"); got != "" {
		t.Errorf("expected empty string on error, got %q", got)
	}
}
