package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/rs/zerolog"

	"github.com/littlewell/price-tracker/internal/config"
	"github.com/littlewell/price-tracker/internal/db"
	"github.com/littlewell/price-tracker/internal/extractor"
	"github.com/littlewell/price-tracker/internal/handler"
	"github.com/littlewell/price-tracker/internal/proxypool"
	"github.com/littlewell/price-tracker/internal/renderer"
	"github.com/littlewell/price-tracker/internal/telegram"
)

var botCommands = map[string][]telegram.BotCommand{
	"en": {
		{Command: "start", Description: "Start the bot / choose language"},
		{Command: "list", Description: "Show your trackers"},
		{Command: "add", Description: "Add a tracker by link"},
		{Command: "history", Description: "Show price history"},
		{Command: "lang", Description: "Change language"},
		{Command: "help", Description: "How to use the bot"},
		{Command: "paysupport", Description: "Payment support"},
		{Command: "terms", Description: "Terms of the paid plans"},
	},
	"ru": {
		{Command: "start", Description: "Запустить бота / выбрать язык"},
		{Command: "list", Description: "Список трекеров"},
		{Command: "add", Description: "Добавить трекер по ссылке"},
		{Command: "history", Description: "История изменения цены"},
		{Command: "lang", Description: "Сменить язык"},
		{Command: "help", Description: "Как пользоваться ботом"},
		{Command: "paysupport", Description: "Поддержка по оплате"},
		{Command: "terms", Description: "Условия платных тарифов"},
	},
	"pl": {
		{Command: "start", Description: "Uruchom bota / wybierz język"},
		{Command: "list", Description: "Lista trackerów"},
		{Command: "add", Description: "Dodaj tracker po linku"},
		{Command: "history", Description: "Historia zmian ceny"},
		{Command: "lang", Description: "Zmień język"},
		{Command: "help", Description: "Jak korzystać z bota"},
		{Command: "paysupport", Description: "Pomoc w sprawie płatności"},
		{Command: "terms", Description: "Warunki płatnych planów"},
	},
}

// registerWebhook retries until Telegram accepts the webhook. The handler rejects updates
// without the secret token this call sets, so the bot stays silent until it succeeds;
// updates rejected meanwhile are resent by Telegram.
func registerWebhook(tg *telegram.Client, url string, log zerolog.Logger) {
	for delay := 2 * time.Second; ; delay = min(delay*2, time.Minute) {
		err := tg.SetWebhook(url)
		if err == nil {
			log.Info().Str("url", url).Msg("telegram webhook configured")
			return
		}
		log.Error().Err(err).Str("url", url).Dur("retry_in", delay).Msg("failed to set telegram webhook")
		time.Sleep(delay)
	}
}

func main() {
	log := zerolog.New(zerolog.ConsoleWriter{Out: os.Stdout, TimeFormat: time.RFC3339}).
		With().Timestamp().Logger()

	cfg := config.Load()

	tg := telegram.NewClient(cfg.TelegramToken)

	if botInfo, err := tg.GetMe(); err == nil {
		log.Info().Str("bot", botInfo.FirstName).Int64("id", botInfo.ID).Msg("telegram bot connected")
	} else {
		log.Warn().Err(err).Msg("telegram bot connection failed (set TELEGRAM_BOT_TOKEN)")
	}
	if cfg.TelegramWebhook != "" {
		go registerWebhook(tg, cfg.TelegramWebhook, log)
	}
	if len(cfg.AdminTelegramIDs) == 0 {
		log.Warn().Msg("admin notifications disabled: set ADMIN_TELEGRAM_IDS")
	}

	if err := tg.SetMyCommands(botCommands["en"], ""); err != nil {
		log.Warn().Err(err).Msg("failed to set default telegram bot commands")
	}
	for langCode, commands := range botCommands {
		if err := tg.SetMyCommands(commands, langCode); err != nil {
			log.Warn().Err(err).Str("lang", langCode).Msg("failed to set telegram bot commands")
		}
	}

	rend, err := renderer.New(cfg.ScraperCookies, cfg.ScraperProxy)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to start headless browser")
	}
	defer rend.Close()

	log.Info().Str("env", cfg.Env).Int("port", cfg.Port).Msg("starting api server")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := db.ConnectPool(ctx, cfg.DatabaseURL, log)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to connect to database")
	}
	defer pool.Close()

	if err := db.RunMigrations(ctx, pool, log); err != nil {
		log.Fatal().Err(err).Msg("failed to run migrations")
	}

	// The API has its own profile namespace (it renders pages while a user adds a tracker),
	// so it cleans up after itself the same way the worker does.
	janitorCtx, stopJanitor := context.WithCancel(context.Background())
	defer stopJanitor()
	go rend.RunProfileJanitor(janitorCtx, func(ctx context.Context) ([]string, error) {
		return db.ActiveTrackerURLs(ctx, pool)
	}, log)
	// Renders go out through each domain's residential exit, like the HTTP tiers.
	rend.UseProxyPool(proxypool.NewStore(pool))
	pageFetcher := extractor.NewPageFetcher(rend, cfg.ScraperCookies, cfg.ScraperProxy, proxypool.NewStore(pool))

	r := chi.NewRouter()
	r.Use(chimw.RequestID)
	r.Use(chimw.RealIP)
	r.Use(handler.Logger(log))
	r.Use(chimw.Recoverer)
	r.Use(handler.Cors(cfg.CORSOrigin))
	r.Use(handler.Timeout(30 * time.Second))

	r.Get("/livez", handler.Livez)
	r.Get("/healthz", handler.Healthz(pool))

	r.Route("/api", func(r chi.Router) {
		r.Use(handler.RateLimit())

		// Telegram webhook, authenticated by the secret token set in registerWebhook
		r.Post("/telegram/webhook", handler.TelegramWebhook(pool, cfg, tg, log, rend))

		// Local admin dashboard (admin/) — reachable remotely without an SSH tunnel,
		// authenticated via HTTP Basic Auth instead of a session cookie.
		r.Route("/admin", func(r chi.Router) {
			r.Use(handler.AdminCors())
			r.Use(handler.AdminAuth(cfg.AdminUsername, cfg.AdminPassword))
			r.Get("/users", handler.AdminUsers(pool, log))
			r.Get("/users/{id}/trackers", handler.AdminUserTrackers(pool, log))
			r.Get("/trackers", handler.AdminTrackers(pool, log))
			r.Get("/status", handler.AdminStatus(pool, log))
			r.Delete("/trackers/failed/{kind}/{id}", handler.AdminDeleteFailedTracker(pool, log))
			r.Post("/trackers/{id}/recheck", handler.AdminRecheckTracker(pool, log))
			r.Get("/proxies", handler.AdminProxies(pool, log))
			r.Post("/proxies", handler.AdminAddProxies(pool, log))
			r.Post("/proxies/{id}/check", handler.AdminCheckProxy(pool, log))
			r.Post("/proxies/recheck", handler.AdminRecheckDeadProxies(pool, log))
			r.Delete("/proxies/dead", handler.AdminDeleteDeadProxies(pool, log))
			r.Post("/playground/run", handler.AdminPlayground(pool, rend, pageFetcher))
		})
	})

	srv := &http.Server{
		Addr:         fmt.Sprintf(":%d", cfg.Port),
		Handler:      r,
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	go func() {
		log.Info().Str("addr", srv.Addr).Msg("api server listening")
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal().Err(err).Msg("server error")
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Info().Msg("shutting down server...")
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Fatal().Err(err).Msg("server forced to shutdown")
	}
	log.Info().Msg("server stopped")
}
