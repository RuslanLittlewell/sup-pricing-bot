package config

import (
	"os"
	"strconv"
	"strings"
)

type Config struct {
	Env             string
	Port            int
	DatabaseURL     string
	TelegramToken   string
	TelegramWebhook string
	BotUsername     string
	AdminToken      string
	AdminUsername   string
	AdminPassword   string
	SessionSecret   string
	ScraperCookies  string
	ScraperProxy    string

	AppName    string
	AppURL     string
	CORSOrigin string

	// AdminTelegramIDs are the Telegram accounts told about new users and payment problems.
	AdminTelegramIDs []int64

	// Prices of a 30-day subscription, in Telegram Stars.
	StarsPriceBasic int
	StarsPricePro   int

	// PhoneProxyAddress and PhoneProxyPassword describe the owner's Android phone acting as
	// a residential proxy (phone-proxy/). An empty password means there is no phone.
	PhoneProxyAddress  string
	PhoneProxyPassword string
}

func Load() *Config {
	cfg := &Config{
		Env:             getEnv("ENV", "development"),
		Port:            getEnvInt("PORT", 8080),
		DatabaseURL:     getEnv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/price_tracker?sslmode=disable"),
		TelegramToken:   getEnv("TELEGRAM_BOT_TOKEN", ""),
		TelegramWebhook: getEnv("TELEGRAM_WEBHOOK_URL", ""),
		BotUsername:     getEnv("BOT_USERNAME", ""),
		AdminToken:      getEnv("ADMIN_TOKEN", "admin-secret"),
		AdminUsername:   getEnv("ADMIN_USERNAME", ""),
		AdminPassword:   getEnv("ADMIN_PASSWORD", ""),
		SessionSecret:   getEnv("SESSION_SECRET", "change-me-in-production"),
		ScraperCookies:  getEnv("SCRAPER_COOKIES_FILE", ""),
		ScraperProxy:    getEnv("SCRAPER_PROXY_URL", ""),
		AppName:         getEnv("APP_NAME", "Price Tracker"),
		AppURL:          getEnv("APP_URL", "http://localhost:3000"),
		CORSOrigin:      getEnv("CORS_ORIGIN", "http://localhost:3000"),

		AdminTelegramIDs: getEnvInt64List("ADMIN_TELEGRAM_IDS"),

		StarsPriceBasic: getEnvInt("STARS_PRICE_BASIC", 250),
		StarsPricePro:   getEnvInt("STARS_PRICE_PRO", 500),

		PhoneProxyAddress:  getEnv("PHONE_PROXY_ADDRESS", "phone-gateway:1080"),
		PhoneProxyPassword: getEnv("PHONE_PROXY_PASSWORD", ""),
	}
	return cfg
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if i, err := strconv.Atoi(v); err == nil {
			return i
		}
	}
	return fallback
}

// getEnvInt64List parses a comma-separated list of integers, skipping entries that aren't.
func getEnvInt64List(key string) []int64 {
	var out []int64
	for _, part := range strings.Split(os.Getenv(key), ",") {
		if i, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil {
			out = append(out, i)
		}
	}
	return out
}
