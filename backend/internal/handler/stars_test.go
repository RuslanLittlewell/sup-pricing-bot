package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/littlewell/price-tracker/internal/config"
	"github.com/littlewell/price-tracker/internal/telegram"
)

const (
	payerID = 500
	adminID = 900
)

// botAPI is a stand-in for api.telegram.org that records every call.
type botAPI struct {
	sync.Mutex
	calls []botAPICall
}

type botAPICall struct {
	method string
	body   map[string]any
}

func (b *botAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	raw, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(raw, &body)
	method := path.Base(r.URL.Path)
	b.Lock()
	b.calls = append(b.calls, botAPICall{method, body})
	b.Unlock()
	if method == "createInvoiceLink" {
		fmt.Fprintf(w, `{"ok":true,"result":"https://t.me/$%s"}`, body["payload"])
		return
	}
	fmt.Fprint(w, `{"ok":true,"result":{}}`)
}

// take returns the recorded calls to method and forgets all calls.
func (b *botAPI) take(method string) []map[string]any {
	b.Lock()
	defer b.Unlock()
	var out []map[string]any
	for _, c := range b.calls {
		if c.method == method {
			out = append(out, c.body)
		}
	}
	b.calls = nil
	return out
}

type starsEnv struct {
	t       *testing.T
	pool    *pgxpool.Pool
	api     *botAPI
	tg      *telegram.Client
	cfg     *config.Config
	webhook http.HandlerFunc
}

func newStarsEnv(t *testing.T) *starsEnv {
	pool := newRecheckTestPool(t)
	for _, table := range []string{"star_payments", "telegram_processed_updates"} {
		if _, err := pool.Exec(context.Background(), "DELETE FROM "+table); err != nil {
			t.Fatal(err)
		}
	}
	api := &botAPI{}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	tg := telegram.NewClientWithURL("123:token", server.URL)
	cfg := &config.Config{AdminTelegramIDs: []int64{adminID}, StarsPriceBasic: 150, StarsPricePro: 350}
	return &starsEnv{t, pool, api, tg, cfg, TelegramWebhook(pool, cfg, tg, zerolog.Nop(), nil)}
}

func (e *starsEnv) post(update string) int {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/telegram/webhook", strings.NewReader(update))
	req.Header.Set("X-Telegram-Bot-Api-Secret-Token", e.tg.WebhookSecret())
	rec := httptest.NewRecorder()
	e.webhook(rec, req)
	return rec.Code
}

const payerJSON = `{"id":500,"first_name":"Ann <b>","username":"ann","language_code":"ru"}`

func (e *starsEnv) start() {
	e.t.Helper()
	if code := e.post(`{"callback_query":{"id":"c","from":` + payerJSON + `,"message":{"chat":{"id":500}},"data":"lang:ru"}}`); code != 200 {
		e.t.Fatalf("start: status %d", code)
	}
}

func (e *starsEnv) pay(plan, chargeID string, expires time.Time, first bool) {
	e.t.Helper()
	price, _ := starsPrice(e.cfg, plan)
	update := fmt.Sprintf(`{"message":{"from":%s,"chat":{"id":500},"successful_payment":{"currency":"XTR","total_amount":%d,
		"invoice_payload":"stars_sub:%s","subscription_expiration_date":%d,"is_recurring":true,"is_first_recurring":%t,
		"telegram_payment_charge_id":"%s"}}}`, payerJSON, price, plan, expires.Unix(), first, chargeID)
	if code := e.post(update); code != 200 {
		e.t.Fatalf("payment %s: status %d", chargeID, code)
	}
}

func (e *starsEnv) preCheckout(plan string, stars int) (ok bool, message string) {
	e.t.Helper()
	e.api.take("")
	e.post(fmt.Sprintf(`{"pre_checkout_query":{"id":"q","from":%s,"currency":"XTR","total_amount":%d,"invoice_payload":"stars_sub:%s"}}`, payerJSON, stars, plan))
	answers := e.api.take("answerPreCheckoutQuery")
	if len(answers) != 1 {
		e.t.Fatalf("pre-checkout answers = %d, want 1", len(answers))
	}
	message, _ = answers[0]["error_message"].(string)
	return answers[0]["ok"].(bool), message
}

func (e *starsEnv) wantPlan(plan, status, chargeID string, expires time.Time) {
	e.t.Helper()
	sub, err := getSubscription(context.Background(), e.pool, "tg_500", false)
	if err != nil {
		e.t.Fatal(err)
	}
	if sub.planCode != plan || sub.status != status || sub.chargeID != chargeID || sub.expiresAt == nil || !sub.expiresAt.Equal(expires.Truncate(time.Second)) {
		e.t.Fatalf("subscription = %+v (expires %v), want %s/%s/%s until %v", sub, sub.expiresAt, plan, status, chargeID, expires)
	}
}

func TestWebhookRejectsForgedPayment(t *testing.T) {
	tg := telegram.NewClient("123:token")
	webhook := TelegramWebhook(nil, &config.Config{}, tg, zerolog.Nop(), nil)
	for _, token := range []string{"", "guess"} {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"message":{"successful_payment":{"invoice_payload":"stars_sub:pro"}}}`))
		req.Header.Set("X-Telegram-Bot-Api-Secret-Token", token)
		rec := httptest.NewRecorder()
		webhook(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("token %q: status %d, want 401", token, rec.Code)
		}
	}
}

func TestAdminHearsAboutNewUserOnce(t *testing.T) {
	e := newStarsEnv(t)
	e.start()
	var toAdmin []string
	for _, m := range e.api.take("sendMessage") {
		if m["chat_id"] == float64(adminID) {
			toAdmin = append(toAdmin, m["text"].(string))
		}
	}
	if len(toAdmin) != 1 || !strings.Contains(toAdmin[0], "@ann") || !strings.Contains(toAdmin[0], "Ann &lt;b&gt;") || strings.Contains(toAdmin[0], "%!") {
		t.Fatalf("admin messages = %q", toAdmin)
	}

	e.start() // changing the language later is not a new user
	for _, m := range e.api.take("sendMessage") {
		if m["chat_id"] == float64(adminID) {
			t.Fatalf("admin notified again: %v", m["text"])
		}
	}
}

func TestStarsSubscriptionLifecycle(t *testing.T) {
	e := newStarsEnv(t)
	ctx := context.Background()
	e.start()
	if _, err := e.pool.Exec(ctx, `
		INSERT INTO trackers (user_id, url, normalized_url, domain, initial_price, currency, check_interval_minutes)
		VALUES ('tg_500', 'https://s.example/1', 'https://s.example/1', 's.example', 1, 'PLN', 300)
	`); err != nil {
		t.Fatal(err)
	}
	month1, month2 := time.Now().Add(30*24*time.Hour), time.Now().Add(60*24*time.Hour)

	if ok, msg := e.preCheckout("basic", 150); !ok {
		t.Fatalf("first purchase declined: %s", msg)
	}
	e.pay("basic", "b1", month1, true)
	e.wantPlan("basic", "active", "b1", month1)
	var interval int
	if err := e.pool.QueryRow(ctx, `SELECT check_interval_minutes FROM trackers WHERE user_id = 'tg_500'`).Scan(&interval); err != nil || interval != 150 {
		t.Fatalf("interval = %d (%v), want 150", interval, err)
	}
	if msgs := e.api.take("sendMessage"); len(msgs) != 1 || strings.Contains(msgs[0]["text"].(string), "%!") {
		t.Fatalf("messages after payment = %v", msgs)
	}

	// Telegram redelivers updates.
	e.pay("basic", "b1", month1, true)
	if msgs := e.api.take("sendMessage"); len(msgs) != 0 {
		t.Fatalf("duplicate delivery sent %v", msgs)
	}

	if ok, _ := e.preCheckout("basic", 150); ok {
		t.Fatal("a second Basic subscription was allowed")
	}
	if activated, err := activateTrial(ctx, e.pool, "tg_500"); err != nil || activated {
		t.Fatalf("trial replaced a paid plan: %v %v", activated, err)
	}

	// The renewal has its own charge id, but the subscription keeps its first one.
	e.pay("basic", "b2", month2, false)
	e.wantPlan("basic", "active", "b1", month2)

	e.post(`{"subscription":{"user":` + payerJSON + `,"invoice_payload":"stars_sub:basic","state":"canceled"}}`)
	e.wantPlan("basic", "cancelled", "b1", month2)

	// Upgrading stops the old subscription from renewing.
	if ok, msg := e.preCheckout("pro", 350); !ok {
		t.Fatalf("upgrade declined: %s", msg)
	}
	e.pay("pro", "p1", month1, true)
	e.wantPlan("pro", "active", "p1", month1)
	if c := e.api.take("editUserStarSubscription"); len(c) != 1 || c[0]["telegram_payment_charge_id"] != "b1" || c[0]["is_canceled"] != true {
		t.Fatalf("cancellations = %v, want b1", c)
	}

	// A stray Basic charge must not downgrade Pro, and someone has to refund it.
	e.pay("basic", "b3", month2, false)
	e.wantPlan("pro", "active", "p1", month1)
	msgs := e.api.take("sendMessage")
	if len(msgs) != 1 || msgs[0]["chat_id"] != float64(adminID) || !strings.Contains(msgs[0]["text"].(string), "b3") {
		t.Fatalf("messages after stray charge = %v", msgs)
	}

	refund := func(chargeID string) {
		if code := e.post(`{"message":{"refunded_payment":{"currency":"XTR","telegram_payment_charge_id":"` + chargeID + `"}}}`); code != 200 {
			t.Fatalf("refund %s: status %d", chargeID, code)
		}
	}
	refund("b3")
	e.wantPlan("pro", "active", "p1", month1)
	refund("p1")
	if limits := getPlanLimits(ctx, e.pool, "tg_500"); limits.code != "free" {
		t.Fatalf("plan after refund = %s, want free", limits.code)
	}
}

func TestPreCheckoutRefusesOldPrice(t *testing.T) {
	e := newStarsEnv(t)
	e.start()
	if ok, msg := e.preCheckout("pro", 1); ok || msg != tr("ru", "payment_outdated") {
		t.Fatalf("ok = %v, message = %q", ok, msg)
	}
	if ok, _ := e.preCheckout("admin", 0); ok {
		t.Fatal("admin plan is not for sale")
	}

	// A subscription bought at an old price keeps renewing at it.
	e.pay("basic", "b1", time.Now().Add(time.Hour), true)
	e.cfg.StarsPriceBasic = 200
	if ok, msg := e.preCheckout("basic", 150); !ok {
		t.Fatalf("renewal at the old price declined: %s", msg)
	}
}

func TestFailedPaymentIsRedelivered(t *testing.T) {
	e := newStarsEnv(t)
	e.start()
	e.pool.Close()
	code := e.post(`{"message":{"from":` + payerJSON + `,"successful_payment":{"currency":"XTR","total_amount":150,"invoice_payload":"stars_sub:basic","telegram_payment_charge_id":"b1"}}}`)
	if code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 so Telegram retries", code)
	}
}

func TestPlansMenuOffersOnlyUpgrades(t *testing.T) {
	e := newStarsEnv(t)
	e.start()
	links := func() string {
		e.api.take("")
		sendPlansMenu(context.Background(), e.pool, e.cfg, e.tg, payerID, "tg_500", "ru", zerolog.Nop())
		raw, _ := json.Marshal(e.api.take("sendMessage"))
		return string(raw)
	}
	if menu := links(); !strings.Contains(menu, "stars_sub:basic") || !strings.Contains(menu, "stars_sub:pro") || !strings.Contains(menu, "activate_trial") || strings.Contains(menu, "%!") {
		t.Fatalf("free menu = %s", menu)
	}
	e.pay("basic", "b1", time.Now().Add(240*time.Hour), true)
	if menu := links(); strings.Contains(menu, "stars_sub:basic") || !strings.Contains(menu, "stars_sub:pro") || strings.Contains(menu, "activate_trial") {
		t.Fatalf("basic menu = %s", menu)
	}
}

// Every language must have every text, or users see a mix of languages.
func TestBotTextsAreTranslated(t *testing.T) {
	for lang, texts := range botTexts {
		for key, english := range botTexts["en"] {
			text, ok := texts[key]
			if !ok {
				t.Errorf("%s: missing %q", lang, key)
			}
			if strings.Count(text, "%") != strings.Count(english, "%") && strings.HasPrefix(key, "p") && !strings.HasSuffix(key, "frequency") {
				t.Errorf("%s: %q has different placeholders", lang, key)
			}
		}
	}
}
