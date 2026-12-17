package config

import (
	"testing"
)

func TestParseMinimalValidConfig(t *testing.T) {
	raw := `{
		"refresh_interval": 600,
		"discord_bot_token": "tok",
		"postgres": {
			"host": "postgres",
			"dbname": "booth",
			"user": "booth_user",
			"password": "secret"
		}
	}`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.MaxWorkers != DefaultMaxWorkers {
		t.Errorf("MaxWorkers = %d, want %d", cfg.MaxWorkers, DefaultMaxWorkers)
	}
	if cfg.EffectiveArchiveRetentionDays() != DefaultArchiveRetentionDays {
		t.Errorf("ArchiveRetentionDays = %d, want %d", cfg.EffectiveArchiveRetentionDays(), DefaultArchiveRetentionDays)
	}
	if cfg.Postgres.Port != DefaultPostgresPort {
		t.Errorf("Postgres.Port = %d, want %d", cfg.Postgres.Port, DefaultPostgresPort)
	}
	cdp, fallback := cfg.EffectiveChromeCDPURL()
	if cdp != DefaultChromeCDPURL || !fallback {
		t.Errorf("EffectiveChromeCDPURL() = (%q, %v), want (%q, true)", cdp, fallback, DefaultChromeCDPURL)
	}
}

func TestArchiveRetentionDaysZeroDisablesPruning(t *testing.T) {
	raw := `{
		"refresh_interval": 60,
		"archive_retention_days": 0,
		"dry_run": true,
		"postgres": {"host": "db", "dbname": "booth", "user": "u"}
	}`
	cfg, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if got := cfg.EffectiveArchiveRetentionDays(); got != 0 {
		t.Fatalf("EffectiveArchiveRetentionDays = %d, want 0", got)
	}
}

func TestEffectiveGeminiValidation(t *testing.T) {
	invalidModels := []string{
		`null`,
		`""`,
		`"  \t"`,
		`123`,
		`false`,
		`[]`,
		`{}`,
	}
	for _, m := range invalidModels {
		raw := `{"refresh_interval": 60, "dry_run": true, "gemini_api_key": "k", "gemini_model": ` + m + `, "postgres": {"host": "db", "dbname": "booth", "user": "u"}}`
		cfg, err := Parse([]byte(raw))
		if err != nil {
			t.Fatalf("Parse(%s) unexpected error: %v", m, err)
		}
		if _, _, ok := cfg.EffectiveGemini(); ok {
			t.Errorf("EffectiveGemini(%s) enabled = true, want false", m)
		}
	}

	// Model without API key
	cfg, err := Parse([]byte(`{"refresh_interval": 60, "dry_run": true, "gemini_model": "gemini-2.5-flash", "postgres": {"host": "db", "dbname": "booth", "user": "u"}}`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if _, _, ok := cfg.EffectiveGemini(); ok {
		t.Errorf("Expected disabled when gemini_api_key is missing")
	}

	// Valid key + whitespace-padded model
	cfg, err = Parse([]byte(`{"refresh_interval": 60, "dry_run": true, "gemini_api_key": "test-key", "gemini_model": "  configured-model  ", "postgres": {"host": "db", "dbname": "booth", "user": "u"}}`))
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	key, model, ok := cfg.EffectiveGemini()
	if !ok || key != "test-key" || model != "configured-model" {
		t.Errorf("EffectiveGemini() = (%q, %q, %v), want (test-key, configured-model, true)", key, model, ok)
	}
}

func TestSyslogPortParsing(t *testing.T) {
	cases := []struct {
		raw     string
		want    int
		wantErr bool
	}{
		{raw: "", want: 514},
		{raw: "null", want: 514},
		{raw: "1514", want: 1514},
		{raw: `"2514"`, want: 2514},
		{raw: `"abc"`, wantErr: true},
		{raw: `true`, wantErr: true},
	}
	for _, tc := range cases {
		s := SyslogConfig{PortRaw: []byte(tc.raw)}
		got, err := s.Port()
		if (err != nil) != tc.wantErr {
			t.Errorf("Port(%s) err = %v, wantErr = %v", tc.raw, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("Port(%s) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}
