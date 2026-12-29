package telegram

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
)

// StarsCurrency is Telegram's currency code for Telegram Stars. Stars have no fractional
// units, so amounts are whole Stars.
const StarsCurrency = "XTR"

// starsSubscriptionPeriod is the only period Telegram accepts for a Stars subscription.
const starsSubscriptionPeriod = 30 * 24 * 60 * 60

type PreCheckoutQuery struct {
	ID             string `json:"id"`
	From           User   `json:"from"`
	Currency       string `json:"currency"`
	TotalAmount    int    `json:"total_amount"`
	InvoicePayload string `json:"invoice_payload"`
}

type SuccessfulPayment struct {
	Currency                   string `json:"currency"`
	TotalAmount                int    `json:"total_amount"`
	InvoicePayload             string `json:"invoice_payload"`
	SubscriptionExpirationDate int64  `json:"subscription_expiration_date"`
	IsRecurring                bool   `json:"is_recurring"`
	IsFirstRecurring           bool   `json:"is_first_recurring"`
	TelegramPaymentChargeID    string `json:"telegram_payment_charge_id"`
}

type RefundedPayment struct {
	Currency                string `json:"currency"`
	TotalAmount             int    `json:"total_amount"`
	InvoicePayload          string `json:"invoice_payload"`
	TelegramPaymentChargeID string `json:"telegram_payment_charge_id"`
}

// SubscriptionUpdated is the Bot API's BotSubscriptionUpdated: the user cancelled or
// re-enabled a Stars subscription in Telegram, or its renewal could not be charged.
type SubscriptionUpdated struct {
	User           User   `json:"user"`
	InvoicePayload string `json:"invoice_payload"`
	State          string `json:"state"` // "canceled", "active" or "failed"
}

type labeledPrice struct {
	Label  string `json:"label"`
	Amount int    `json:"amount"`
}

// CreateStarsSubscriptionLink returns a link that opens Telegram's payment sheet for a
// subscription renewing every 30 days. The link is not tied to a user: whoever opens it
// pays for themselves, and payload comes back in the payment updates.
func (c *Client) CreateStarsSubscriptionLink(title, description, payload string, stars int) (string, error) {
	var link string
	err := c.call("createInvoiceLink", map[string]any{
		"title":               title,
		"description":         description,
		"payload":             payload,
		"provider_token":      "",
		"currency":            StarsCurrency,
		"prices":              []labeledPrice{{Label: title, Amount: stars}},
		"subscription_period": starsSubscriptionPeriod,
	}, &link)
	return link, err
}

// AnswerPreCheckoutQuery approves the payment when problem is empty, and otherwise declines
// it with problem as the reason Telegram shows the user. Telegram drops the payment if no
// answer arrives within 10 seconds.
func (c *Client) AnswerPreCheckoutQuery(queryID, problem string) error {
	body := map[string]any{"pre_checkout_query_id": queryID, "ok": problem == ""}
	if problem != "" {
		body["error_message"] = problem
	}
	return c.call("answerPreCheckoutQuery", body, nil)
}

// CancelStarsSubscription stops a user's subscription from renewing. chargeID is the
// payment that started it.
func (c *Client) CancelStarsSubscription(userID int64, chargeID string) error {
	return c.call("editUserStarSubscription", map[string]any{
		"user_id":                    userID,
		"telegram_payment_charge_id": chargeID,
		"is_canceled":                true,
	}, nil)
}

// call posts body to a Bot API method and decodes its result into result, unless nil.
func (c *Client) call(method string, body, result any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("%s: marshal request: %w", method, err)
	}
	resp, err := c.client.Post(c.BaseURL()+"/"+method, "application/json", bytes.NewReader(data))
	if err != nil {
		// A *url.Error prints the request URL, which contains the bot token; keep only the
		// cause so the token doesn't end up in the logs.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()

	var apiResp APIResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return fmt.Errorf("%s: parse response: %w", method, err)
	}
	if !apiResp.Ok {
		return fmt.Errorf("%s: telegram api error: %s", method, apiResp.Description)
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(apiResp.Result, result); err != nil {
		return fmt.Errorf("%s: parse result: %w", method, err)
	}
	return nil
}
