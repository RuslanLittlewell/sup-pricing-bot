package extractor

import (
	"os"
	"testing"
)

const hmTestURL = "https://www2.hm.com/pl_pl/productpage.1045459086.html"

func TestHMPrice(t *testing.T) {
	data := `{"article":"1045459086","title":"Jeans","price":119.99,"currency":"PLN"}`
	r := parseHMPrice(hmTestURL+"?x=1", data)
	if r == nil || len(r.Candidates) != 1 || r.Candidates[0].Price != "119.99" || r.StockStatus != "unknown" {
		t.Fatal(r)
	}
	for _, u := range []string{"https://www2.hm.com/pl_pl/productpage.1045459084.html", "https://www2.hm.com/de_de/productpage.1045459086.html", "https://www2.hm.com.example.org/pl_pl/productpage.1045459086.html"} {
		if parseHMPrice(u, data) != nil {
			t.Fatal(u)
		}
	}
}
func TestLiveHMPrice(t *testing.T) {
	if os.Getenv("LIVE_HM") != "1" {
		t.Skip()
	}
	r := HMPrice(t.Context(), hmTestURL)
	if r == nil {
		t.Fatal("no verified price")
	}
	t.Log(r.Title, r.Candidates[0].Price, r.Candidates[0].Currency)
}
