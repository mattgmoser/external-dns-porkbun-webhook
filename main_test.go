package main

import (
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"
)

func setRequiredConfig(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"WEBHOOK_LISTEN", "OPS_LISTEN", "DOMAIN_FILTER", "DRY_RUN",
		"CACHE_TTL", "LOG_LEVEL", "LOG_FORMAT", "MAX_DELETES", "APPLY_TIMEOUT",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("PORKBUN_API_KEY", "key")
	t.Setenv("PORKBUN_SECRET_API_KEY", "secret")
	t.Setenv("PORKBUN_DOMAIN", "example.com")
}

func TestLoadConfigDefaults(t *testing.T) {
	setRequiredConfig(t)

	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WebhookListen != "127.0.0.1:8888" {
		t.Fatalf("WebhookListen = %q", cfg.WebhookListen)
	}
	if cfg.OpsListen != ":8080" || cfg.CacheTTL.String() != "1m0s" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.DryRun {
		t.Fatal("DryRun defaulted to true")
	}
	if cfg.MaxDeletes != 0 {
		t.Fatalf("MaxDeletes = %d, want no limit by default", cfg.MaxDeletes)
	}
	// The chart gives ExternalDNS five minutes in total. Leave the provider
	// about 20 seconds to finish the DNS name it is working on.
	if room := 5*time.Minute - cfg.ApplyTimeout; room < 25*time.Second || room > time.Minute {
		t.Fatalf("ApplyTimeout = %s leaves %s before ExternalDNS gives up", cfg.ApplyTimeout, room)
	}
}

func TestLoadConfigTrimsCredentials(t *testing.T) {
	setRequiredConfig(t)
	t.Setenv("PORKBUN_API_KEY", "key\n")
	t.Setenv("PORKBUN_SECRET_API_KEY", " secret\r\n")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIKey != "key" || cfg.SecretAPIKey != "secret" {
		t.Fatalf("credentials = %q and %q, want them trimmed", cfg.APIKey, cfg.SecretAPIKey)
	}
	t.Setenv("PORKBUN_API_KEY", "\n")
	if _, err := loadConfig(); err == nil {
		t.Fatal("a blank credential was accepted")
	}
}

func TestLoadConfigRejectsUnsafeOrInvalidValues(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		value   string
		wantErr string
	}{
		{name: "mistyped dry run", key: "DRY_RUN", value: "treu", wantErr: "DRY_RUN must be a boolean"},
		{name: "negative cache", key: "CACHE_TTL", value: "-1s", wantErr: "CACHE_TTL must not be negative"},
		{name: "negative apply timeout", key: "APPLY_TIMEOUT", value: "-1s", wantErr: "APPLY_TIMEOUT must not be negative"},
		{name: "negative delete limit", key: "MAX_DELETES", value: "-1", wantErr: "MAX_DELETES must be"},
		{name: "delete limit as a percentage", key: "MAX_DELETES", value: "10%", wantErr: "MAX_DELETES must be"},
		{name: "bad log level", key: "LOG_LEVEL", value: "verbose", wantErr: "LOG_LEVEL"},
		{name: "bad log format", key: "LOG_FORMAT", value: "yaml", wantErr: "LOG_FORMAT"},
		{name: "filter joined from nothing", key: "DOMAIN_FILTER", value: " , ", wantErr: "contains no domain"},
		{name: "filter that is only a dot", key: "DOMAIN_FILTER", value: ".", wantErr: `DOMAIN_FILTER entry "."`},
		{name: "filter that is invisible", key: "DOMAIN_FILTER", value: "\u00ad", wantErr: `DOMAIN_FILTER entry "\u00ad"`},
		{name: "one filter that names nothing", key: "DOMAIN_FILTER", value: "a.example.com,.", wantErr: `DOMAIN_FILTER entry "."`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setRequiredConfig(t)
			t.Setenv(tt.key, tt.value)
			_, err := loadConfig()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("loadConfig() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadConfigAcceptsAFilterForSubdomainsOnly(t *testing.T) {
	setRequiredConfig(t)
	t.Setenv("DOMAIN_FILTER", ".sub.example.com, app.example.com,")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{".sub.example.com", "app.example.com"}; !slices.Equal(cfg.DomainFilter, want) {
		t.Fatalf("DomainFilter = %q, want %q", cfg.DomainFilter, want)
	}
}

func TestLoadConfigRequiresCredentialsAndDomain(t *testing.T) {
	t.Setenv("PORKBUN_API_KEY", "")
	t.Setenv("PORKBUN_SECRET_API_KEY", "")
	t.Setenv("PORKBUN_DOMAIN", "")

	if _, err := loadConfig(); err == nil {
		t.Fatal("loadConfig() succeeded without required configuration")
	}
}

func TestLimitMemory(t *testing.T) {
	before := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(before) })
	for _, tt := range []struct {
		title, content, env string
		want                int64
	}{
		{title: "the chart's limit", content: "100663296\n", want: 80 << 20},
		{title: "no limit", content: "max\n", want: math.MaxInt64},
		{title: "set by the user", content: "100663296\n", env: "50MiB", want: math.MaxInt64},
		{title: "not in a container", want: math.MaxInt64},
	} {
		t.Run(tt.title, func(t *testing.T) {
			t.Setenv("GOMEMLIMIT", tt.env)
			debug.SetMemoryLimit(math.MaxInt64)
			file := filepath.Join(t.TempDir(), "memory.max")
			if tt.content != "" {
				if err := os.WriteFile(file, []byte(tt.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			limitMemory(file)
			if got := debug.SetMemoryLimit(-1); got != tt.want {
				t.Errorf("limit = %d, want %d", got, tt.want)
			}
		})
	}
}
