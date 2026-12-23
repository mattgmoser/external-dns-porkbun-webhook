// Command external-dns-porkbun-webhook is the entry point for the binary.
//
// Configuration is from environment variables:
//
//	PORKBUN_API_KEY            (required)  - Porkbun API key
//	PORKBUN_SECRET_API_KEY     (required)  - Porkbun secret API key
//	PORKBUN_DOMAIN             (required)  - the apex zone, e.g. "example.com"
//	WEBHOOK_LISTEN             (default "127.0.0.1:8888") - external-dns webhook server
//	OPS_LISTEN                 (default ":8080")  - healthz/readyz/metrics
//	DOMAIN_FILTER              (default = PORKBUN_DOMAIN, comma-separated for multiple)
//	DRY_RUN                    (default false)
//	MAX_DELETES                (default 0 = no limit) - most names one reconciliation may delete
//	CACHE_TTL                  (default "1m")     - cache for record retrieval
//	APPLY_TIMEOUT              (default "4m30s")  - longest write batch; keep it below ExternalDNS's deadline
//	LOG_LEVEL                  (default "info")
//	LOG_FORMAT                 (default "text", or "json")
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	log "github.com/sirupsen/logrus"
	"sigs.k8s.io/external-dns/endpoint"

	"github.com/mattgmoser/external-dns-porkbun-webhook/provider"
	"github.com/mattgmoser/external-dns-porkbun-webhook/webhook"
)

// Version is set at build time via -ldflags.
var Version = "dev"

func main() {
	if err := run(); err != nil {
		log.WithError(err).Fatal("fatal")
	}
}

func run() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	configureLogging(cfg)
	limitMemory("/sys/fs/cgroup/memory.max")

	log.WithFields(log.Fields{
		"version":       Version,
		"domain":        cfg.Domain,
		"domain_filter": cfg.DomainFilter,
		"dry_run":       cfg.DryRun,
		"max_deletes":   cfg.MaxDeletes,
		"apply_timeout": cfg.ApplyTimeout.String(),
		"webhook_addr":  cfg.WebhookListen,
		"ops_addr":      cfg.OpsListen,
		"cache_ttl":     cfg.CacheTTL.String(),
	}).Info("starting external-dns-porkbun-webhook")

	metrics := webhook.NewMetrics()
	prov, err := provider.New(provider.Config{
		APIKey:       cfg.APIKey,
		SecretAPIKey: cfg.SecretAPIKey,
		Domain:       cfg.Domain,
		DomainFilter: endpoint.NewDomainFilter(cfg.DomainFilter),
		DryRun:       cfg.DryRun,
		CacheTTL:     cfg.CacheTTL,
		MaxDeletes:   cfg.MaxDeletes,
		OnRequest:    metrics.ObservePorkbunRequest,
	})
	if err != nil {
		return fmt.Errorf("provider init: %w", err)
	}

	srv := webhook.New(webhook.Config{
		Provider:     prov,
		Addr:         cfg.WebhookListen,
		OpsAddr:      cfg.OpsListen,
		ApplyTimeout: cfg.ApplyTimeout,
		Metrics:      metrics,
	})

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	if err := srv.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	log.Info("shutdown complete")
	return nil
}

// limitMemory tells the garbage collector how much memory the container has.
// Otherwise the heap may grow to twice what is in use, and the kernel ends the
// process although it needed less. The rest is for what is not on Go's heap.
func limitMemory(cgroupFile string) {
	if os.Getenv("GOMEMLIMIT") != "" {
		return // the runtime has applied it
	}
	content, err := os.ReadFile(cgroupFile)
	if err != nil {
		return // not in a container
	}
	// "max" means no limit.
	if limit, err := strconv.ParseInt(strings.TrimSpace(string(content)), 10, 64); err == nil && limit > 0 {
		debug.SetMemoryLimit(limit / 6 * 5)
	}
}

// ----- config -----

type config struct {
	APIKey        string
	SecretAPIKey  string
	Domain        string
	DomainFilter  []string
	WebhookListen string
	OpsListen     string
	DryRun        bool
	MaxDeletes    int
	CacheTTL      time.Duration
	ApplyTimeout  time.Duration
	LogLevel      string
	LogFormat     string
}

func loadConfig() (*config, error) {
	c := &config{
		WebhookListen: getenv("WEBHOOK_LISTEN", "127.0.0.1:8888"),
		OpsListen:     getenv("OPS_LISTEN", ":8080"),
		LogLevel:      getenv("LOG_LEVEL", "info"),
		LogFormat:     getenv("LOG_FORMAT", "text"),
	}
	// A Secret made with --from-file or a plain echo often ends in a newline,
	// which Porkbun would reject as part of the key.
	c.APIKey = strings.TrimSpace(os.Getenv("PORKBUN_API_KEY"))
	c.SecretAPIKey = strings.TrimSpace(os.Getenv("PORKBUN_SECRET_API_KEY"))
	c.Domain = strings.TrimSpace(os.Getenv("PORKBUN_DOMAIN"))

	if c.APIKey == "" || c.SecretAPIKey == "" {
		return nil, fmt.Errorf("PORKBUN_API_KEY and PORKBUN_SECRET_API_KEY must be set")
	}
	if c.Domain == "" {
		return nil, fmt.Errorf("PORKBUN_DOMAIN must be set (apex zone, e.g. example.com)")
	}

	if df := os.Getenv("DOMAIN_FILTER"); df != "" {
		for _, f := range strings.Split(df, ",") {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			// ExternalDNS drops an entry that normalizes to nothing, such as "." or a
			// soft hyphen, and a filter without entries matches every name.
			if !endpoint.NewDomainFilter([]string{f}).IsConfigured() {
				return nil, fmt.Errorf("DOMAIN_FILTER entry %q contains no domain; remove it, or leave DOMAIN_FILTER unset to manage the whole zone", f)
			}
			c.DomainFilter = append(c.DomainFilter, f)
		}
		// An unset filter means the whole zone. One that was set but names
		// nothing, such as "," from a template joining empty values, was meant
		// to narrow the scope, so it must not silently widen it.
		if len(c.DomainFilter) == 0 {
			return nil, fmt.Errorf("DOMAIN_FILTER %q contains no domain; leave it unset to manage the whole zone", df)
		}
	}

	var err error
	c.DryRun, err = boolEnv("DRY_RUN", false)
	if err != nil {
		return nil, err
	}

	c.CacheTTL, err = durationEnv("CACHE_TTL", "1m")
	if err != nil {
		return nil, err
	}
	c.ApplyTimeout, err = durationEnv("APPLY_TIMEOUT", "4m30s")
	if err != nil {
		return nil, err
	}
	c.MaxDeletes, err = strconv.Atoi(strings.TrimSpace(getenv("MAX_DELETES", "0")))
	if err != nil || c.MaxDeletes < 0 {
		return nil, fmt.Errorf("MAX_DELETES must be a whole number, 0 for no limit, got %q", os.Getenv("MAX_DELETES"))
	}

	if _, err := log.ParseLevel(c.LogLevel); err != nil {
		return nil, fmt.Errorf("LOG_LEVEL %q: %w", c.LogLevel, err)
	}
	switch strings.ToLower(c.LogFormat) {
	case "text", "json":
		c.LogFormat = strings.ToLower(c.LogFormat)
	default:
		return nil, fmt.Errorf("LOG_FORMAT must be text or json, got %q", c.LogFormat)
	}
	return c, nil
}

func configureLogging(c *config) {
	if lvl, err := log.ParseLevel(c.LogLevel); err == nil {
		log.SetLevel(lvl)
	}
	switch strings.ToLower(c.LogFormat) {
	case "json":
		log.SetFormatter(&log.JSONFormatter{})
	default:
		log.SetFormatter(&log.TextFormatter{FullTimestamp: true})
	}
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func durationEnv(k, def string) (time.Duration, error) {
	d, err := time.ParseDuration(getenv(k, def))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", k, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s must not be negative", k)
	}
	return d, nil
}

func boolEnv(k string, def bool) (bool, error) {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(k)))
	if v == "" {
		return def, nil
	}
	switch v {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("%s must be a boolean, got %q", k, os.Getenv(k))
}
