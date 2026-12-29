package main

import (
	"testing"
	"time"

	"github.com/littlewell/price-tracker/internal/extractor"
	"github.com/littlewell/price-tracker/internal/renderer"
)

func TestPriceEvidence(t *testing.T) {
	data := renderer.PriceData{HTML: []byte(`<meta property="product:price:amount" content="79.99"><meta property="product:price:currency" content="PLN">`)}
	for _, test := range []struct {
		method       string
		price        float64
		ok, conflict bool
	}{
		{"meta_tag", 79.99, false, false},
		{extractor.ProductJSON, 79.99, true, false},
		{"gemini_url_context", 99, false, true},
	} {
		evidence := extractor.PriceEvidence(data, "https://shop.example/1234", test.method, nil)
		ok, err := compareEvidence(test.price, "PLN", evidence)
		if ok != test.ok || (err != nil) != test.conflict {
			t.Fatal(test, ok, err)
		}
	}
}

func TestPendingPrice(t *testing.T) {
	pool := newTrialTestPool(t)
	seedTrialUser(t, pool, "review", time.Now().Add(time.Hour), "1234")
	ctx := t.Context()
	var id string
	if err := pool.QueryRow(ctx, "SELECT id FROM trackers").Scan(&id); err != nil {
		t.Fatal(err)
	}
	v := priceReview{data: renderer.PriceData{HTML: []byte("<html></html>")}}
	check := func(price float64, want bool) {
		t.Helper()
		ok, err := v.approve(ctx, pool, nil, id, "https://shop.example/p/1234", "gemini_url_context", "PLN", price)
		if err != nil || ok != want {
			t.Fatal(ok, err)
		}
	}
	check(80, false)
	check(80, false)
	check(79, false)
	var unchanged bool
	if err := pool.QueryRow(ctx, `SELECT current_price=100 AND pending_price=79 AND NOT EXISTS(SELECT FROM price_points) AND NOT EXISTS(SELECT FROM notifications) FROM trackers`).Scan(&unchanged); err != nil || !unchanged {
		t.Fatal(unchanged, err)
	}
	if _, err := pool.Exec(ctx, "UPDATE trackers SET pending_price_at=now()-interval '3 minutes'"); err != nil {
		t.Fatal(err)
	}
	check(79, true)
	current := 100.0
	if err := persistPrice(ctx, pool, id, nil, []byte(`{"type":"product_json","id":"1234"}`), 79, "PLN", "unknown", extractor.ProductJSON, "render", &current, nil, 60, false); err != nil {
		t.Fatal(err)
	}
	var committed bool
	if err := pool.QueryRow(ctx, `SELECT current_price=79 AND pending_price IS NULL AND extraction_rule->>'id'='1234' AND (SELECT count(*) FROM price_points)=1 AND (SELECT count(*) FROM notifications)=1 FROM trackers`).Scan(&committed); err != nil || !committed {
		t.Fatal(committed, err)
	}
	current = 79
	if err := persistPrice(ctx, pool, id, nil, nil, 79, "PLN", "unknown", "meta_tag", "http", &current, nil, 60, false); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT extraction_rule->>'id'='1234' AND (SELECT count(*) FROM notifications)=1 FROM trackers`).Scan(&committed); err != nil || !committed {
		t.Fatal(committed, err)
	}
}
