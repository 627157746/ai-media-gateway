package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Cooldowns carries the retry/backoff tuning. MaxAttempts caps how many
// accounts one request may try; ImageTimeout bounds a single upstream call.
type Cooldowns struct {
	MaxAttempts  int
	ImageTimeout time.Duration
}

type Config struct {
	MCPPublicOrigin string
	ListenAddr      string
	DBPath          string
	AdminToken      string
	MasterKey       string
	MaxBodyBytes    int64
	ImageTimeout    time.Duration
	HTTPTimeout     time.Duration
	LogRetention    time.Duration
	CORSOrigins     []string
	Cooldowns       Cooldowns
}

func Load() (Config, error) {
	var missing []string
	req := func(key string) string {
		v := os.Getenv(key)
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}
	var bad []string
	str := func(key, def string) string {
		if v := os.Getenv(key); v != "" {
			return v
		}
		return def
	}
	num := func(key string, def int) int {
		if v := os.Getenv(key); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				bad = append(bad, key)
				return def
			}
			return n
		}
		return def
	}
	dur := func(key string, def time.Duration) time.Duration {
		if v := os.Getenv(key); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				bad = append(bad, key)
				return def
			}
			return d
		}
		return def
	}

	cfg := Config{
		MCPPublicOrigin: os.Getenv("MCP_PUBLIC_ORIGIN"),
		ListenAddr:      str("LISTEN_ADDR", ":8090"),
		DBPath:          str("DB_PATH", "data/gateway.db"),
		AdminToken:      req("ADMIN_TOKEN"),
		MasterKey:       req("MASTER_KEY"),
		MaxBodyBytes:    int64(num("MAX_BODY_MB", 100)) << 20,
		ImageTimeout:    dur("IMAGE_TIMEOUT", 5*time.Minute),
		HTTPTimeout:     dur("HTTP_TIMEOUT", 5*time.Minute),
		LogRetention:    dur("LOG_RETENTION", 720*time.Hour),
		CORSOrigins:     list(str("CORS_ORIGINS", "*")),
		Cooldowns: Cooldowns{
			MaxAttempts:  num("MAX_ATTEMPTS", 0),
			ImageTimeout: dur("IMAGE_TIMEOUT", 5*time.Minute),
		},
	}
	if cfg.MCPPublicOrigin != "" {
		pub, err := url.Parse(cfg.MCPPublicOrigin)
		if err != nil || pub.Scheme != "https" || pub.Hostname() == "" || pub.User != nil || pub.RawQuery != "" || pub.Fragment != "" || (pub.Path != "" && pub.Path != "/") {
			return Config{}, fmt.Errorf("configure MCP_PUBLIC_ORIGIN as an HTTPS origin")
		}
		cfg.MCPPublicOrigin = "https://" + pub.Host
	}
	if len(missing) > 0 {
		return Config{}, fmt.Errorf("missing required env vars: %s", strings.Join(missing, ", "))
	}
	if len(bad) > 0 {
		return Config{}, fmt.Errorf("invalid env var values: %s", strings.Join(bad, ", "))
	}
	if dir := filepath.Dir(cfg.DBPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Config{}, fmt.Errorf("create DB dir %s: %w", dir, err)
		}
	}
	return cfg, nil
}

func list(v string) []string {
	parts := strings.Split(v, ",")
	out := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
