package handler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/littlewell/price-tracker/internal/config"
	"github.com/littlewell/price-tracker/internal/telegram"
)

// Paid plans are 30-day Telegram Stars subscriptions. Telegram charges and renews them on
// its own; the bot learns about it from updates: pre_checkout_query asks for permission to
// charge, successful_payment reports each charge (first and renewals), refunded_payment a
// refund, and subscription a cancelled, re-enabled or failed renewal.

// starsPayloadPrefix + plan code is the invoice payload. It names only the plan: the payer
// is whoever Telegram says paid, since invoice links can be forwarded.
const starsPayloadPrefix = "stars_sub:"

// planRank orders plans by what they include, so a payment never replaces a better plan.
var planRank = map[string]int{"free": 0, "trial": 1, "basic": 2, "pro": 3, "admin": 4}

func starsPrice(cfg *config.Config, planCode string) (int, bool) {
	switch planCode {
	case "basic":
		return cfg.StarsPriceBasic, true
	case "pro":
		return cfg.StarsPricePro, true
	default:
		return 0, false
	}
}

func planFromPayload(cfg *config.Config, payload string) (string, bool) {
	planCode, ok := strings.CutPrefix(payload, starsPayloadPrefix)
	if !ok {
		return "", false
	}
	_, ok = starsPrice(cfg, planCode)
	return planCode, ok
}

func starsInvoiceLink(tg *telegram.Client, lang, planCode string, stars int) (string, error) {
	description := tr(lang, "plan_"+planCode+"_trackers") + ". " + tr(lang, "plan_"+planCode+"_frequency") + "."
	return tg.CreateStarsSubscriptionLink("SurPrice "+tr(lang, "plan_"+planCode+"_name"), description,
		starsPayloadPrefix+planCode, stars)
}

// subscription is the user_plans row, i.e. the stored plan rather than the effective one
// (see getPlanLimits).
type subscription struct {
	planCode  string
	status    string
	expiresAt *time.Time
	chargeID  string
}

func (s subscription) active() bool {
	return s.expiresAt == nil || s.expiresAt.After(time.Now())
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func getSubscription(ctx context.Context, q rowQuerier, userID string, forUpdate bool) (subscription, error) {
	sql := `SELECT plan_code, status, expires_at, COALESCE(stars_charge_id, '') FROM user_plans WHERE user_id = $1`
	if forUpdate {
		sql += ` FOR UPDATE`
	}
	var s subscription
	err := q.QueryRow(ctx, sql, userID).Scan(&s.planCode, &s.status, &s.expiresAt, &s.chargeID)
	if errors.Is(err, pgx.ErrNoRows) {
		return subscription{planCode: "free", status: "active"}, nil
	}
	return s, err
}

// answerPreCheckout is the last chance to refuse a payment before the user is charged.
func answerPreCheckout(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, tg *telegram.Client, query *telegram.PreCheckoutQuery, log zerolog.Logger) {
	problemKey := preCheckoutProblem(ctx, pool, cfg, query, log)
	problem := ""
	if problemKey != "" {
		lang := validBotLanguage(query.From.LanguageCode)
		if _, err := getUserIDByTelegramID(ctx, pool, query.From.ID); err == nil {
			lang = getTelegramLanguage(ctx, pool, query.From.ID)
		}
		problem = tr(lang, problemKey)
	}
	if err := tg.AnswerPreCheckoutQuery(query.ID, problem); err != nil {
		log.Error().Err(err).Int64("telegram_id", query.From.ID).Msg("failed to answer pre-checkout query")
	}
}

// preCheckoutProblem returns the text key of the reason to decline the payment, or "".
func preCheckoutProblem(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, query *telegram.PreCheckoutQuery, log zerolog.Logger) string {
	planCode, ok := planFromPayload(cfg, query.InvoicePayload)
	if !ok || query.Currency != telegram.StarsCurrency {
		log.Warn().Str("payload", query.InvoicePayload).Str("currency", query.Currency).Msg("pre-checkout for an unknown invoice")
		return "payment_outdated"
	}

	current := subscription{planCode: "free"}
	userID, err := getUserIDByTelegramID(ctx, pool, query.From.ID)
	if err == nil {
		current, err = getSubscription(ctx, pool, userID, false)
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		log.Error().Err(err).Int64("telegram_id", query.From.ID).Msg("pre-checkout: failed to read the current plan")
		return "payment_unavailable"
	}

	// The last day is let through: Telegram's docs don't say whether a renewal, which falls
	// right on the expiry, is preceded by a pre-checkout query, and declining one would end
	// a paying customer's subscription.
	endsSoon := current.expiresAt != nil && time.Until(*current.expiresAt) < 24*time.Hour
	if !endsSoon && planRank[current.planCode] >= planRank[planCode] {
		return "payment_already_active"
	}

	// Invoice links never expire, so an old one may carry an old price. A running
	// subscription, though, keeps renewing at the price it was bought for.
	price, _ := starsPrice(cfg, planCode)
	if query.TotalAmount != price && (current.planCode != planCode || current.chargeID == "") {
		return "payment_outdated"
	}
	return ""
}

// handleSuccessfulPayment gives the user what they paid for. An error means nothing was
// saved and Telegram should deliver the update again.
func handleSuccessfulPayment(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, tg *telegram.Client, from telegram.User, payment *telegram.SuccessfulPayment, log zerolog.Logger) error {
	log = log.With().Int64("telegram_id", from.ID).Str("charge_id", payment.TelegramPaymentChargeID).
		Str("payload", payment.InvoicePayload).Int("stars", payment.TotalAmount).Logger()

	planCode, ok := planFromPayload(cfg, payment.InvoicePayload)
	if !ok {
		// Redelivery wouldn't help, so don't ask for it; someone has to look at this one.
		log.Error().Msg("stars payment for an unknown plan")
		notifyAdmins(ctx, pool, tg, cfg, log, "admin_payment_problem", payment.InvoicePayload, payment.TotalAmount, from.ID, payment.TelegramPaymentChargeID)
		return nil
	}

	// An invoice link can be opened by someone who has never started the bot.
	userID, created, err := ensureTelegramUser(ctx, pool, from)
	if err != nil {
		return fmt.Errorf("prepare user: %w", err)
	}
	if created {
		if err := setTelegramLanguage(ctx, pool, from.ID, from.LanguageCode); err != nil {
			log.Error().Err(err).Msg("failed to set telegram language")
		}
		notifyNewUser(ctx, pool, tg, cfg, log, from)
	}

	result, err := applyStarPayment(ctx, pool, userID, from.ID, planCode, payment)
	if err != nil {
		return err
	}
	if result.duplicate {
		log.Info().Msg("stars payment already processed")
		return nil
	}
	log.Info().Str("plan", planCode).Time("expires_at", result.expiresAt).Bool("renewal", result.renewal).Msg("stars payment processed")

	if result.cancelChargeID != "" {
		if err := tg.CancelStarsSubscription(from.ID, result.cancelChargeID); err != nil {
			log.Warn().Err(err).Str("old_charge_id", result.cancelChargeID).Msg("failed to cancel the replaced stars subscription")
		}
	}
	if result.shadowed {
		log.Error().Str("plan", planCode).Msg("stars payment for a plan below the user's current one")
		notifyAdmins(ctx, pool, tg, cfg, log, "admin_payment_problem", planCode, payment.TotalAmount, from.ID, payment.TelegramPaymentChargeID)
		return nil
	}
	if !result.renewal {
		lang := getTelegramLanguage(ctx, pool, from.ID)
		SendTelegramMessage(tg, from.ID, fmt.Sprintf(tr(lang, "payment_success"),
			tr(lang, "plan_"+planCode+"_name"), formatDate(result.expiresAt)))
	}
	return nil
}

type starPaymentResult struct {
	duplicate bool
	renewal   bool
	// shadowed: the user already has a better plan, so the payment changed nothing.
	shadowed  bool
	expiresAt time.Time
	// cancelChargeID is a subscription that must stop renewing: the one this payment
	// replaced, or the shadowed one itself.
	cancelChargeID string
}

func applyStarPayment(ctx context.Context, pool *pgxpool.Pool, userID string, telegramID int64, planCode string, payment *telegram.SuccessfulPayment) (starPaymentResult, error) {
	result := starPaymentResult{
		renewal:   payment.IsRecurring && !payment.IsFirstRecurring,
		expiresAt: time.Unix(payment.SubscriptionExpirationDate, 0),
	}
	if payment.SubscriptionExpirationDate == 0 {
		result.expiresAt = time.Now().Add(30 * 24 * time.Hour).Truncate(time.Second)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return result, err
	}
	defer tx.Rollback(ctx)

	tag, err := tx.Exec(ctx, `
		INSERT INTO star_payments (telegram_payment_charge_id, user_id, telegram_id, plan_code, stars, is_renewal, plan_expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT DO NOTHING
	`, payment.TelegramPaymentChargeID, userID, telegramID, planCode, payment.TotalAmount, result.renewal, result.expiresAt)
	if err != nil {
		return result, fmt.Errorf("record payment: %w", err)
	}
	if tag.RowsAffected() == 0 {
		result.duplicate = true
		return result, nil
	}

	current, err := getSubscription(ctx, tx, userID, true)
	if err != nil {
		return result, fmt.Errorf("read current plan: %w", err)
	}

	if current.active() && planRank[current.planCode] > planRank[planCode] {
		result.shadowed = true
		result.cancelChargeID = payment.TelegramPaymentChargeID
		return result, tx.Commit(ctx)
	}

	chargeID := payment.TelegramPaymentChargeID
	switch {
	case result.renewal && current.chargeID != "":
		chargeID = current.chargeID
	case !result.renewal:
		// Also when the old subscription has lapsed: one that failed for lack of Stars can
		// still charge the user after they top up.
		result.cancelChargeID = current.chargeID
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO user_plans (user_id, plan_code, status, expires_at, stars_charge_id)
		VALUES ($1, $2, 'active', $3, $4)
		ON CONFLICT (user_id) DO UPDATE SET
			plan_code = $2, status = 'active', expires_at = $3, stars_charge_id = $4, updated_at = now()
	`, userID, planCode, result.expiresAt, chargeID); err != nil {
		return result, fmt.Errorf("activate plan: %w", err)
	}

	// The scan interval is fixed per plan, so existing trackers move to the new one now
	// rather than only those created from here on.
	if _, err := tx.Exec(ctx, `
		UPDATE trackers t SET
			check_interval_minutes = p.check_interval_minutes,
			next_check_at = LEAST(t.next_check_at, now() + (p.check_interval_minutes * interval '1 minute')),
			updated_at = now()
		FROM plans p
		WHERE p.code = $2 AND t.user_id = $1 AND t.status = 'active'
	`, userID, planCode); err != nil {
		return result, fmt.Errorf("sync tracker intervals: %w", err)
	}
	return result, tx.Commit(ctx)
}

// handleRefundedPayment ends the plan the refunded payment was paying for. Refunding an
// earlier period leaves the current one alone. The worker then retires trackers that don't
// fit the Free plan (see its expirePlans).
func handleRefundedPayment(ctx context.Context, pool *pgxpool.Pool, tg *telegram.Client, refund *telegram.RefundedPayment, log zerolog.Logger) error {
	log = log.With().Str("charge_id", refund.TelegramPaymentChargeID).Logger()

	var telegramID int64
	var planCode, subscriptionChargeID string
	err := pool.QueryRow(ctx, `
		WITH refunded AS (
			UPDATE star_payments SET refunded_at = COALESCE(refunded_at, now())
			WHERE telegram_payment_charge_id = $1
			RETURNING user_id, telegram_id, plan_code, plan_expires_at
		)
		UPDATE user_plans up SET status = 'refunded', expires_at = now(), updated_at = now()
		FROM refunded r
		WHERE up.user_id = r.user_id AND up.plan_code = r.plan_code AND up.expires_at = r.plan_expires_at
		RETURNING r.telegram_id, up.plan_code, COALESCE(up.stars_charge_id, '')
	`, refund.TelegramPaymentChargeID).Scan(&telegramID, &planCode, &subscriptionChargeID)
	if errors.Is(err, pgx.ErrNoRows) {
		log.Info().Msg("stars refund doesn't affect the current plan")
		return nil
	}
	if err != nil {
		return fmt.Errorf("revoke refunded plan: %w", err)
	}
	log.Info().Int64("telegram_id", telegramID).Str("plan", planCode).Msg("stars payment refunded, plan revoked")

	if subscriptionChargeID != "" {
		if err := tg.CancelStarsSubscription(telegramID, subscriptionChargeID); err != nil {
			log.Warn().Err(err).Msg("failed to cancel the refunded stars subscription")
		}
	}
	lang := getTelegramLanguage(ctx, pool, telegramID)
	SendTelegramMessage(tg, telegramID, fmt.Sprintf(tr(lang, "payment_refunded"), tr(lang, "plan_"+planCode+"_name")))
	return nil
}

// handleSubscriptionUpdate stores whether the subscription will renew. Access is unaffected:
// it lasts until expires_at either way.
func handleSubscriptionUpdate(ctx context.Context, pool *pgxpool.Pool, cfg *config.Config, update *telegram.SubscriptionUpdated, log zerolog.Logger) error {
	planCode, ok := planFromPayload(cfg, update.InvoicePayload)
	if !ok {
		return nil
	}
	status, ok := map[string]string{"active": "active", "canceled": "cancelled", "failed": "failed"}[update.State]
	if !ok {
		log.Warn().Str("state", update.State).Msg("unknown stars subscription state")
		return nil
	}
	_, err := pool.Exec(ctx, `
		UPDATE user_plans up SET status = $3, updated_at = now()
		FROM telegram_links tl
		WHERE tl.telegram_id = $1 AND up.user_id = tl.user_id AND up.plan_code = $2 AND up.status <> 'refunded'
	`, update.User.ID, planCode, status)
	return err
}

func formatDate(t time.Time) string {
	return t.UTC().Format("02.01.2006")
}
