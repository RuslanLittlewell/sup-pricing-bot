package telegram

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strconv"
	"time"
)

const defaultAPIURL = "https://api.telegram.org"

type Client struct {
	token  string
	apiURL string
	client *http.Client
}

type SendMessageRequest struct {
	ChatID      int64           `json:"chat_id"`
	Text        string          `json:"text"`
	ParseMode   string          `json:"parse_mode,omitempty"`
	ReplyMarkup json.RawMessage `json:"reply_markup,omitempty"`
}

type SetWebhookRequest struct {
	URL            string   `json:"url"`
	SecretToken    string   `json:"secret_token"`
	AllowedUpdates []string `json:"allowed_updates"`
}

type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type SetMyCommandsRequest struct {
	Commands     []BotCommand `json:"commands"`
	LanguageCode string       `json:"language_code,omitempty"`
}

type Update struct {
	UpdateID         int                  `json:"update_id"`
	Message          *Message             `json:"message,omitempty"`
	CallbackQuery    *CallbackQuery       `json:"callback_query,omitempty"`
	PreCheckoutQuery *PreCheckoutQuery    `json:"pre_checkout_query,omitempty"`
	Subscription     *SubscriptionUpdated `json:"subscription,omitempty"`
}

type Message struct {
	MessageID         int                `json:"message_id"`
	Text              string             `json:"text"`
	From              User               `json:"from"`
	Chat              Chat               `json:"chat"`
	SuccessfulPayment *SuccessfulPayment `json:"successful_payment,omitempty"`
	RefundedPayment   *RefundedPayment   `json:"refunded_payment,omitempty"`
}

type Chat struct {
	ID int64 `json:"id"`
}

type CallbackQuery struct {
	ID      string  `json:"id"`
	From    User    `json:"from"`
	Message Message `json:"message"`
	Data    string  `json:"data"`
}

type User struct {
	ID        int64   `json:"id"`
	Username  *string `json:"username"`
	FirstName string  `json:"first_name"`
	LastName  *string `json:"last_name"`
	// LanguageCode is the language of the user's Telegram app, not the one picked in the bot.
	LanguageCode string `json:"language_code"`
}

type APIResponse struct {
	Ok          bool            `json:"ok"`
	Description string          `json:"description,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
}

func NewClient(token string) *Client {
	return NewClientWithURL(token, defaultAPIURL)
}

// NewClientWithURL points the client at another Bot API host, e.g. a test server.
func NewClientWithURL(token, apiURL string) *Client {
	return &Client{
		token:  token,
		apiURL: apiURL,
		client: &http.Client{
			Timeout: 15 * time.Second,
		},
	}
}

func (c *Client) BaseURL() string {
	return fmt.Sprintf("%s/bot%s", c.apiURL, c.token)
}

func (c *Client) SendMessage(chatID int64, text string) error {
	return c.SendMessageWithMarkup(chatID, text, nil)
}

func (c *Client) SendMessageWithMarkup(chatID int64, text string, replyMarkup json.RawMessage) error {
	body := SendMessageRequest{
		ChatID:      chatID,
		Text:        text,
		ParseMode:   "HTML",
		ReplyMarkup: replyMarkup,
	}

	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	resp, err := c.client.Post(c.BaseURL()+"/sendMessage", "application/json", bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("send message: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}

	if !apiResp.Ok {
		return fmt.Errorf("telegram api error: %s", apiResp.Description)
	}

	return nil
}

type sentMessage struct {
	MessageID int `json:"message_id"`
}

// SendMessageWithMarkupGetID is SendMessageWithMarkup's counterpart for callers that need
// the sent message's ID back (e.g. to delete it later — see DeleteMessage).
func (c *Client) SendMessageWithMarkupGetID(chatID int64, text string, replyMarkup json.RawMessage) (int, error) {
	body := SendMessageRequest{
		ChatID:      chatID,
		Text:        text,
		ParseMode:   "HTML",
		ReplyMarkup: replyMarkup,
	}
	data, err := json.Marshal(body)
	if err != nil {
		return 0, fmt.Errorf("marshal request: %w", err)
	}

	resp, err := c.client.Post(c.BaseURL()+"/sendMessage", "application/json", bytes.NewReader(data))
	if err != nil {
		return 0, fmt.Errorf("send message: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return 0, fmt.Errorf("parse response: %w", err)
	}
	if !apiResp.Ok {
		return 0, fmt.Errorf("telegram api error: %s", apiResp.Description)
	}

	var sent sentMessage
	if err := json.Unmarshal(apiResp.Result, &sent); err != nil {
		return 0, fmt.Errorf("parse sent message: %w", err)
	}
	return sent.MessageID, nil
}

// SendMessageGetID sends a plain text message and returns its message_id, so a later
// EditMessageText call can update it in place (e.g. a progress notice during a slow
// operation) instead of sending a new message.
func (c *Client) SendMessageGetID(chatID int64, text string) (int, error) {
	body := SendMessageRequest{
		ChatID:    chatID,
		Text:      text,
		ParseMode: "HTML",
	}
	data, err := json.Marshal(body)
	if err != nil {
		return 0, fmt.Errorf("marshal request: %w", err)
	}

	resp, err := c.client.Post(c.BaseURL()+"/sendMessage", "application/json", bytes.NewReader(data))
	if err != nil {
		return 0, fmt.Errorf("send message: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return 0, fmt.Errorf("parse response: %w", err)
	}
	if !apiResp.Ok {
		return 0, fmt.Errorf("telegram api error: %s", apiResp.Description)
	}

	var sent sentMessage
	if err := json.Unmarshal(apiResp.Result, &sent); err != nil {
		return 0, fmt.Errorf("parse sent message: %w", err)
	}
	return sent.MessageID, nil
}

type editMessageTextRequest struct {
	ChatID    int64  `json:"chat_id"`
	MessageID int    `json:"message_id"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode,omitempty"`
}

// EditMessageText updates the text of a previously sent message in place — used to turn
// a "searching..." status message into a "this is taking a bit longer" notice without
// putting a new message into the chat for every progress update.
func (c *Client) EditMessageText(chatID int64, messageID int, text string) error {
	body := editMessageTextRequest{
		ChatID:    chatID,
		MessageID: messageID,
		Text:      text,
		ParseMode: "HTML",
	}
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	resp, err := c.client.Post(c.BaseURL()+"/editMessageText", "application/json", bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("edit message: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	if !apiResp.Ok {
		return fmt.Errorf("telegram api error: %s", apiResp.Description)
	}
	return nil
}

type deleteMessageRequest struct {
	ChatID    int64 `json:"chat_id"`
	MessageID int   `json:"message_id"`
}

// DeleteMessage removes a message the bot previously sent — used e.g. to remove a
// tracker's card from the list in place, instead of resending the whole list.
func (c *Client) DeleteMessage(chatID int64, messageID int) error {
	body := deleteMessageRequest{ChatID: chatID, MessageID: messageID}
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}

	resp, err := c.client.Post(c.BaseURL()+"/deleteMessage", "application/json", bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("delete message: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	if !apiResp.Ok {
		return fmt.Errorf("telegram api error: %s", apiResp.Description)
	}
	return nil
}

func (c *Client) SendPhoto(chatID int64, photo []byte, caption string) error {
	return c.SendPhotoWithMarkup(chatID, photo, caption, nil)
}

func (c *Client) SendPhotoWithMarkup(chatID int64, photo []byte, caption string, replyMarkup json.RawMessage) error {
	return c.sendMultipart("sendPhoto", "photo", "price-block.png", chatID, photo, caption, replyMarkup)
}

func (c *Client) SendDocumentWithMarkup(chatID int64, document []byte, caption string, replyMarkup json.RawMessage) error {
	return c.sendMultipart("sendDocument", "document", "price-block.png", chatID, document, caption, replyMarkup)
}

func (c *Client) sendMultipart(method, fileField, fileName string, chatID int64, file []byte, caption string, replyMarkup json.RawMessage) error {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	if err := writer.WriteField("chat_id", strconv.FormatInt(chatID, 10)); err != nil {
		return fmt.Errorf("write chat id: %w", err)
	}
	if caption != "" {
		if err := writer.WriteField("caption", caption); err != nil {
			return fmt.Errorf("write caption: %w", err)
		}
		if err := writer.WriteField("parse_mode", "HTML"); err != nil {
			return fmt.Errorf("write parse mode: %w", err)
		}
	}
	if len(replyMarkup) > 0 {
		if err := writer.WriteField("reply_markup", string(replyMarkup)); err != nil {
			return fmt.Errorf("write reply markup: %w", err)
		}
	}

	part, err := writer.CreateFormFile(fileField, fileName)
	if err != nil {
		return fmt.Errorf("create %s form: %w", fileField, err)
	}
	if _, err := part.Write(file); err != nil {
		return fmt.Errorf("write %s: %w", fileField, err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("close multipart: %w", err)
	}

	req, err := http.NewRequest("POST", c.BaseURL()+"/"+method, &body)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	if !apiResp.Ok {
		return fmt.Errorf("telegram api error: %s", apiResp.Description)
	}

	return nil
}

func (c *Client) AnswerCallbackQuery(callbackID string) error {
	body := map[string]string{"callback_query_id": callbackID}
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal callback answer: %w", err)
	}

	resp, err := c.client.Post(c.BaseURL()+"/answerCallbackQuery", "application/json", bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("answer callback: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	if !apiResp.Ok {
		return fmt.Errorf("telegram api error: %s", apiResp.Description)
	}

	return nil
}

// webhookUpdates lists every update type the bot handles. It is always sent explicitly:
// when omitted, Telegram silently keeps whatever list an earlier setWebhook call left
// behind, and a list without pre_checkout_query would make every payment time out.
var webhookUpdates = []string{"message", "callback_query", "pre_checkout_query", "subscription"}

// WebhookSecret is the value Telegram echoes back in X-Telegram-Bot-Api-Secret-Token on
// every webhook request, proving the update came from Telegram. Without it, anyone who
// knows the webhook URL could post a made-up successful_payment and get a paid plan. It is
// derived from the bot token, so there is no separate secret to configure or forget.
func (c *Client) WebhookSecret() string {
	mac := hmac.New(sha256.New, []byte(c.token))
	mac.Write([]byte("telegram-webhook"))
	return hex.EncodeToString(mac.Sum(nil))
}

func (c *Client) SetWebhook(url string) error {
	return c.call("setWebhook", SetWebhookRequest{
		URL:            url,
		SecretToken:    c.WebhookSecret(),
		AllowedUpdates: webhookUpdates,
	}, nil)
}

func (c *Client) SetMyCommands(commands []BotCommand, languageCode string) error {
	body := SetMyCommandsRequest{Commands: commands, LanguageCode: languageCode}
	data, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("marshal commands: %w", err)
	}

	resp, err := c.client.Post(c.BaseURL()+"/setMyCommands", "application/json", bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("set my commands: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return fmt.Errorf("parse response: %w", err)
	}
	if !apiResp.Ok {
		return fmt.Errorf("set my commands failed: %s", apiResp.Description)
	}

	return nil
}

func (c *Client) GetMe() (*User, error) {
	resp, err := c.client.Get(c.BaseURL() + "/getMe")
	if err != nil {
		return nil, fmt.Errorf("get me: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	var apiResp APIResponse
	if err := json.Unmarshal(respBody, &apiResp); err != nil {
		return nil, fmt.Errorf("parse response: %w", err)
	}

	if !apiResp.Ok {
		return nil, fmt.Errorf("get me failed: %s", apiResp.Description)
	}

	var user User
	if err := json.Unmarshal(apiResp.Result, &user); err != nil {
		return nil, fmt.Errorf("parse user: %w", err)
	}

	return &user, nil
}
