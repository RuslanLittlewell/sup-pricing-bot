//go:build livechrome

package renderer

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLivePriceCapture(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"sku":"1234","price":49.99,"currency":"PLN","name":"Test"}`)
			return
		}
		io.WriteString(w, `<html><body>49.99 PLN<script>fetch('/api')</script></body></html>`)
	}))
	defer srv.Close()
	r, err := New("", "")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := r.RenderPrices(t.Context(), srv.URL+"/1234")
	if err != nil || len(data.Responses) != 1 || !strings.Contains(string(data.Responses[0]), "49.99") {
		t.Fatal(err, len(data.Responses))
	}
}
