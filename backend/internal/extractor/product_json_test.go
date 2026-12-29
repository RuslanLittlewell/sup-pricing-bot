package extractor

import (
	"github.com/littlewell/price-tracker/internal/renderer"
	"strings"
	"testing"
)

func TestDiscoverProduct(t *testing.T) {
	const target = "https://shop.example/jeans-12345"
	const item = `{"name":"Jeans","sku":"12345","price":{"current":"119,99","original":200,"currency":"PLN"}}`
	page := renderer.PriceData{HTML: []byte(`<script>window.__INITIAL_STATE__ = {"data":[` + item + `]};</script>`)}
	if DiscoverProduct(page, target+"?variant=99999", nil) != nil {
		t.Fatal("wrong variant")
	}
	a := DiscoverProduct(page, target, nil)
	if a == nil || a.Candidates[0].Price != "119.99" {
		t.Fatal(a)
	}
	rule := a.Candidates[0].Rule
	other := strings.ReplaceAll(item, "12345", "44444")
	changed := strings.ReplaceAll(item, "119,99", "89.99")
	for _, body := range []string{`{"data":[` + other + "," + changed + `]}`, `{"moved":` + changed + `}`} {
		b := DiscoverProduct(renderer.PriceData{Responses: [][]byte{[]byte(body)}}, target, rule)
		if b == nil || b.Candidates[0].Price != "89.99" || !NetworkRule(b.Candidates[0].Rule) {
			t.Fatal(b)
		}
	}
	for _, bad := range []string{other, `{"recommendations":[` + item + `]}`, "[" + item + "," + changed + "]", strings.ReplaceAll(item, "PLN", "EUR"), strings.ReplaceAll(item, "119,99", "0")} {
		if DiscoverProduct(renderer.PriceData{Responses: [][]byte{[]byte(bad)}}, target, rule) != nil {
			t.Fatal(bad)
		}
	}
}
