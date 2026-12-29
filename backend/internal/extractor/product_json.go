package extractor

import (
	"bytes"
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/littlewell/price-tracker/internal/renderer"
	"golang.org/x/net/html"
)

const ProductJSON = "product_json"

type productRule struct {
	Type     string   `json:"type"`
	Source   string   `json:"source"`
	Path     []string `json:"path"`
	Price    string   `json:"price_path"`
	ID       string   `json:"id"`
	Currency string   `json:"currency"`
}

func NetworkRule(raw []byte) bool {
	var r productRule
	return json.Unmarshal(raw, &r) == nil && r.Type == ProductJSON && r.Source == "network"
}

var assignment = regexp.MustCompile(`^(?:window\.)?(?:__INITIAL_STATE__|__PRELOADED_STATE__|__NEXT_DATA__|__NUXT__|__APOLLO_STATE__)\s*=\s*`)
var productKey = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
var moneyValue = regexp.MustCompile(`^[0-9]{1,9}([.,][0-9]{1,2})?$`)
var moneyCode = regexp.MustCompile(`^[A-Z]{3}$`)
var skipBranch = regexp.MustCompile(`(?i)recommend|related|similar|upsell|cross.sell|history|previous|shipping|delivery|installment|analytics|cart|wishlist|recently|tracking|advert|sponsor`)

func embeddedData(page []byte) [][]byte {
	z := html.NewTokenizer(bytes.NewReader(page))
	var out [][]byte
	budget := 4 << 20
	for len(out) < 32 {
		switch z.Next() {
		case html.ErrorToken:
			return out
		case html.StartTagToken:
			name, _ := z.TagName()
			if !bytes.EqualFold(name, []byte("script")) {
				continue
			}
			ld := false
			for {
				k, v, more := z.TagAttr()
				if string(k) == "type" && bytes.Contains(bytes.ToLower(v), []byte("ld+json")) {
					ld = true
				}
				if !more {
					break
				}
			}
			if ld || z.Next() != html.TextToken {
				continue
			}
			b := bytes.TrimSpace(z.Text())
			if len(b) == 0 || len(b) > 2<<20 || len(b) > budget {
				continue
			}
			if loc := assignment.FindIndex(b); loc != nil {
				b = bytes.TrimSpace(bytes.TrimSuffix(b[loc[1]:], []byte(";")))
			}
			if len(b) > 0 && (b[0] == '{' || b[0] == '[') {
				out = append(out, bytes.Clone(b))
				budget -= len(b)
			}
		}
	}
	return out
}

func scalar(m map[string]any, keys ...string) string {
	for _, k := range keys {
		switch v := m[k].(type) {
		case string:
			if v != "" {
				return strings.TrimSpace(v)
			}
		case json.Number:
			return v.String()
		}
	}
	return ""
}

func productIdentity(m map[string]any, u *url.URL, saved string) string {
	query := u.Query()
	variant := query.Get("variant")
	if variant == "" {
		variant = query.Get("sku")
	}
	for _, k := range []string{"variantId", "sku", "articleNumber", "productId", "productID", "id", "code"} {
		id := scalar(m, k)
		if len(id) < 3 || !productKey.MatchString(id) {
			continue
		}
		if variant != "" && variant != id {
			continue
		}
		if saved != "" {
			if saved == id {
				return id
			}
			continue
		}
		for _, token := range strings.FieldsFunc(u.Path, func(c rune) bool { return strings.ContainsRune("/._-", c) }) {
			if token == id {
				return id
			}
		}
		for _, part := range strings.Split(u.Path, "/") {
			if part == id {
				return id
			}
		}
		for _, q := range []string{"sku", "productId", "id", "variant"} {
			if query.Get(q) == id {
				return id
			}
		}
	}
	return ""
}

func currentMoney(m map[string]any) (string, string, string) {
	if m["currency_minor_unit"] != nil || m["minorUnit"] != nil {
		return "", "", ""
	}
	currency := scalar(m, "currency", "currencyCode", "priceCurrency")
	for _, key := range []string{"salePrice", "finalPrice", "currentPrice", "sellingPrice", "price"} {
		v := m[key]
		if v == nil {
			continue
		}
		path := key
		value := scalar(m, key)
		if obj, ok := v.(map[string]any); ok {
			if obj["minorUnit"] != nil || obj["fractionDigits"] != nil || obj["currency_minor_unit"] != nil {
				return "", "", ""
			}
			if c := scalar(obj, "currency", "currencyCode", "priceCurrency"); c != "" {
				currency = c
			}
			for _, k := range []string{"sale", "current", "value", "amount"} {
				if obj[k] != nil {
					path += "." + k
					value = scalar(obj, k)
					break
				}
			}
		}
		if !moneyValue.MatchString(value) || !moneyCode.MatchString(currency) {
			return "", "", ""
		}
		n, _ := strconv.ParseFloat(strings.ReplaceAll(value, ",", "."), 64)
		if n <= 0 {
			return "", "", ""
		}
		return strconv.FormatFloat(n, 'f', -1, 64), currency, path
	}
	return "", "", ""
}

// DiscoverProduct reads a saved path first, matching array entries by article
// rather than index. If the schema moved, rediscover only the same article.
func DiscoverProduct(data renderer.PriceData, raw string, rule []byte) *ExtractionResult {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil
	}
	var saved productRule
	if RuleType(rule) == ProductJSON {
		if json.Unmarshal(rule, &saved) != nil || saved.ID == "" || len(saved.Path) > 24 {
			return nil
		}
	}
	type document struct {
		source string
		root   any
	}
	var docs []document
	for _, group := range []struct {
		source string
		items  [][]byte
	}{{"embedded", embeddedData(data.HTML)}, {"network", data.Responses}} {
		for _, b := range group.items {
			if !bytes.Contains(bytes.ToLower(b), []byte("price")) || !json.Valid(b) {
				continue
			}
			d := json.NewDecoder(bytes.NewReader(b))
			d.UseNumber()
			var root any
			if d.Decode(&root) == nil {
				docs = append(docs, document{group.source, root})
			}
		}
	}
	for _, replay := range []bool{true, false} {
		if replay && saved.ID == "" {
			continue
		}
		var found *ExtractionResult
		conflict := false
		budget := 50000
		for _, doc := range docs {
			if replay && saved.Source != doc.source {
				continue
			}
			var visit func(any, []string)
			visit = func(node any, path []string) {
				budget--
				if conflict || budget < 0 || len(path) > 24 {
					return
				}
				next := func(k string, v any) {
					if replay && (len(path) >= len(saved.Path) || saved.Path[len(path)] != k) {
						return
					}
					visit(v, append(path, k))
				}
				switch m := node.(type) {
				case []any:
					for _, v := range m {
						next("*", v)
						if budget < 0 || conflict {
							return
						}
					}
				case map[string]any:
					if !replay || len(path) == len(saved.Path) {
						price, currency, field := currentMoney(m)
						if price != "" && (!replay || field == saved.Price) && (saved.Currency == "" || currency == saved.Currency) {
							id := productIdentity(m, u, saved.ID)
							title := scalar(m, "name", "title", "productName")
							if id != "" && (title != "" || saved.ID != "") {
								if found != nil {
									prev := found.Candidates[0]
									if prev.Price != price || prev.Currency != currency {
										conflict = true
										return
									}
								} else {
									r, _ := json.Marshal(productRule{ProductJSON, doc.source, path, field, id, currency})
									found = &ExtractionResult{Title: title, StockStatus: "unknown", Candidates: []PriceCandidate{{Price: price, Currency: currency, Confidence: 0.95, Label: "Product JSON", SourceURL: raw, Rule: r}}}
								}
							}
						}
					}
					for k, v := range m {
						if !productKey.MatchString(k) || skipBranch.MatchString(k) {
							continue
						}
						next(k, v)
						if budget < 0 || conflict {
							return
						}
					}
				}
			}
			visit(doc.root, nil)
		}
		if conflict || budget < 0 {
			return nil
		}
		if found != nil {
			return found
		}
	}
	return nil
}

// Observe separate representations of the price. Never count the same source
// twice or use a price without its currency as corroboration.
func PriceEvidence(data renderer.PriceData, raw, method string, rule []byte) []PriceCandidate {
	var out []PriceCandidate
	if len(data.HTML) > 0 {
		doc, err := html.Parse(bytes.NewReader(data.HTML))
		if err == nil {
			if ld := extractJSONLD(doc); ld != nil && method != "json_ld" {
				out = append(out, PriceCandidate{Price: ld.Offers.Price, Currency: ld.Offers.PriceCurrency})
			}
			if method != "meta_tag" {
				_, _, p, c, _ := extractMetaTags(doc)
				out = append(out, PriceCandidate{Price: p, Currency: c})
			}
		}
	}
	if method == ProductJSON {
		if NetworkRule(rule) {
			data.Responses = nil
		} else {
			data.HTML = nil
		}
	}
	if r := DiscoverProduct(data, raw, nil); r != nil {
		out = append(out, r.Candidates...)
	}
	return out
}

func HasStructuredPrice(body []byte, raw string) bool {
	r, _ := NewAttribute().Extract(body, raw)
	if r == nil {
		return false
	}
	for _, c := range r.Candidates {
		if RuleType(c.Rule) == "json_ld" || RuleType(c.Rule) == "meta_tag" {
			return true
		}
	}
	return false
}
