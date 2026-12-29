package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/PuerkitoBio/goquery"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/littlewell/price-tracker/internal/config"
	"github.com/littlewell/price-tracker/internal/db"
	"github.com/littlewell/price-tracker/internal/extractor"
	"github.com/littlewell/price-tracker/internal/notifier"
	"github.com/littlewell/price-tracker/internal/proxypool"
	"github.com/littlewell/price-tracker/internal/renderer"
	"github.com/littlewell/price-tracker/internal/shops"
	"github.com/littlewell/price-tracker/internal/telegram"
)

func main() {
	log := zerolog.New(zerolog.ConsoleWriter{Out: os.Stdout, TimeFormat: time.RFC3339}).
		With().Timestamp().Logger()

	cfg := config.Load()

	tg := telegram.NewClient(cfg.TelegramToken)

	log.Info().Msg("starting worker")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := db.ConnectPool(ctx, cfg.DatabaseURL, log)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to connect to database")
	}
	defer pool.Close()

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	go runHeartbeat(ctx, pool, log)

	rend, err := renderer.New(cfg.ScraperCookies, cfg.ScraperProxy)
	if err != nil {
		log.Fatal().Err(err).Msg("failed to start headless browser")
	}
	defer rend.Close()

	notif := notifier.New(pool, tg, log)

	trackerTicker := time.NewTicker(30 * time.Second)
	notifTicker := time.NewTicker(15 * time.Second)
	defer trackerTicker.Stop()
	defer notifTicker.Stop()

	// Renders go out through each domain's residential exit, like the HTTP tiers.
	rend.UseProxyPool(proxypool.NewStore(pool))
	fetcher := extractor.NewPageFetcher(rend, cfg.ScraperCookies, cfg.ScraperProxy, proxypool.NewStore(pool))
	attributeExtractor := extractor.NewAttribute()
	genericExtractor := extractor.NewGeneric()
	proxyStore := proxypool.NewStore(pool)
	searchFallback := extractor.NewSearchFallback(proxyStore)
	if searchFallback == nil {
		log.Warn().Msg("search fallback disabled: set OPEN_SERP_BASE_URL, SEARXNG_BASE_URL, SERPER_API_KEY, or SERPAPI_KEY")
	} else {
		log.Info().Str("fallback", searchFallback.Domain()).Msg("search fallback enabled")
	}

	checkTrackers := func() {
		processTrackers(ctx, pool, rend, fetcher, attributeExtractor, genericExtractor, searchFallback, log)
	}

	sendNotifications := func() {
		notif.SendPending(ctx)
	}

	checkTrackers()
	sendNotifications()

	// Runs on its own hourly cadence rather than in the select loop below: a refresh
	// checks aliveness of every pooled proxy (see Store.Refresh), which can take tens of
	// seconds even with bounded concurrency — long enough that folding it into the
	// tracker/notification ticks would delay them.
	go runProxyPoolRefresher(ctx, pool, log)
	go runGeonodeFetcher(ctx, pool, log)
	if cfg.PhoneProxyPassword != "" {
		go runPhoneProxyMonitor(ctx, proxyStore, cfg, log)
	}
	go runPlanExpiry(ctx, pool, log)
	go rend.RunProfileJanitor(ctx, func(ctx context.Context) ([]string, error) {
		return db.ActiveTrackerURLs(ctx, pool)
	}, log)

	for {
		select {
		case <-trackerTicker.C:
			checkTrackers()
		case <-notifTicker.C:
			sendNotifications()
		case <-ctx.Done():
			log.Info().Msg("worker shutting down")
			return
		}
	}
}

func runHeartbeat(ctx context.Context, pool *pgxpool.Pool, log zerolog.Logger) {
	update := func() {
		if _, err := pool.Exec(ctx, `
			INSERT INTO service_heartbeats (service, last_seen_at)
			VALUES ('worker', now())
			ON CONFLICT (service) DO UPDATE SET last_seen_at = EXCLUDED.last_seen_at
		`); err != nil && ctx.Err() == nil {
			log.Error().Err(err).Msg("failed to update worker heartbeat")
		}
	}
	update()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			update()
		case <-ctx.Done():
			return
		}
	}
}

func runProxyPoolRefresher(ctx context.Context, pool *pgxpool.Pool, log zerolog.Logger) {
	store := proxypool.NewStore(pool)
	store.Refresh(ctx, log)

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			store.Refresh(ctx, log)
		case <-ctx.Done():
			return
		}
	}
}

// runPlanExpiry retires trials and paid subscriptions that have run out. getPlanLimits
// already treats an elapsed expires_at as Free when it resolves a user's *effective* plan,
// so quotas stop applying on their own — but two things don't follow from that on their
// own, and this job is what makes them happen:
//
//   - user_plans.plan_code keeps naming the old plan forever, so anything reading the
//     stored value rather than the effective one (the admin dashboard, for one) shows a
//     plan the user no longer has.
//   - trackers created under the plan's larger allowance stay active, and keep its faster
//     interval, past it. Nothing re-checks the limit after signup, so one paid month would
//     otherwise buy Pro-sized tracking indefinitely.
func runPlanExpiry(ctx context.Context, pool *pgxpool.Pool, log zerolog.Logger) {
	expirePlans(ctx, pool, log)

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			expirePlans(ctx, pool, log)
		case <-ctx.Done():
			return
		}
	}
}

// lapsedPlan is the SQL condition on user_plans for a plan that is over. A subscription
// that is meant to renew gets 3 more days first: the renewal's update can arrive late, and
// a user short on Stars needs time to top up, so completing a paying customer's trackers
// the minute expires_at passes would be a bad trade. A trial, a cancelled subscription and
// a refunded one have no renewal to wait for.
const lapsedPlan = `
	plan_code IN (SELECT code FROM plans WHERE is_paid OR code = 'trial')
	AND expires_at <= now() - CASE
		WHEN plan_code = 'trial' OR status IN ('cancelled', 'refunded') THEN interval '0'
		ELSE interval '3 days'
	END`

func expirePlans(ctx context.Context, pool *pgxpool.Pool, log zerolog.Logger) {
	rows, err := pool.Query(ctx, `SELECT user_id FROM user_plans WHERE `+lapsedPlan)
	if err != nil {
		log.Error().Err(err).Msg("failed to query expired plans")
		return
	}
	var userIDs []string
	for rows.Next() {
		var userID string
		if err := rows.Scan(&userID); err != nil {
			log.Error().Err(err).Msg("failed to scan expired plan row")
			rows.Close()
			return
		}
		userIDs = append(userIDs, userID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		log.Error().Err(err).Msg("failed to read expired plans")
		return
	}

	for _, userID := range userIDs {
		completed, err := expirePlanForUser(ctx, pool, userID)
		if err != nil {
			// Per-user so one failure doesn't strand the rest; the next tick retries it.
			log.Error().Err(err).Str("user_id", userID).Msg("failed to expire plan")
			continue
		}
		log.Info().
			Str("user_id", userID).
			Int("trackers_completed", completed).
			Msg("plan expired, user moved to free plan")
	}
}

// expirePlanForUser downgrades one user and completes whatever no longer fits, in a single
// transaction so a user can't be left on Free with the old plan's tracker count still active.
func expirePlanForUser(ctx context.Context, pool *pgxpool.Pool, userID string) (int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)

	// plan_code moves to 'free' while expires_at is left as it stands: it is the only
	// record of when the plan actually ended, and the row no longer satisfies
	// getPlanLimits' "not yet expired" test either way, so Free applies regardless.
	// stars_charge_id stays too: a renewal that failed for lack of Stars can still go
	// through after a top-up, and buying another plan has to be able to cancel it.
	var endedPlan string
	err = tx.QueryRow(ctx, `
		WITH ended AS (
			SELECT user_id, plan_code FROM user_plans WHERE user_id = $1 AND `+lapsedPlan+` FOR UPDATE
		)
		UPDATE user_plans up SET plan_code = 'free', status = 'expired', updated_at = now()
		FROM ended WHERE up.user_id = ended.user_id
		RETURNING ended.plan_code
	`, userID).Scan(&endedPlan)
	if errors.Is(err, pgx.ErrNoRows) {
		// Another worker got there first, or a renewal came in. Nothing to do either way.
		return 0, tx.Commit(ctx)
	}
	if err != nil {
		return 0, err
	}

	// Keep the oldest trackers and complete the surplus: the ones added last are the ones
	// the plan's larger allowance made room for. Ordering is fully determined (id breaks
	// created_at ties) so a retry after a partial failure picks the same trackers.
	rows, err := tx.Query(ctx, `
		WITH allowance AS (
			SELECT COALESCE((SELECT max_trackers FROM plans WHERE code = 'free'), 3) AS max_trackers
		), ranked AS (
			SELECT id, row_number() OVER (ORDER BY created_at, id) AS rn
			FROM trackers
			WHERE user_id = $1 AND status = 'active'
		)
		UPDATE trackers t
		SET status = 'completed', completed_at = now(), updated_at = now()
		FROM ranked r, allowance a
		WHERE t.id = r.id AND r.rn > a.max_trackers
		RETURNING t.id
	`, userID)
	if err != nil {
		return 0, err
	}
	var completedIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		completedIDs = append(completedIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	// What stays active goes back to Free's scan interval.
	if _, err := tx.Exec(ctx, `
		UPDATE trackers t SET check_interval_minutes = p.check_interval_minutes, updated_at = now()
		FROM plans p WHERE p.code = 'free' AND t.user_id = $1 AND t.status = 'active'
	`, userID); err != nil {
		return 0, err
	}

	notifType := "plan_expired"
	if endedPlan == "trial" {
		notifType = "trial_expired"
	}
	for _, id := range completedIDs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO notifications (id, user_id, tracker_id, type, status)
			SELECT gen_random_uuid(), user_id, $1, $2, 'pending'
			FROM trackers WHERE id = $1
		`, id, notifType); err != nil {
			return 0, err
		}
	}

	return len(completedIDs), tx.Commit(ctx)
}

// runPhoneProxyMonitor keeps the owner's phone (phone-proxy/) in the pool as a residential
// proxy. A phone drops off and returns with its Wi-Fi, so it is checked every few minutes
// instead of waiting for the hourly sweep, and re-added each time in case "delete dead
// proxies" removed it while it was away.
func runPhoneProxyMonitor(ctx context.Context, store *proxypool.Store, cfg *config.Config, log zerolog.Logger) {
	entry := proxypool.ManualEntry{
		Address:     cfg.PhoneProxyAddress,
		Username:    "phone",
		Password:    cfg.PhoneProxyPassword,
		NetworkType: "residential",
		Provider:    "phone",
	}
	wasAlive := false
	check := func() {
		alive, err := store.AddAndCheck(ctx, entry)
		if err != nil {
			if ctx.Err() == nil {
				log.Error().Err(err).Msg("failed to check the phone proxy")
			}
			return
		}
		if alive != wasAlive {
			log.Info().Bool("alive", alive).Msg("phone proxy changed state")
			wasAlive = alive
		}
	}
	check()

	ticker := time.NewTicker(3 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			check()
		case <-ctx.Done():
			return
		}
	}
}

// runGeonodeFetcher pulls geonode.com's free public proxy list into the pool hourly (see
// Store.FetchGeonode) — a separate ticker from runProxyPoolRefresher's aliveness sweep
// since the two do unrelated work (discovering new proxies vs. re-checking known ones)
// and there's no reason to couple their schedules.
func runGeonodeFetcher(ctx context.Context, pool *pgxpool.Pool, log zerolog.Logger) {
	store := proxypool.NewStore(pool)
	store.FetchGeonode(ctx, log)

	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			store.FetchGeonode(ctx, log)
		case <-ctx.Done():
			return
		}
	}
}

func processTrackers(ctx context.Context, pool *pgxpool.Pool, rend *renderer.Renderer, fetcher *extractor.PageFetcher,
	attr *extractor.AttributeExtractor, generic *extractor.GenericExtractor, searchFallback extractor.Extractor, log zerolog.Logger) {

	rows, err := pool.Query(ctx, `
		SELECT id, url, extraction_rule, currency, current_price, previous_price, current_stock_status,
		       consecutive_errors, check_interval_minutes, tracking_mode, manual_check_pending
		FROM trackers
		WHERE status = 'active' AND next_check_at <= now()
		ORDER BY next_check_at
		LIMIT 10
		FOR UPDATE SKIP LOCKED
	`)
	if err != nil {
		log.Error().Err(err).Msg("failed to query trackers")
		return
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id                 string
			url                string
			extractionRuleJSON []byte
			currency           string
			currentPrice       *float64
			previousPrice      *float64
			currentStockStatus string
			consecutiveErrors  int
			checkInterval      int
			trackingMode       string
			manualCheck        bool
		)
		if err := rows.Scan(&id, &url, &extractionRuleJSON, &currency, &currentPrice, &previousPrice, &currentStockStatus, &consecutiveErrors, &checkInterval, &trackingMode, &manualCheck); err != nil {
			log.Error().Err(err).Msg("failed to scan tracker")
			continue
		}
		if trackingMode == "stock" {
			processStockTracker(ctx, pool, fetcher, id, url, extractionRuleJSON, consecutiveErrors, checkInterval, manualCheck, log)
			continue
		}
		processTracker(ctx, pool, rend, fetcher, attr, generic, searchFallback, id, url, extractionRuleJSON, currency, currentPrice, previousPrice, consecutiveErrors, checkInterval, manualCheck, log)
	}
}

func processStockTracker(ctx context.Context, pool *pgxpool.Pool, fetcher *extractor.PageFetcher,
	id, url string, extractionRuleJSON []byte, consecutiveErrors, checkInterval int, manualCheck bool, log zerolog.Logger) {
	if checkInterval <= 0 {
		checkInterval = 180
	}

	log.Info().Str("tracker_id", id).Str("url", url).Msg("checking stock tracker")

	// Etisalat stock trackers created before the SKU API was used carry no rule; their page
	// is a client-rendered shell the keyword scan misreads as in_stock.
	if extractor.RuleType(extractionRuleJSON) == "" && shops.IsEtisalatURL(url) {
		extractionRuleJSON = []byte(`{"type":"etisalat_stock"}`)
	}

	fetchURL := url
	if extractor.RuleType(extractionRuleJSON) == "etisalat_stock" {
		apiURL, apiErr := shops.EtisalatSkuAPIURL(url)
		if apiErr != nil {
			log.Error().Err(apiErr).Str("tracker_id", id).Msg("stock detection failed")
			handleExtractionError(ctx, pool, id, apiErr.Error(), consecutiveErrors, checkInterval, manualCheck, log)
			return
		}
		fetchURL = apiURL
	} else if extractor.RuleType(extractionRuleJSON) == "wildberries_stock" {
		if apiURL, apiErr := shops.WildberriesAPIURL(url); apiErr == nil {
			fetchURL = apiURL
		}
	} else if extractor.RuleType(extractionRuleJSON) == "nike_size" {
		if apiURL, apiErr := shops.NikeAvailabilityAPIURL(url); apiErr == nil {
			fetchURL = apiURL
		}
	} else if apiURL := shops.WooStoreRuleAPIURL(extractionRuleJSON); apiURL != "" {
		fetchURL = apiURL
	}
	body, fetchMethod, err := fetcher.Fetch(fetchURL)
	if err != nil {
		log.Error().Err(err).Str("tracker_id", id).Msg("stock fetch failed")
		handleExtractionError(ctx, pool, id, err.Error(), consecutiveErrors, checkInterval, manualCheck, log)
		return
	}

	// Ask the shop before inferring. A WooCommerce storefront states availability for this
	// exact product, whereas the phrase scan below can only ask whether out-of-stock
	// wording appears anywhere in the page — and on these pages it routinely does while
	// the item is available: in the variation picker's own boilerplate template, in the
	// localisation strings inlined for its cart scripts, or in a customer review that
	// happens to use the word.
	stockStatus, ok := wooCommerceStoreStock(fetcher, extractionRuleJSON, body, url)
	stockMethod := shops.WooCommerceMethod
	if !ok {
		var err error
		stockStatus, stockMethod, err = extractor.DetectStockStatus(extractionRuleJSON, body)
		if err != nil {
			log.Error().Err(err).Str("tracker_id", id).Msg("stock detection failed")
			handleExtractionError(ctx, pool, id, err.Error(), consecutiveErrors, checkInterval, manualCheck, log)
			return
		}
	}
	if shops.IsHebeURL(url) && shops.HasHebeAddToCartButton(body) {
		stockStatus = "in_stock"
		stockMethod = shops.HebeStockMethod
	}
	// Without this, an Akamai block page (which carries no out-of-stock wording) reaches the
	// keyword scan and comes back "in_stock" — see shops.HasHMSizePicker.
	if shops.IsHMURL(url) && !shops.HasHMSizePicker(body) {
		err := fmt.Errorf("H&M product page not reached: no size picker in the %d-byte body", len(body))
		log.Error().Err(err).Str("tracker_id", id).Msg("stock detection failed")
		handleExtractionError(ctx, pool, id, err.Error(), consecutiveErrors, checkInterval, manualCheck, log)
		return
	}

	pool.Exec(ctx, `
		INSERT INTO stock_points (id, tracker_id, stock_status, source, status, extraction_method, fetch_method)
		VALUES (gen_random_uuid(), $1, $2, 'worker_check', 'success', $3, $4)
	`, id, stockStatus, stockMethod, fetchMethod)

	var prevStockStatus string
	pool.QueryRow(ctx, `SELECT current_stock_status FROM trackers WHERE id = $1`, id).Scan(&prevStockStatus)

	pool.Exec(ctx, `
		UPDATE trackers SET
			previous_stock_status = current_stock_status,
			current_stock_status = $2,
			last_checked_at = now(),
			next_check_at = now() + ($3 * interval '1 minute'),
			consecutive_errors = 0,
			last_error = NULL,
			manual_check_pending = false,
			updated_at = now()
		WHERE id = $1
	`, id, stockStatus, checkInterval)

	statusChanged := prevStockStatus != "" && prevStockStatus != stockStatus
	if statusChanged {
		notifType := "stock_changed"
		if stockStatus == "in_stock" {
			notifType = "back_in_stock"
		} else if stockStatus == "out_of_stock" {
			notifType = "out_of_stock"
		}
		pool.Exec(ctx, `
			INSERT INTO notifications (id, user_id, tracker_id, type, old_stock_status, new_stock_status, status)
			SELECT gen_random_uuid(), user_id, $1, $2, $3, $4, 'pending'
			FROM trackers WHERE id = $1
		`, id, notifType, prevStockStatus, stockStatus)
	} else if manualCheck {
		// A manual check promises the admin a result either way; the change
		// notification above covers the changed case.
		pool.Exec(ctx, `
			INSERT INTO notifications (id, user_id, tracker_id, type, new_stock_status, status)
			SELECT gen_random_uuid(), user_id, $1, 'manual_check_ok', $2, 'pending'
			FROM trackers WHERE id = $1
		`, id, stockStatus)
	}

	log.Info().Str("tracker_id", id).Str("stock_status", stockStatus).Msg("stock tracker checked successfully")
}

func processTracker(ctx context.Context, pool *pgxpool.Pool, rend *renderer.Renderer, fetcher *extractor.PageFetcher,
	attr *extractor.AttributeExtractor, generic *extractor.GenericExtractor, searchFallback extractor.Extractor,
	id, url string, extractionRuleJSON []byte, currency string, currentPrice, previousPrice *float64,
	consecutiveErrors int, checkInterval int, manualCheck bool, log zerolog.Logger) {
	if checkInterval <= 0 {
		checkInterval = 180
	}

	log.Info().Str("tracker_id", id).Str("url", url).Msg("checking tracker")

	var review priceReview
	newPrice, newCurrency, stockStatus, extractionMethod, fetchMethod, err := extractTrackerPrice(&review, ctx, rend, fetcher, attr, generic, searchFallback, url, extractionRuleJSON, currency, currentPrice)
	if err == nil && currency != "" && newCurrency != "" && !strings.EqualFold(currency, newCurrency) {
		err = fmt.Errorf("tracker currency mismatch: %s vs %s", currency, newCurrency)
	}
	if err == nil && currentPrice != nil && priceCents(*currentPrice) != priceCents(newPrice) && needsReview(extractionMethod) {
		var approved bool
		approved, err = review.approve(ctx, pool, fetcher, id, url, extractionMethod, newCurrency, newPrice)
		if err == nil && !approved {
			log.Info().Str("tracker_id", id).Msg("waiting for another price observation")
			return
		}
	}
	if err != nil {
		log.Error().Err(err).Str("tracker_id", id).Msg("extraction failed")
		handleExtractionError(ctx, pool, id, err.Error(), consecutiveErrors, checkInterval, manualCheck, log)
		return
	}

	if err := persistPrice(ctx, pool, id, extractionRuleJSON, review.rule, newPrice, newCurrency, stockStatus, extractionMethod, fetchMethod, currentPrice, previousPrice, checkInterval, manualCheck); err != nil {
		log.Error().Err(err).Str("tracker_id", id).Msg("failed to persist price check")
		return
	}

	// stockStatus/stock_points above are just incidental telemetry — most price
	// extractors (JSON-LD in particular) read an availability field alongside price
	// whether the user asked for it or not. This is a price tracker: deliberately not
	// comparing against previous_stock_status here, unlike processStockTracker, so a
	// user who only asked to track price never gets a "back in stock" notification.
	log.Info().Str("tracker_id", id).Float64("price", newPrice).Msg("tracker checked successfully")
}

func persistPrice(ctx context.Context, pool *pgxpool.Pool, id string, extractionRuleJSON []byte, learned json.RawMessage, newPrice float64, newCurrency, stockStatus, extractionMethod, fetchMethod string, currentPrice, previousPrice *float64, checkInterval int, manualCheck bool) error {
	// pgx executes this batch in one implicit transaction. The learned rule,
	// price history and notification must commit together.
	var batch pgx.Batch
	batch.Queue(`
		INSERT INTO price_points (id, tracker_id, price, currency, source, status, extraction_method, fetch_method)
		VALUES (gen_random_uuid(), $1, $2, $3, 'worker_check', 'success', $4, NULLIF($5, ''))
	`, id, newPrice, newCurrency, extractionMethod, fetchMethod)

	// This check resolved through a cheaper tier than the search API the rule was written
	// from, so the rule no longer describes how the tracker reads. Dropping it keeps the
	// admin's "how this resolves" badge honest, and lets the tracker be re-detected from
	// scratch — on a WooCommerce shop that means picking up its Store API endpoint.
	if len(learned) == 0 && isSearchFallbackRuleType(extractor.RuleType(extractionRuleJSON)) && !isSearchFallbackRuleType(extractionMethod) {
		batch.Queue(`UPDATE trackers SET extraction_rule = NULL, updated_at = now() WHERE id = $1`, id)
	}

	batch.Queue(`
		INSERT INTO stock_points (id, tracker_id, stock_status, source, status)
		VALUES (gen_random_uuid(), $1, $2, 'worker_check', 'success')
	`, id, stockStatus)

	prevPrice := currentPrice
	// This tracker has already had at least one price change recorded (previousPrice is
	// non-nil) only once previous_price has been set by an earlier change — i.e. this is
	// (at least) the second change. On the very first change, previousPrice is still nil
	// here, and "old price" would just equal initial_price the user already knows, so we
	// omit it from the notification (see notifier.go's price_changed_first template).
	isFirstChange := previousPrice == nil

	batch.Queue(`
		UPDATE trackers SET
			pending_price = NULL, pending_price_at = NULL,
			extraction_rule = COALESCE($5::jsonb, extraction_rule),
			previous_price = current_price,
			current_price = $2,
			previous_stock_status = current_stock_status,
			current_stock_status = $3,
			last_checked_at = now(),
			next_check_at = now() + ($4 * interval '1 minute'),
			consecutive_errors = 0,
			last_error = NULL,
			manual_check_pending = false,
			updated_at = now()
		WHERE id = $1
	`, id, newPrice, stockStatus, checkInterval, learned)

	if prevPrice != nil && *prevPrice != newPrice {
		var oldPriceParam *float64
		if !isFirstChange {
			oldPriceParam = prevPrice
		}
		batch.Queue(`
			INSERT INTO notifications (id, user_id, tracker_id, type, old_price, new_price, currency, status)
			SELECT gen_random_uuid(), user_id, $1, 'price_changed', $2, $3, $4, 'pending'
			FROM trackers WHERE id = $1
		`, id, oldPriceParam, newPrice, newCurrency)
	} else if manualCheck {
		// A manual check promises the admin a result either way; the price_changed
		// notification above covers the changed case.
		batch.Queue(`
			INSERT INTO notifications (id, user_id, tracker_id, type, new_price, currency, status)
			SELECT gen_random_uuid(), user_id, $1, 'manual_check_ok', $2, $3, 'pending'
			FROM trackers WHERE id = $1
		`, id, newPrice, newCurrency)
	}

	return pool.SendBatch(ctx, &batch).Close()
}

// extractTrackerPrice returns (price, currency, stockStatus, extractionMethod,
// fetchMethod, error). fetchMethod (see extractor.FetchMethod* constants) is only
// meaningful when a PageFetcher tier actually produced the page body — it's "" for the
// css_text and search-fallback paths, where extraction_method already fully describes
// how the price was obtained.
func extractTrackerPrice(review *priceReview, ctx context.Context, rend *renderer.Renderer, fetcher *extractor.PageFetcher,
	attr *extractor.AttributeExtractor, generic *extractor.GenericExtractor, searchFallback extractor.Extractor,
	url string, extractionRuleJSON []byte, fallbackCurrency string, referencePrice *float64) (float64, string, string, string, string, error) {
	if extractor.RuleType(extractionRuleJSON) == extractor.ProductJSON {
		method := extractor.FetchMethodRender
		if !extractor.NetworkRule(extractionRuleJSON) {
			review.data.HTML, method, _ = fetcher.Fetch(url)
		}
		result := review.discover(ctx, rend, url, extractionRuleJSON, true)
		if result == nil && extractor.NetworkRule(extractionRuleJSON) {
			review.data.HTML, method, _ = fetcher.Fetch(url)
			result = review.discover(ctx, nil, url, extractionRuleJSON, false)
		}
		if result == nil {
			return 0, "", "", "", "", fmt.Errorf("verified product JSON no longer available")
		}
		if extractor.NetworkRule(review.rule) {
			method = extractor.FetchMethodRender
		}
		p, c, s, m, err := finalizePriceResult(result, fallbackCurrency, referencePrice)
		return p, c, s, m, method, err
	}
	if result := extractor.HMPrice(ctx, url); result != nil {
		p, c, s, m, err := finalizePriceResult(result, fallbackCurrency, referencePrice)
		return p, c, s, m, "", err
	}

	ruleType := extractor.RuleType(extractionRuleJSON)
	if shops.IsHebeURL(url) {
		body, fetchMethod, err := fetcher.Fetch(url)
		if err != nil {
			return 0, "", "", "", "", fmt.Errorf("fetch failed: %w", err)
		}
		hebePrice, err := shops.ParseHebePrice(body)
		if err != nil {
			return 0, "", "", "", "", err
		}
		currency := hebePrice.Currency
		if currency == "" {
			currency = fallbackCurrency
		}
		return hebePrice.Current, currency, extractor.DetectStockStatusFromText(body), shops.HebePriceMethod, fetchMethod, nil
	}
	if shops.IsRossmannURL(url) {
		body, fetchMethod, err := fetcher.Fetch(url)
		if err != nil {
			return 0, "", "", "", "", fmt.Errorf("fetch failed: %w", err)
		}
		rossmannPrice, err := shops.ParseRossmannPrice(body)
		if err != nil {
			return 0, "", "", "", "", err
		}
		currency := rossmannPrice.Currency
		if currency == "" {
			currency = fallbackCurrency
		}
		return rossmannPrice.Current, currency, "unknown", shops.RossmannPriceMethod, fetchMethod, nil
	}
	if shops.IsNikeURL(url) {
		body, fetchMethod, err := fetcher.Fetch(url)
		if err != nil {
			return 0, "", "", "", "", fmt.Errorf("fetch failed: %w", err)
		}
		nikePrice, err := shops.ParseNikePrice(body, shops.NikeStyleColor(url))
		if err != nil {
			return 0, "", "", "", "", err
		}
		currency := nikePrice.Currency
		if currency == "" {
			currency = fallbackCurrency
		}
		return nikePrice.Current, currency, "unknown", shops.NikePriceMethod, fetchMethod, nil
	}
	if ruleType == "wildberries_price" || (ruleType == "" && shops.IsWildberriesURL(url)) {
		apiURL, apiErr := shops.WildberriesAPIURL(url)
		if apiErr != nil {
			return 0, "", "", "", "", apiErr
		}
		body, fetchMethod, fetchErr := fetcher.Fetch(apiURL)
		if fetchErr != nil {
			return 0, "", "", "", "", fmt.Errorf("wildberries API fetch failed: %w", fetchErr)
		}
		product, parseErr := shops.ParseWildberriesProduct(body, shops.WildberriesArticle(url))
		if parseErr != nil {
			return 0, "", "", "", "", parseErr
		}
		if !product.InStock || product.Price <= 0 {
			return 0, "", "", "", "", fmt.Errorf("wildberries product has no available priced sizes")
		}
		stock := "out_of_stock"
		if product.InStock {
			stock = "in_stock"
		}
		return product.Price, "", stock, "wildberries_price", fetchMethod, nil
	}
	if ruleType == shops.WooCommerceMethod {
		// Replay the endpoint resolved when the tracker was created. A failure here is not
		// fatal: a shop can move off WooCommerce or restrict its Store API later, so fall
		// through to the HTML tiers below rather than erroring the tracker out.
		if apiURL := shops.WooStoreRuleAPIURL(extractionRuleJSON); apiURL != "" {
			if price, currency, stock, fetchMethod, ok := wooCommerceStorePrice(fetcher, apiURL, url); ok {
				return price, currency, stock, shops.WooCommerceMethod, fetchMethod, nil
			}
		}
	}

	// A search-fallback rule records that the *first* resolution needed a search API. It
	// deliberately does not short-circuit to one here, so this tracker still starts from
	// the cheap tiers below on every check: the page fetch and the HTML/Store-API parsers
	// are self-hosted, while two of the search tiers (Serper, SerpAPI) are metered.
	//
	// Pinning was worse than the fetch it saved. The search chain re-runs from the top
	// each check and whichever tier answers first wins, so a pinned tracker silently
	// changed method between checks — and on WooCommerce shops SerpAPI reports the
	// minor-unit amount as the price, which reads as a 100x jump. Alternating tiers
	// therefore produced a "price changed" notification every check, in both directions,
	// forever. It also meant a tracker could never recover onto a cheaper method after a
	// shop became readable again or a better extractor was added.
	//
	// Nothing is lost when the page really is unreachable: the fetch below fails and its
	// error path falls through to the same search chain.

	if ruleType == "zara_price" {
		// Re-read the page's own lowest-displayed-price nodes fresh (see
		// shops.ParseZaraPrice) rather than replaying a saved CSS selector — a fixed
		// selector would keep pointing at whichever specific price node it originally
		// matched (risking the same "locked onto the crossed-out original price" bug
		// this rule type exists to avoid) even after the page's discount layout changes.
		body, fetchMethod, err := fetcher.Fetch(url)
		if err != nil {
			return 0, "", "", "", "", fmt.Errorf("fetch failed: %w", err)
		}
		priceStr, currency, ok := shops.ParseZaraPrice(body)
		if !ok {
			return 0, "", "", "", "", fmt.Errorf("no zara price found on page")
		}
		price, err := strconv.ParseFloat(priceStr, 64)
		if err != nil {
			return 0, "", "", "", "", fmt.Errorf("parse zara price %q: %w", priceStr, err)
		}
		if currency == "" {
			currency = fallbackCurrency
		}
		return price, currency, "unknown", "zara_price", fetchMethod, nil
	}

	if len(extractionRuleJSON) > 0 && string(extractionRuleJSON) != "{}" {
		var rule cssTextRule
		if err := json.Unmarshal(extractionRuleJSON, &rule); err == nil && rule.Type == "css_text" && rule.Selector != "" {
			// Many css_text rules were recorded against pages whose price is already
			// present in the server-rendered HTML. Try a plain fetch first — it's
			// faster and, on sites that fingerprint/rate-limit headless Chrome
			// specifically (the rule's normal path), considerably less flaky than
			// driving a full browser. Only fall back to the browser if the static
			// document doesn't actually contain the selector.
			if price, ok := priceFromStaticCSSRule(fetcher, url, rule, referencePrice); ok {
				return price, fallbackCurrency, "unknown", "css_text", "", nil
			}
			price, err := priceFromCSSRule(ctx, rend, url, rule, referencePrice)
			if err == nil {
				return price, fallbackCurrency, "unknown", "css_text", extractor.FetchMethodRender, nil
			}
			// A removed selector falls through to structured discovery.
		}
	}

	body, fetchMethod, err := fetcher.Fetch(url)
	review.data.HTML = body
	if result := review.discover(ctx, rend, url, nil, err != nil || !extractor.HasStructuredPrice(body, url)); result != nil {
		if extractor.NetworkRule(review.rule) {
			fetchMethod = extractor.FetchMethodRender
		}
		p, c, s, m, e := finalizePriceResult(result, fallbackCurrency, referencePrice)
		return p, c, s, m, fetchMethod, e
	}
	if err != nil {
		// The page itself is unreachable (bot-blocked, timed out, ...), so no
		// HTML-based extractor can help. Search fallbacks do not need the page's
		// current HTML, so they're the only tiers left worth trying here.
		if searchFallback != nil {
			if result, fallbackErr := searchFallback.Extract(nil, url); fallbackErr == nil && len(result.Candidates) > 0 {
				price, currency, stockStatus, extractionMethod, err := finalizePriceResult(result, fallbackCurrency, referencePrice)
				return price, currency, stockStatus, extractionMethod, "", err
			}
		}
		return 0, "", "", "", "", fmt.Errorf("fetch failed: %w", err)
	}

	// A WooCommerce shop publishes the same price its page renders through its own Store
	// API, already separated into an amount, a currency and an explicit stock flag. That
	// removes the two guesses the HTML tiers have to make here — how to scale an ambiguous
	// bare integer, and whether stray "unavailable" wording anywhere in the markup refers
	// to this product — so prefer it whenever the page identifies itself as WooCommerce.
	if apiURL, ok := shops.WooStoreProductsURL(shops.WPAPIRoot(body), url); ok && shops.IsWooCommercePage(body) {
		if price, currency, stock, _, ok := wooCommerceStorePrice(fetcher, apiURL, url); ok {
			return price, currency, stock, shops.WooCommerceMethod, fetchMethod, nil
		}
	}

	result, err := attr.Extract(body, url)
	if err != nil || len(result.Candidates) == 0 {
		result, err = generic.Extract(body, url)
	}
	if (err != nil || len(result.Candidates) == 0) && searchFallback != nil {
		result, err = searchFallback.Extract(body, url)
	}

	if err != nil || len(result.Candidates) == 0 {
		return 0, "", "", "", "", fmt.Errorf("extraction failed")
	}

	price, currency, stockStatus, extractionMethod, err := finalizePriceResult(result, fallbackCurrency, referencePrice)
	return price, currency, stockStatus, extractionMethod, fetchMethod, err
}

// wooCommerceStoreStock resolves availability from a shop's own Store API. It handles both
// shapes the caller can be holding: a saved-rule tracker fetches the endpoint directly, so
// body is already the API response, while an unscoped tracker still has the storefront HTML
// and has to discover and call the endpoint first.
//
// Variant-scoped rules ("zara_size", "hm_size", ...) are deliberately left alone: they track
// one size's availability, which a product-level is_in_stock flag would paper over.
func wooCommerceStoreStock(fetcher *extractor.PageFetcher, ruleJSON, body []byte, pageURL string) (string, bool) {
	ruleType := extractor.RuleType(ruleJSON)
	if ruleType != "" && ruleType != shops.WooCommerceMethod {
		return "", false
	}
	if shops.WooStoreRuleAPIURL(ruleJSON) != "" {
		product, err := shops.ParseWooStoreProduct(body, pageURL)
		if err != nil {
			return "", false
		}
		return wooStockStatus(product), true
	}
	if fetcher == nil || !shops.IsWooCommercePage(body) {
		return "", false
	}
	apiURL, ok := shops.WooStoreProductsURL(shops.WPAPIRoot(body), pageURL)
	if !ok {
		return "", false
	}
	apiBody, _, err := fetcher.Fetch(apiURL)
	if err != nil {
		return "", false
	}
	product, err := shops.ParseWooStoreProduct(apiBody, pageURL)
	if err != nil {
		return "", false
	}
	return wooStockStatus(product), true
}

func wooStockStatus(product shops.WooProduct) string {
	if product.InStock {
		return "in_stock"
	}
	return "out_of_stock"
}

// wooCommerceStorePrice reads one product from a WooCommerce Store API endpoint. It
// reports ok=false rather than an error for every failure mode, because every caller has
// a working path to fall back to; the API is an upgrade over parsing the HTML, never the
// only way to read these shops.
func wooCommerceStorePrice(fetcher *extractor.PageFetcher, apiURL, pageURL string) (price float64, currency, stockStatus, fetchMethod string, ok bool) {
	if fetcher == nil {
		return 0, "", "", "", false
	}
	body, fetchMethod, err := fetcher.Fetch(apiURL)
	if err != nil {
		return 0, "", "", "", false
	}
	product, err := shops.ParseWooStoreProduct(body, pageURL)
	if err != nil || product.Price <= 0 {
		return 0, "", "", "", false
	}
	stockStatus = "out_of_stock"
	if product.InStock {
		stockStatus = "in_stock"
	}
	return product.Price, product.Currency, stockStatus, fetchMethod, true
}

func isSearchFallbackRuleType(ruleType string) bool {
	switch ruleType {
	case "openserp_search_result", "openserp_extract", "searxng_exact_offer", "serper_organic_result", "serper_shopping_result", "serpapi_rich_snippet", "gemini_url_context":
		return true
	default:
		return false
	}
}

type cssTextRule struct {
	Type               string `json:"type"`
	Selector           string `json:"selector"`
	ScreenshotSelector string `json:"screenshot_selector"`
	PriceTokenIndex    *int   `json:"price_token_index"`
}

func priceFromCSSRule(ctx context.Context, rend *renderer.Renderer, url string, rule cssTextRule, referencePrice *float64) (float64, error) {
	return priceFromSelectorText(rule, referencePrice, func(selector string) (string, error) {
		return rend.TextBySelector(ctx, url, selector)
	})
}

// priceFromStaticCSSRule attempts a css_text rule against a plain fetch of the page,
// before the caller falls back to a full headless-browser render. It only handles
// selectors that can be resolved against the raw document — a " >>> " segment means
// the recorded selector crosses a shadow-root boundary that doesn't exist until
// client-side JS runs, which a static parse can never satisfy.
func priceFromStaticCSSRule(fetcher *extractor.PageFetcher, url string, rule cssTextRule, referencePrice *float64) (float64, bool) {
	if strings.Contains(rule.Selector, " >>> ") || strings.Contains(rule.ScreenshotSelector, " >>> ") {
		return 0, false
	}
	body, _, err := fetcher.Fetch(url)
	if err != nil {
		return 0, false
	}
	doc, err := goquery.NewDocumentFromReader(bytes.NewReader(body))
	if err != nil {
		return 0, false
	}
	price, err := priceFromSelectorText(rule, referencePrice, func(selector string) (string, error) {
		sel := doc.Find(selector)
		if sel.Length() == 0 {
			return "", fmt.Errorf("selector not found: %s", selector)
		}
		text := strings.TrimSpace(sel.First().Text())
		if text == "" {
			return "", fmt.Errorf("selector matched empty text: %s", selector)
		}
		return text, nil
	})
	if err != nil {
		return 0, false
	}
	return price, true
}

// priceFromSelectorText resolves a css_text rule's price given a way to read the text
// behind a selector — either a live DOM query (headless render) or a static document
// lookup. When the primary selector's price matches referencePrice unchanged, it also
// scans the wider screenshot_selector block for a lower price, the same way a human
// re-checking the page would notice a strikethrough/sale price the primary selector
// alone doesn't capture.
func priceFromSelectorText(rule cssTextRule, referencePrice *float64, get func(selector string) (string, error)) (float64, error) {
	text, err := get(rule.Selector)
	if err != nil {
		return 0, fmt.Errorf("rule extraction failed: %w", err)
	}
	price, ok := parsePriceFromTextAtIndex(text, rule.PriceTokenIndex, referencePrice)
	if !ok {
		return 0, fmt.Errorf("failed to parse price from selected block")
	}

	if referencePrice != nil && priceCents(price) == priceCents(*referencePrice) && rule.ScreenshotSelector != "" {
		if blockText, err := get(rule.ScreenshotSelector); err == nil {
			blockPrices := parseCurrencyPriceTokensFromText(blockText)
			minRatio := 0.01
			if len(blockPrices) == 0 {
				blockPrices = parsePriceTokensFromText(blockText)
				minRatio = 0.2
			}
			if salePrice, ok := chooseSalePrice(blockPrices, price, minRatio); ok {
				return salePrice, nil
			}
		}
	}

	return price, nil
}

func chooseSalePrice(prices []float64, referencePrice float64, minRatio float64) (float64, bool) {
	var (
		best  float64
		found bool
	)
	for _, price := range prices {
		if priceCents(price) >= priceCents(referencePrice) {
			continue
		}
		if minRatio > 0 && price < referencePrice*minRatio {
			continue
		}
		if !found || price < best {
			best = price
			found = true
		}
	}
	return best, found
}

func finalizePriceResult(result *extractor.ExtractionResult, fallbackCurrency string, referencePrice *float64) (float64, string, string, string, error) {
	candidate, newPrice, ok := bestPriceCandidate(result.Candidates, referencePrice)
	if !ok {
		return 0, "", "", "", fmt.Errorf("failed to parse price")
	}

	currency := candidate.Currency
	if currency == "" {
		currency = fallbackCurrency
	}
	stockStatus := result.StockStatus
	if stockStatus == "" {
		stockStatus = "unknown"
	}
	return newPrice, currency, stockStatus, extractor.RuleType(candidate.Rule), nil
}

// bestPriceCandidate picks which extraction candidate to trust when Extract returns more
// than one — e.g. a raw vs. minor-units reading of the same ambiguous JSON price field
// (see extractByRegex). Candidates aren't returned in confidence order, so naively taking
// the first one can pick a 100x-scaled misread over the correct value. An unchanged price
// (matching referencePrice) always wins first, since that's the strongest signal nothing
// actually changed; otherwise the highest-confidence candidate is used.
func bestPriceCandidate(candidates []extractor.PriceCandidate, referencePrice *float64) (extractor.PriceCandidate, float64, bool) {
	if referencePrice != nil {
		for _, c := range candidates {
			price, ok := parsePriceFromText(c.Price)
			if ok && priceCents(price) == priceCents(*referencePrice) {
				return c, price, true
			}
		}
	}

	var (
		best      extractor.PriceCandidate
		bestPrice float64
		bestConf  = -1.0
		found     bool
	)
	for _, c := range candidates {
		price, ok := parsePriceFromText(c.Price)
		if !ok {
			continue
		}
		if !found || c.Confidence > bestConf {
			best, bestPrice, bestConf, found = c, price, c.Confidence, true
		}
	}
	return best, bestPrice, found
}

func handleExtractionError(ctx context.Context, pool *pgxpool.Pool, id, errMsg string, consecutiveErrors int, checkInterval int, manualCheck bool, log zerolog.Logger) {
	if checkInterval <= 0 {
		checkInterval = 180
	}
	newConsecutive := consecutiveErrors + 1
	newStatus := "active"
	if newConsecutive >= 3 {
		newStatus = "needs_confirmation"
	}

	pool.Exec(ctx, `
		UPDATE trackers SET
			pending_price=NULL,pending_price_at=NULL,
			consecutive_errors = $2,
			last_error = $3,
			last_checked_at = now(),
			next_check_at = now() + ($5 * interval '1 minute'),
			status = $4,
			manual_check_pending = false,
			updated_at = now()
		WHERE id = $1
	`, id, newConsecutive, errMsg, newStatus, checkInterval)

	pool.Exec(ctx, `
		INSERT INTO price_points (id, tracker_id, price, currency, source, status, error_message)
		VALUES (gen_random_uuid(), $1, NULL, '', 'worker_check', 'failed', $2)
	`, id, errMsg)

	// Scheduled checks fail silently (the error only surfaces in status/history), but a
	// manual check promised the admin a result, so the failure is reported too.
	if manualCheck {
		pool.Exec(ctx, `
			INSERT INTO notifications (id, user_id, tracker_id, type, status)
			SELECT gen_random_uuid(), user_id, $1, 'extraction_failed', 'pending'
			FROM trackers WHERE id = $1
		`, id)
	}

	log.Warn().Str("tracker_id", id).Int("consecutive", newConsecutive).Msg("extraction error recorded")
}

func parsePriceFromText(text string) (float64, bool) {
	price, ok := parsePriceFromTextAtIndex(text, nil, nil)
	return price, ok
}

// parsePriceFromTextAtIndex picks a price out of a tracked block's text. The
// block's token count can change between checks when a sibling discount
// element (e.g. a crossed-out original price) appears next to the tracked
// price, which would shift what rests at the recorded tokenIndex. To guard
// against that, an unchanged price (matching referencePrice) always wins,
// and when multiple distinct prices remain the smallest is preferred, since
// a struck-through original price is never lower than the current one.
// tokenIndex is only trusted as a last resort, when neither check applies.
func parsePriceFromTextAtIndex(text string, tokenIndex *int, referencePrice *float64) (float64, bool) {
	prices := parsePriceTokensFromText(text)
	if len(prices) == 0 {
		return 0, false
	}
	if referencePrice != nil {
		for _, price := range prices {
			if priceCents(price) == priceCents(*referencePrice) {
				return price, true
			}
		}
	}
	if len(prices) > 1 {
		min := prices[0]
		for _, price := range prices[1:] {
			if price < min {
				min = price
			}
		}
		return min, true
	}
	if tokenIndex != nil && *tokenIndex >= 0 && *tokenIndex < len(prices) {
		return prices[*tokenIndex], true
	}
	return prices[0], true
}

func parsePriceTokensFromText(text string) []float64 {
	re := regexp.MustCompile(`\d+(?:[\s.,]\d+)*`)
	matches := re.FindAllString(normalizeUnicodeSpaces(text), -1)
	prices := make([]float64, 0, len(matches))
	for _, match := range matches {
		if price, ok := parsePriceToken(match); ok {
			prices = append(prices, price)
		}
	}
	return prices
}

func parseCurrencyPriceTokensFromText(text string) []float64 {
	normalized := normalizeUnicodeSpaces(text)
	patterns := []*regexp.Regexp{
		regexp.MustCompile(`(?i)(\d+(?:[\s.,]\d+)*)\s*(?:zł|pln|€|eur|\$|usd)`),
		regexp.MustCompile(`(?i)(?:zł|pln|€|eur|\$|usd)\s*(\d+(?:[\s.,]\d+)*)`),
	}

	seen := map[int64]bool{}
	var prices []float64
	for _, pattern := range patterns {
		for _, match := range pattern.FindAllStringSubmatch(normalized, -1) {
			if len(match) < 2 {
				continue
			}
			price, ok := parsePriceToken(match[1])
			if !ok {
				continue
			}
			cents := priceCents(price)
			if seen[cents] {
				continue
			}
			seen[cents] = true
			prices = append(prices, price)
		}
	}
	return prices
}

// parsePriceToken normalizes a raw price string that may use either the
// "1,660.00" (US) or "1.660,00" (EU) convention for thousands/decimal
// separators. The rightmost comma or dot is treated as the decimal point
// only when it is followed by 1-2 digits (a plausible cents value);
// otherwise every separator is treated as a thousands grouping.
func parsePriceToken(match string) (float64, bool) {
	normalized := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, match)

	decimalIdx := strings.LastIndex(normalized, ",")
	if dot := strings.LastIndex(normalized, "."); dot > decimalIdx {
		decimalIdx = dot
	}

	intPart, fracPart := normalized, ""
	if decimalIdx != -1 {
		if n := len(normalized) - decimalIdx - 1; n >= 1 && n <= 2 {
			intPart, fracPart = normalized[:decimalIdx], normalized[decimalIdx+1:]
		}
	}

	intPart = strings.NewReplacer(",", "", ".", "").Replace(intPart)
	if intPart == "" {
		return 0, false
	}
	cleaned := intPart
	if fracPart != "" {
		cleaned += "." + fracPart
	}

	price, err := strconv.ParseFloat(cleaned, 64)
	return price, err == nil && price > 0
}

func normalizeUnicodeSpaces(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, text)
}

func priceCents(price float64) int64 {
	return int64(price*100 + 0.5)
}
