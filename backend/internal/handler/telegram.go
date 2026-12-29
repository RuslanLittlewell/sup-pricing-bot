package handler

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/littlewell/price-tracker/internal/config"
	"github.com/littlewell/price-tracker/internal/extractor"
	"github.com/littlewell/price-tracker/internal/proxypool"
	"github.com/littlewell/price-tracker/internal/renderer"
	"github.com/littlewell/price-tracker/internal/telegram"
)

func TelegramWebhook(pool *pgxpool.Pool, cfg *config.Config, tg *telegram.Client, log zerolog.Logger, rend *renderer.Renderer) http.HandlerFunc {
	secret := []byte(tg.WebhookSecret())
	return func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Telegram-Bot-Api-Secret-Token")), secret) != 1 {
			log.Warn().Msg("telegram webhook: missing or wrong secret token")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		var update telegram.Update
		if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}

		handled, err := handlePaymentUpdate(pool, cfg, tg, update, log)
		if err != nil {
			log.Error().Err(err).Int("update_id", update.UpdateID).Msg("failed to process payment update, asking telegram to resend it")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if handled {
			w.WriteHeader(http.StatusOK)
			return
		}

		// Telegram's webhook delivery isn't exactly-once — if it doesn't see our
		// acknowledgement in time (price extraction below can take 40+ seconds), or for
		// any other reason on its end, it resends the identical update_id. Recording it
		// here and bailing out on a duplicate is what actually guarantees a message is
		// only ever processed once; the immediate flush below just makes that redelivery
		// less likely in the first place; it isn't a substitute for this check.
		if update.UpdateID != 0 {
			tag, err := pool.Exec(r.Context(), `
				INSERT INTO telegram_processed_updates (update_id) VALUES ($1)
				ON CONFLICT DO NOTHING
			`, update.UpdateID)
			if err != nil {
				log.Error().Err(err).Int("update_id", update.UpdateID).Msg("failed to record telegram update id")
			} else if tag.RowsAffected() == 0 {
				log.Info().Int("update_id", update.UpdateID).Msg("ignoring duplicate telegram update (already processed)")
				w.WriteHeader(http.StatusOK)
				return
			}
		}

		// Acknowledge Telegram immediately and flush it over the wire before doing any
		// real work. Without an explicit flush, Go may buffer the response until the
		// handler returns — and price extraction below can take 40+ seconds (search
		// fallback). If Telegram doesn't see the 200 in time it retries the same update,
		// which is why a single message could otherwise be processed (and answered) twice.
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}

		if update.CallbackQuery != nil {
			callback := update.CallbackQuery
			_ = tg.AnswerCallbackQuery(callback.ID)

			ctx := context.Background()
			if strings.HasPrefix(callback.Data, "lang:") {
				lang := validBotLanguage(strings.TrimPrefix(callback.Data, "lang:"))
				_, created, err := ensureTelegramUser(ctx, pool, callback.From)
				if err != nil {
					log.Error().Err(err).Msg("failed to create telegram user")
					SendTelegramMessage(tg, callback.From.ID, tr(defaultBotLanguage, "account_prepare_failed"))
					return
				}
				if err := setTelegramLanguage(ctx, pool, callback.From.ID, lang); err != nil {
					log.Error().Err(err).Msg("failed to set telegram language")
				}
				chatID := callback.Message.Chat.ID
				if chatID == 0 {
					chatID = callback.From.ID
				}
				clearTelegramState(ctx, pool, chatID)
				sendMainMenu(tg, chatID, lang, tr(lang, "language_saved"))
				if created {
					log.Info().Int64("user_id", callback.From.ID).Msg("new telegram user")
					notifyNewUser(ctx, pool, tg, cfg, log, callback.From)
				}
				return
			}

			userID, err := getUserIDByTelegramID(ctx, pool, callback.From.ID)
			if err != nil {
				sendLanguageMenu(tg, callback.From.ID)
				return
			}
			lang := getTelegramLanguage(ctx, pool, callback.From.ID)

			chatID := callback.Message.Chat.ID
			if chatID == 0 {
				chatID = callback.From.ID
			}
			log.Info().Int64("user_id", callback.From.ID).Str("data", callback.Data).Msg("telegram callback")
			handleTelegramCallback(ctx, pool, tg, chatID, callback.Message.MessageID, userID, lang, callback.Data, log, rend, cfg)
			return
		}

		if update.Message == nil {
			return
		}

		text := update.Message.Text
		from := update.Message.From

		log.Info().Int64("user_id", from.ID).Str("text", text).Msg("telegram update")

		ctx := context.Background()
		userID, err := getUserIDByTelegramID(ctx, pool, from.ID)
		if err != nil {
			if strings.HasPrefix(text, "/start") || strings.HasPrefix(text, "/link") {
				handleStartAndLink(pool, tg, from, text, log)
				return
			}
			sendLanguageMenu(tg, from.ID)
			return
		}
		lang := getTelegramLanguage(ctx, pool, from.ID)

		switch {
		case text == "/start":
			clearTelegramState(ctx, pool, from.ID)
			sendLanguageMenu(tg, from.ID)
		case text == "/lang":
			clearTelegramState(ctx, pool, from.ID)
			sendLanguageMenu(tg, from.ID)
		case text == "/help":
			SendTelegramMessage(tg, from.ID, tr(lang, "help"))
		case text == "/terms":
			SendTelegramMessage(tg, from.ID, tr(lang, "terms"))
		case text == "/paysupport" || text == "/support":
			SendTelegramMessage(tg, from.ID, tr(lang, "paysupport"))
		case text == "/list" || strings.EqualFold(strings.TrimSpace(text), "посмотреть мои трекеры") || strings.EqualFold(strings.TrimSpace(text), "my trackers") || strings.EqualFold(strings.TrimSpace(text), "moje trackery"):
			handleListTrackers(ctx, pool, tg, from.ID, userID, lang, log)
		case strings.HasPrefix(text, "/add "):
			handleAddTracker(ctx, pool, tg, from.ID, userID, lang, text[5:], log, rend, cfg.ScraperCookies, cfg.ScraperProxy)
		case strings.HasPrefix(text, "/history "):
			handleTrackerHistory(ctx, pool, tg, from.ID, userID, lang, text[9:], log)
		// Persistent reply-keyboard taps arrive as plain messages carrying the button label.
		// They're matched here, before handleTrackerDialog, so tapping a bottom button is
		// global navigation that overrides any half-finished add-tracker dialog.
		case isButtonLabel(text, "button_new_tracker"):
			startNewTrackerFlow(ctx, pool, tg, from.ID, userID, lang, log)
		case isButtonLabel(text, "button_trackers"):
			clearTelegramState(ctx, pool, from.ID)
			handleListTrackers(ctx, pool, tg, from.ID, userID, lang, log)
		case isButtonLabel(text, "button_success_history"):
			clearTelegramState(ctx, pool, from.ID)
			handleSuccessfulTrackerHistory(ctx, pool, tg, from.ID, userID, lang, log)
		case isButtonLabel(text, "button_plans"):
			clearTelegramState(ctx, pool, from.ID)
			sendPlansMenu(ctx, pool, cfg, tg, from.ID, userID, lang, log)
		case isButtonLabel(text, "button_instruction"):
			SendTelegramMessage(tg, from.ID, tr(lang, "help"))
		case handleTrackerDialog(ctx, pool, tg, from.ID, userID, lang, text, log, rend, cfg):
			return
		default:
			SendTelegramMessage(tg, from.ID, tr(lang, "send_link_or_help"))
		}
	}
}

// handlePaymentUpdate processes the Telegram Stars updates and reports whether update was
// one. Unlike everything else in TelegramWebhook they are handled before Telegram gets its
// 200 and before the update_id is recorded: if saving a payment fails, the error response
// makes Telegram deliver it again instead of the user paying for nothing. Each handler is
// safe to run twice for the same update.
func handlePaymentUpdate(pool *pgxpool.Pool, cfg *config.Config, tg *telegram.Client, update telegram.Update, log zerolog.Logger) (handled bool, err error) {
	// Not the request's context: a dropped connection must not interrupt a payment.
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	switch {
	case update.PreCheckoutQuery != nil:
		answerPreCheckout(ctx, pool, cfg, tg, update.PreCheckoutQuery, log)
		return true, nil
	case update.Message != nil && update.Message.SuccessfulPayment != nil:
		return true, handleSuccessfulPayment(ctx, pool, cfg, tg, update.Message.From, update.Message.SuccessfulPayment, log)
	case update.Message != nil && update.Message.RefundedPayment != nil:
		return true, handleRefundedPayment(ctx, pool, tg, update.Message.RefundedPayment, log)
	case update.Subscription != nil:
		return true, handleSubscriptionUpdate(ctx, pool, cfg, update.Subscription, log)
	default:
		return false, nil
	}
}

// startNewTrackerFlow begins the "add a tracker" dialog: it clears any half-finished state,
// enforces the plan's tracker limit, records the awaiting_mode step, and asks price-vs-stock.
// Shared by the inline menu:new callback and the persistent keyboard's "New tracker" tap.
func startNewTrackerFlow(ctx context.Context, pool *pgxpool.Pool, tg *telegram.Client, chatID int64, userID, lang string, log zerolog.Logger) {
	clearTelegramState(ctx, pool, chatID)
	if !enforceTrackerLimit(ctx, pool, tg, chatID, userID, lang, log) {
		return
	}
	_, err := pool.Exec(ctx, `INSERT INTO telegram_states (telegram_id, user_id, step) VALUES ($1, $2, 'awaiting_mode')`, chatID, userID)
	if err != nil {
		log.Error().Err(err).Msg("failed to start new tracker flow")
		SendTelegramMessage(tg, chatID, tr(lang, "save_link_failed"))
		return
	}
	sendModeMenu(tg, chatID, lang, tr(lang, "choose_tracking_mode"))
}

func getUserIDByTelegramID(ctx context.Context, pool *pgxpool.Pool, telegramID int64) (string, error) {
	var userID string
	err := pool.QueryRow(ctx, `SELECT user_id FROM telegram_links WHERE telegram_id = $1`, telegramID).Scan(&userID)
	return userID, err
}

func getTelegramLanguage(ctx context.Context, pool *pgxpool.Pool, telegramID int64) string {
	var lang string
	err := pool.QueryRow(ctx, `SELECT COALESCE(language, 'en') FROM telegram_links WHERE telegram_id = $1`, telegramID).Scan(&lang)
	if err != nil {
		return defaultBotLanguage
	}
	return validBotLanguage(lang)
}

func setTelegramLanguage(ctx context.Context, pool *pgxpool.Pool, telegramID int64, lang string) error {
	_, err := pool.Exec(ctx, `UPDATE telegram_links SET language = $2 WHERE telegram_id = $1`, telegramID, validBotLanguage(lang))
	return err
}

func handleStartAndLink(pool *pgxpool.Pool, tg *telegram.Client, from telegram.User, text string, log zerolog.Logger) {
	if strings.HasPrefix(text, "/link ") || strings.HasPrefix(text, "/start link_") {
		code := ""
		if strings.HasPrefix(text, "/link ") {
			code = strings.TrimSpace(text[6:])
		} else {
			code = strings.TrimSpace(text[12:])
		}

		var userID string
		err := pool.QueryRow(context.Background(), `
			UPDATE telegram_link_codes
			SET expires_at = now() - interval '1 second'
			WHERE code = $1 AND expires_at > now()
			RETURNING user_id
		`, code).Scan(&userID)
		if err != nil {
			SendTelegramMessage(tg, from.ID, tr(defaultBotLanguage, "link_invalid"))
			return
		}

		_, err = pool.Exec(context.Background(), `
			INSERT INTO telegram_links (user_id, telegram_id, telegram_username)
			VALUES ($1, $2, $3)
			ON CONFLICT (user_id) DO UPDATE SET telegram_id = $2, telegram_username = $3
		`, userID, from.ID, from.Username)
		if err != nil {
			log.Error().Err(err).Msg("failed to link telegram")
			SendTelegramMessage(tg, from.ID, tr(defaultBotLanguage, "link_failed"))
			return
		}

		pool.Exec(context.Background(), `DELETE FROM telegram_link_codes WHERE code = $1`, code)
		SendTelegramMessage(tg, from.ID, tr(defaultBotLanguage, "link_success"))
		sendLanguageMenu(tg, from.ID)
		return
	}

	sendLanguageMenu(tg, from.ID)
}

func handleTelegramCallback(ctx context.Context, pool *pgxpool.Pool, tg *telegram.Client, chatID int64, messageID int, userID, lang, data string, log zerolog.Logger, rend *renderer.Renderer, cfg *config.Config) {
	switch {
	case data == "menu:list":
		clearTelegramState(ctx, pool, chatID)
		handleListTrackers(ctx, pool, tg, chatID, userID, lang, log)
	case data == "menu:success-history":
		clearTelegramState(ctx, pool, chatID)
		handleSuccessfulTrackerHistory(ctx, pool, tg, chatID, userID, lang, log)
	case data == "menu:back":
		clearTelegramState(ctx, pool, chatID)
		sendMainMenu(tg, chatID, lang, tr(lang, "menu_start"))
	case data == "menu:language":
		clearTelegramState(ctx, pool, chatID)
		sendLanguageMenu(tg, chatID)
	case data == "menu:plans":
		clearTelegramState(ctx, pool, chatID)
		sendPlansMenu(ctx, pool, cfg, tg, chatID, userID, lang, log)
	case strings.HasPrefix(data, "plan:"):
		SendTelegramMessage(tg, chatID, tr(lang, "plan_free_active"))
	case data == "activate_trial":
		activated, err := activateTrial(ctx, pool, userID)
		if err != nil {
			log.Error().Err(err).Str("user_id", userID).Msg("failed to activate trial")
			SendTelegramMessage(tg, chatID, tr(lang, "trial_activate_failed"))
			return
		}
		if !activated {
			key := "trial_already_used"
			if !hasUsedTrial(ctx, pool, userID) {
				key = "trial_not_needed"
			}
			SendTelegramMessage(tg, chatID, tr(lang, key))
			return
		}
		// Trial grants Basic-tier limits — bring the user's existing trackers onto the
		// (faster) Basic scan interval right away, not just newly-created ones.
		syncTrackerIntervalsToPlan(ctx, pool, userID, getPlanLimits(ctx, pool, userID).minIntervalMinutes)
		SendTelegramMessage(tg, chatID, tr(lang, "trial_activated"))
	case data == "menu:new":
		startNewTrackerFlow(ctx, pool, tg, chatID, userID, lang, log)
	case data == "mode:price":
		state, ok := getTelegramState(ctx, pool, chatID)
		if !ok || state.Step != "awaiting_mode" {
			sendMainMenu(tg, chatID, lang, tr(lang, "menu_stale"))
			return
		}
		if state.URL == "" {
			_, err := pool.Exec(ctx, `UPDATE telegram_states SET step = 'awaiting_url_price', updated_at = now() WHERE telegram_id = $1`, chatID)
			if err != nil {
				log.Error().Err(err).Msg("failed to switch telegram state to awaiting_url_price")
				SendTelegramMessage(tg, chatID, tr(lang, "save_link_failed"))
				return
			}
			sendBackMessage(tg, chatID, lang, tr(lang, "enter_link"))
			return
		}
		_, err := pool.Exec(ctx, `UPDATE telegram_states SET step = 'awaiting_price', updated_at = now() WHERE telegram_id = $1`, chatID)
		if err != nil {
			log.Error().Err(err).Msg("failed to switch telegram state to awaiting_price")
			SendTelegramMessage(tg, chatID, tr(lang, "save_link_failed"))
			return
		}
		sendBackMessage(tg, chatID, lang, tr(lang, "enter_price"))
	case data == "mode:stock":
		state, ok := getTelegramState(ctx, pool, chatID)
		if !ok || state.Step != "awaiting_mode" {
			sendMainMenu(tg, chatID, lang, tr(lang, "menu_stale"))
			return
		}
		if state.URL == "" {
			_, err := pool.Exec(ctx, `UPDATE telegram_states SET step = 'awaiting_url_stock', updated_at = now() WHERE telegram_id = $1`, chatID)
			if err != nil {
				log.Error().Err(err).Msg("failed to switch telegram state to awaiting_url_stock")
				SendTelegramMessage(tg, chatID, tr(lang, "save_link_failed"))
				return
			}
			sendBackMessage(tg, chatID, lang, tr(lang, "enter_link"))
			return
		}
		fetcher := extractor.NewPageFetcher(rend, cfg.ScraperCookies, cfg.ScraperProxy, proxypool.NewStore(pool))
		startStockTracking(ctx, pool, tg, chatID, userID, lang, state.URL, log, fetcher)
	case strings.HasPrefix(data, "size:"):
		state, ok := getTelegramState(ctx, pool, chatID)
		if !ok || state.Step != "awaiting_size" {
			sendMainMenu(tg, chatID, lang, tr(lang, "menu_stale"))
			return
		}
		idx, err := strconv.Atoi(strings.TrimPrefix(data, "size:"))
		if err != nil {
			sendMainMenu(tg, chatID, lang, tr(lang, "menu_unknown_button"))
			return
		}
		var selection sizeSelectionState
		if err := json.Unmarshal(state.Rule, &selection); err != nil || idx < 0 || idx >= len(selection.Variants) {
			sendMainMenu(tg, chatID, lang, tr(lang, "menu_stale"))
			return
		}
		createSizeTracker(ctx, pool, tg, chatID, userID, lang, state.URL, state.Title, selection, selection.Variants[idx], log)
	case data == "candidate:yes":
		state, ok := getTelegramState(ctx, pool, chatID)
		if !ok || (state.Step != "awaiting_confirm" && state.Step != "awaiting_found_price_confirm") {
			sendMainMenu(tg, chatID, lang, tr(lang, "menu_stale"))
			return
		}
		createTrackerFromState(ctx, pool, tg, chatID, userID, lang, state, log)
	case data == "candidate:no":
		state, ok := getTelegramState(ctx, pool, chatID)
		if !ok || (state.Step != "awaiting_confirm" && state.Step != "awaiting_found_price_confirm") {
			sendMainMenu(tg, chatID, lang, tr(lang, "menu_stale"))
			return
		}
		if state.Step == "awaiting_found_price_confirm" {
			clearTelegramState(ctx, pool, chatID)
			sendMainMenu(tg, chatID, lang, tr(lang, "menu_back"))
			return
		}
		sendNextPriceCandidate(ctx, pool, tg, chatID, userID, lang, state.URL, state.InitialPrice, state.Currency, state.CandidateIndex+1, log, rend,
			extractor.NewPageFetcher(rend, cfg.ScraperCookies, cfg.ScraperProxy, proxypool.NewStore(pool)))
	case strings.HasPrefix(data, "tracker:delete:"):
		trackerID := strings.TrimPrefix(data, "tracker:delete:")
		found, err := deleteTrackerRow(ctx, pool, userID, trackerID)
		if err != nil {
			SendTelegramMessage(tg, chatID, tr(lang, "tracker_delete_failed"))
			return
		}
		if !found {
			SendTelegramMessage(tg, chatID, tr(lang, "tracker_not_found"))
			return
		}
		// Just remove this tracker's own card instead of resending the whole list —
		// deleting one tracker shouldn't reprint every other tracker's card again.
		if messageID != 0 {
			if err := tg.DeleteMessage(chatID, messageID); err != nil {
				log.Warn().Err(err).Int("message_id", messageID).Msg("failed to delete tracker card message")
			}
		}
	case strings.HasPrefix(data, "tracker:complete:"):
		trackerID := strings.TrimPrefix(data, "tracker:complete:")
		tag, err := pool.Exec(ctx, `
			UPDATE trackers SET status = 'completed', completed_at = now(), updated_at = now()
			WHERE id::text = $1 AND user_id = $2 AND status = 'active'
		`, trackerID, userID)
		if err != nil {
			log.Error().Err(err).Str("tracker_id", trackerID).Msg("failed to complete tracker")
			SendTelegramMessage(tg, chatID, tr(lang, "tracker_complete_failed"))
			return
		}
		if tag.RowsAffected() == 0 {
			SendTelegramMessage(tg, chatID, tr(lang, "tracker_not_found"))
			return
		}
		if messageID != 0 {
			if err := tg.DeleteMessage(chatID, messageID); err != nil {
				log.Warn().Err(err).Int("message_id", messageID).Msg("failed to delete completed tracker notification")
			}
		}
		markup := makeInlineKeyboard([]inlineButton{button(tr(lang, "button_success_history"), "menu:success-history")})
		_ = tg.SendMessageWithMarkup(chatID, tr(lang, "tracker_added_to_history"), markup)
	case strings.HasPrefix(data, "tracker:check:"):
		// Button visibility is not authorization: old callbacks can be replayed after a
		// plan change, so the admin plan is always verified server-side.
		if getPlanLimits(ctx, pool, userID).code != "admin" {
			SendTelegramMessage(tg, chatID, tr(lang, "manual_check_admin_only"))
			return
		}
		trackerID := strings.TrimPrefix(data, "tracker:check:")
		tag, err := pool.Exec(ctx, `
			UPDATE trackers SET next_check_at = now(), manual_check_pending = true, updated_at = now()
			WHERE id::text LIKE $1 || '%' AND user_id = $2 AND status = 'active'
		`, trackerID, userID)
		if err != nil {
			log.Error().Err(err).Str("tracker_id", trackerID).Msg("failed to queue manual tracker check")
			SendTelegramMessage(tg, chatID, tr(lang, "manual_check_failed"))
			return
		}
		if tag.RowsAffected() == 0 {
			SendTelegramMessage(tg, chatID, tr(lang, "tracker_not_found"))
			return
		}
		SendTelegramMessage(tg, chatID, tr(lang, "manual_check_queued"))
	default:
		sendMainMenu(tg, chatID, lang, tr(lang, "menu_unknown_button"))
	}
}

// ensureTelegramUser returns the user behind a Telegram account, creating it on first
// contact. created is true for exactly one caller, even if two updates race.
func ensureTelegramUser(ctx context.Context, pool *pgxpool.Pool, from telegram.User) (userID string, created bool, err error) {
	if userID, err := getUserIDByTelegramID(ctx, pool, from.ID); err == nil {
		return userID, false, nil
	}

	userID = fmt.Sprintf("tg_%d", from.ID)
	name := from.FirstName
	if name == "" && from.Username != nil {
		name = *from.Username
	}
	email := fmt.Sprintf("%s@telegram.local", userID)

	// xmax is 0 only on a freshly inserted row, never on one ON CONFLICT updated.
	err = pool.QueryRow(ctx, `
		INSERT INTO "user" (id, name, email, email_verified)
		VALUES ($1, $2, $3, true)
		ON CONFLICT (id) DO UPDATE SET name = EXCLUDED.name
		RETURNING xmax = 0
	`, userID, name, email).Scan(&created)
	if err != nil {
		return "", false, err
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO telegram_links (user_id, telegram_id, telegram_username)
		VALUES ($1, $2, $3)
		ON CONFLICT (telegram_id) DO UPDATE SET user_id = $1, telegram_username = $3
	`, userID, from.ID, from.Username)
	if err != nil {
		return "", false, err
	}

	_, _ = pool.Exec(ctx, `
		INSERT INTO user_plans (user_id, plan_code)
		VALUES ($1, 'free')
		ON CONFLICT (user_id) DO NOTHING
	`, userID)

	return userID, created, nil
}
