package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

const (
	DefaultMaxWorkers           = 2
	DefaultArchiveRetentionDays = 30
	DefaultChromeCDPURL         = "http://chrome:9222"
	DefaultPostgresPort         = 5432
	DefaultSyslogPort           = 514
)

type Config struct {
	RefreshInterval      int             `json:"refresh_interval"`
	ArchiveRetentionDays *int            `json:"archive_retention_days"`
	MaxWorkers           int             `json:"max_workers"`
	FBXOnly              bool            `json:"fbx_only"`
	DryRun               bool            `json:"dry_run"`
	ChromeCDPURL         string          `json:"chrome_cdp_url"`
	SeleniumURL          string          `json:"selenium_url,omitempty"`
	DiscordAPIURL        string          `json:"discord_api_url,omitempty"`
	DiscordBotToken      string          `json:"discord_bot_token"`
	GeminiAPIKey         string          `json:"gemini_api_key"`
	GeminiModelRaw       json.RawMessage `json:"gemini_model"`
	Postgres             PostgresConfig  `json:"postgres"`
	S3                   *S3Config       `json:"s3"`
	Logging              LoggingConfig   `json:"logging"`
}

type PostgresConfig struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	DBName   string `json:"dbname"`
	User     string `json:"user"`
	Password string `json:"password"`
	SSLMode  string `json:"sslmode,omitempty"`
}

type S3Config struct {
	EndpointURL     string `json:"endpoint_url"`
	BucketName      string `json:"bucket_name"`
	BucketAccessURL string `json:"bucket_access_url"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	Region          string `json:"region,omitempty"`
}

type LoggingConfig struct {
	Syslog SyslogConfig `json:"syslog"`
}

type SyslogConfig struct {
	Enabled bool            `json:"enabled"`
	Address string          `json:"address"`
	PortRaw json.RawMessage `json:"port"`
}

func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}
	return Parse(data)
}

func Parse(data []byte) (*Config, error) {
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config JSON: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) Validate() error {
	if c.RefreshInterval <= 0 {
		return fmt.Errorf("refresh_interval must be a positive integer, got %d", c.RefreshInterval)
	}
	if c.MaxWorkers <= 0 {
		c.MaxWorkers = DefaultMaxWorkers
	}
	if c.ArchiveRetentionDays == nil {
		d := DefaultArchiveRetentionDays
		c.ArchiveRetentionDays = &d
	}
	if c.Postgres.Port <= 0 {
		c.Postgres.Port = DefaultPostgresPort
	}
	if strings.TrimSpace(c.Postgres.Host) == "" {
		return fmt.Errorf("postgres.host is required")
	}
	if strings.TrimSpace(c.Postgres.DBName) == "" {
		return fmt.Errorf("postgres.dbname is required")
	}
	if strings.TrimSpace(c.Postgres.User) == "" {
		return fmt.Errorf("postgres.user is required")
	}
	if !c.DryRun && strings.TrimSpace(c.DiscordBotToken) == "" {
		return fmt.Errorf("discord_bot_token is required when dry_run is false")
	}
	return nil
}

func (c *Config) EffectiveArchiveRetentionDays() int {
	if c.ArchiveRetentionDays == nil {
		return DefaultArchiveRetentionDays
	}
	return *c.ArchiveRetentionDays
}

// EffectiveChromeCDPURL returns the configured Chrome CDP endpoint, falling back
// to the default compose address when omitted.
func (c *Config) EffectiveChromeCDPURL() (url string, usedFallback bool) {
	if trimmed := strings.TrimSpace(c.ChromeCDPURL); trimmed != "" {
		return trimmed, false
	}
	return DefaultChromeCDPURL, true
}

// EffectiveGemini returns the trimmed API key and model name only when both are
// present and gemini_model is a non-blank JSON string. Any missing, null, blank,
// or non-string gemini_model value disables Gemini summarization without error.
func (c *Config) EffectiveGemini() (apiKey string, model string, enabled bool) {
	apiKey = strings.TrimSpace(c.GeminiAPIKey)
	if apiKey == "" || len(c.GeminiModelRaw) == 0 {
		return "", "", false
	}
	var m string
	if err := json.Unmarshal(c.GeminiModelRaw, &m); err != nil {
		return "", "", false
	}
	m = strings.TrimSpace(m)
	if m == "" {
		return "", "", false
	}
	return apiKey, m, true
}

// Port resolves the syslog port, accepting either a JSON integer or numeric
// string, and defaulting to 514 when omitted.
func (s SyslogConfig) Port() (int, error) {
	if len(s.PortRaw) == 0 || string(s.PortRaw) == "null" {
		return DefaultSyslogPort, nil
	}
	var intPort int
	if err := json.Unmarshal(s.PortRaw, &intPort); err == nil {
		return intPort, nil
	}
	var strPort string
	if err := json.Unmarshal(s.PortRaw, &strPort); err == nil {
		p, err := strconv.Atoi(strings.TrimSpace(strPort))
		if err != nil {
			return 0, fmt.Errorf("invalid syslog port %q: %w", strPort, err)
		}
		return p, nil
	}
	return 0, fmt.Errorf("invalid syslog port %s", string(s.PortRaw))
}

func (p PostgresConfig) ConnString() string {
	sslMode := p.SSLMode
	if sslMode == "" {
		sslMode = "disable"
	}
	return fmt.Sprintf(
		"host=%s port=%d dbname=%s user=%s password=%s sslmode=%s",
		escapeConnValue(p.Host),
		p.Port,
		escapeConnValue(p.DBName),
		escapeConnValue(p.User),
		escapeConnValue(p.Password),
		escapeConnValue(sslMode),
	)
}

func escapeConnValue(v string) string {
	if v == "" {
		return "''"
	}
	needsQuote := false
	for _, r := range v {
		if r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\'' || r == '\\' {
			needsQuote = true
			break
		}
	}
	if !needsQuote {
		return v
	}
	escaped := strings.ReplaceAll(v, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `'`, `\'`)
	return "'" + escaped + "'"
}
