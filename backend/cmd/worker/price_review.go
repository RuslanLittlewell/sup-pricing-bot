package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/littlewell/price-tracker/internal/extractor"
	"github.com/littlewell/price-tracker/internal/renderer"
	"github.com/littlewell/price-tracker/internal/security"
)

type priceReview struct {
	data renderer.PriceData
	rule json.RawMessage
}

func (v *priceReview) discover(ctx context.Context, r *renderer.Renderer, target string, saved []byte, render bool) *extractor.ExtractionResult {
	result := extractor.DiscoverProduct(v.data, target, saved)
	if result == nil && render && r != nil && security.ValidateURL(target) == nil {
		if data, err := r.RenderPrices(ctx, target); err == nil {
			v.data = data
			result = extractor.DiscoverProduct(data, target, saved)
		}
	}
	if result != nil {
		v.rule = result.Candidates[0].Rule
	}
	return result
}

func compareEvidence(price float64, currency string, evidence []extractor.PriceCandidate) (bool, error) {
	matched := false
	for _, c := range evidence {
		if !strings.EqualFold(currency, c.Currency) || currency == "" {
			continue
		}
		n, ok := parsePriceFromText(c.Price)
		if !ok || n <= 0 {
			continue
		}
		if priceCents(n) != priceCents(price) {
			return false, fmt.Errorf("conflicting product prices for %s", currency)
		}
		matched = true
	}
	return matched, nil
}

// A single uncorroborated observation is never published. When the store
// exposes only one source, require a second observation on a later check.
func (v *priceReview) approve(ctx context.Context, pool *pgxpool.Pool, fetcher *extractor.PageFetcher, id, target, method, currency string, price float64) (bool, error) {
	if len(v.data.HTML) == 0 {
		v.data.HTML, _, _ = fetcher.Fetch(target)
	}
	evidence := extractor.PriceEvidence(v.data, target, method, v.rule)
	if ok, err := compareEvidence(price, currency, evidence); ok || err != nil {
		return ok, err
	}
	var repeated bool
	err := pool.QueryRow(ctx, `SELECT COALESCE(pending_price=$2 AND pending_price_at BETWEEN now()-interval '24 hours' AND now()-interval '2 minutes',false) FROM trackers WHERE id=$1`, id, price).Scan(&repeated)
	if err != nil || repeated {
		return repeated, err
	}
	_, err = pool.Exec(ctx, `UPDATE trackers SET pending_price=$2,
 pending_price_at=CASE WHEN pending_price=$2 AND pending_price_at>now()-interval '24 hours' THEN pending_price_at ELSE now() END,
 last_checked_at=now(),next_check_at=now()+interval '3 minutes',updated_at=now()
 WHERE id=$1`, id, price)
	return false, err
}

func needsReview(method string) bool {
	switch method {
	case extractor.ProductJSON, "css_text", "dom_attribute", "json_ld", "meta_tag", "microdata", "regex":
		return true
	}
	return isSearchFallbackRuleType(method)
}
