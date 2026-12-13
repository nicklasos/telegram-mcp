package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
)

const (
	AppName    = "telegram-mcp"
	AppVersion = "0.1.0"
)

// Config holds all application configuration, read from the environment
// (and from the file named by ENV_FILE, default .env, if present).
type Config struct {
	AppEnv    string
	LogLevel  string
	LogFormat string

	DatabasePath string

	Host string
	Port string
	// PublicURL is where people reach the server, e.g. https://tg.example.com.
	// Cookies are marked Secure when it is https.
	PublicURL string
	// TrustProxy takes the client address from X-Real-IP (set by nginx).
	TrustProxy bool

	// EncryptionKey is the 32-byte AES-256 key that encrypts Telegram
	// sessions at rest. Set as base64 in ENCRYPTION_KEY.
	EncryptionKey []byte

	TelegramAppID   int
	TelegramAPIHash string

	// TelegramRPS and TelegramBurst limit Telegram API calls per account.
	TelegramRPS   float64
	TelegramBurst int
}

// Load reads configuration from the environment. It does not validate
// settings that only some commands need; call the Require* methods for that.
func Load() (*Config, error) {
	if path := os.Getenv("ENV_FILE"); path != "" {
		if err := godotenv.Load(path); err != nil {
			return nil, fmt.Errorf("load ENV_FILE %s: %w", path, err)
		}
	} else {
		_ = godotenv.Load() // a missing .env file is fine
	}

	cfg := &Config{
		AppEnv:          getEnv("APP_ENV", "development"),
		LogLevel:        getEnv("LOG_LEVEL", "info"),
		LogFormat:       getEnv("LOG_FORMAT", "text"),
		DatabasePath:    getEnv("DATABASE_PATH", "./data/telegram-mcp.db"),
		Host:            getEnv("HOST", "127.0.0.1"),
		Port:            getEnv("PORT", "8080"),
		TelegramAPIHash: os.Getenv("TELEGRAM_API_HASH"),
		TrustProxy:      os.Getenv("TRUST_PROXY") == "true",
	}
	cfg.PublicURL = strings.TrimRight(getEnv("PUBLIC_URL", "http://localhost:"+cfg.Port), "/")
	if u, err := url.Parse(cfg.PublicURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("PUBLIC_URL must be an http(s) URL, got %q", cfg.PublicURL)
	}

	var err error
	if raw := os.Getenv("TELEGRAM_APP_ID"); raw != "" {
		if cfg.TelegramAppID, err = strconv.Atoi(raw); err != nil {
			return nil, fmt.Errorf("TELEGRAM_APP_ID must be a number: %w", err)
		}
	}
	if cfg.TelegramRPS, err = strconv.ParseFloat(getEnv("TELEGRAM_RPS", "2"), 64); err != nil || cfg.TelegramRPS <= 0 {
		return nil, errors.New("TELEGRAM_RPS must be a positive number")
	}
	if cfg.TelegramBurst, err = strconv.Atoi(getEnv("TELEGRAM_BURST", "3")); err != nil || cfg.TelegramBurst < 1 {
		return nil, errors.New("TELEGRAM_BURST must be a positive whole number")
	}

	if raw := os.Getenv("ENCRYPTION_KEY"); raw != "" {
		key, err := base64.StdEncoding.DecodeString(raw)
		if err != nil {
			return nil, fmt.Errorf("ENCRYPTION_KEY is not valid base64: %w", err)
		}
		if len(key) != 32 {
			return nil, fmt.Errorf("ENCRYPTION_KEY must decode to 32 bytes, got %d", len(key))
		}
		cfg.EncryptionKey = key
	}
	return cfg, nil
}

// RequireEncryption checks the settings needed to read stored sessions.
func (c *Config) RequireEncryption() error {
	if len(c.EncryptionKey) == 0 {
		return errors.New("missing required setting: ENCRYPTION_KEY (generate with `make key`)")
	}
	return nil
}

// RequireTelegram checks the settings needed to talk to Telegram.
func (c *Config) RequireTelegram() error {
	var missing []string
	if c.TelegramAppID == 0 {
		missing = append(missing, "TELEGRAM_APP_ID")
	}
	if c.TelegramAPIHash == "" {
		missing = append(missing, "TELEGRAM_API_HASH")
	}
	if len(missing) > 0 {
		return errors.New("missing required settings (from my.telegram.org): " + strings.Join(missing, ", "))
	}
	return c.RequireEncryption()
}

// SecureCookies reports whether cookies should carry the Secure flag.
func (c *Config) SecureCookies() bool {
	return strings.HasPrefix(c.PublicURL, "https://")
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
