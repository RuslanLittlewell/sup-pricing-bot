package handler

import (
	"context"
	"fmt"
	"html"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/littlewell/price-tracker/internal/config"
	"github.com/littlewell/price-tracker/internal/telegram"
)

// notifyAdmins sends the text under key, formatted with args, to every ADMIN_TELEGRAM_IDS
// account in that account's bot language. String args are HTML-escaped here: names come
// from users, and a stray "<" would make Telegram reject the whole message.
func notifyAdmins(ctx context.Context, pool *pgxpool.Pool, tg *telegram.Client, cfg *config.Config, log zerolog.Logger, key string, args ...any) {
	for i, arg := range args {
		if s, ok := arg.(string); ok {
			args[i] = html.EscapeString(s)
		}
	}
	for _, adminID := range cfg.AdminTelegramIDs {
		text := fmt.Sprintf(tr(getTelegramLanguage(ctx, pool, adminID), key), args...)
		if err := tg.SendMessage(adminID, text); err != nil {
			log.Error().Err(err).Int64("admin_id", adminID).Str("message", key).Msg("failed to notify admin")
		}
	}
}

func notifyNewUser(ctx context.Context, pool *pgxpool.Pool, tg *telegram.Client, cfg *config.Config, log zerolog.Logger, user telegram.User) {
	name := user.FirstName
	if user.LastName != nil {
		name += " " + *user.LastName
	}
	if name = strings.TrimSpace(name); name == "" {
		name = "—"
	}
	username := "—"
	if user.Username != nil && *user.Username != "" {
		username = "@" + *user.Username
	}
	appLanguage := user.LanguageCode
	if appLanguage == "" {
		appLanguage = "—"
	}

	var total int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM telegram_links`).Scan(&total); err != nil {
		log.Error().Err(err).Msg("failed to count users for the new-user notification")
	}
	notifyAdmins(ctx, pool, tg, cfg, log, "admin_new_user", user.ID, name, username, user.ID, appLanguage, total)
}
