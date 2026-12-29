package renderer

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"
)

// Observe responses from this navigation only. Never replay requests or persist
// response bodies, headers, cookies or endpoint URLs in tracker rules.
type PriceData struct {
	HTML      []byte
	Responses [][]byte
}

func (r *Renderer) RenderPrices(ctx context.Context, target string) (PriceData, error) {
	var data PriceData
	page, err := r.render(ctx, target, 3*time.Second, &data)
	data.HTML = []byte(page)
	return data, err
}

func watchPrices(ctx context.Context, target string) func() [][]byte {
	origin, _ := url.Parse(target)
	var mu sync.Mutex
	var ids []network.RequestID
	var loader string
	chromedp.ListenTarget(ctx, func(event any) {
		e, ok := event.(*network.EventResponseReceived)
		if !ok || origin == nil || e.Response == nil {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if e.Type == network.ResourceTypeDocument && samePriceOrigin(origin, e.Response.URL) && loader == "" {
			loader = string(e.LoaderID)
		}
		if len(ids) >= 16 || loader == "" || string(e.LoaderID) != loader || (e.Type != network.ResourceTypeXHR && e.Type != network.ResourceTypeFetch) || e.Response.Status != 200 || !strings.Contains(strings.ToLower(e.Response.MimeType), "json") || !samePriceOrigin(origin, e.Response.URL) {
			return
		}
		ids = append(ids, e.RequestID)
	})
	return func() [][]byte {
		mu.Lock()
		list := append([]network.RequestID(nil), ids...)
		mu.Unlock()
		var out [][]byte
		budget := 4 << 20
		read, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		for _, id := range list {
			var body []byte
			err := chromedp.Run(read, chromedp.ActionFunc(func(c context.Context) error {
				var err error
				body, err = network.GetResponseBody(id).Do(c)
				return err
			}))
			if err == nil && len(body) > 0 && len(body) <= 2<<20 && len(body) <= budget {
				out = append(out, body)
				budget -= len(body)
			}
			if read.Err() != nil || budget == 0 {
				break
			}
		}
		return out
	}
}

func samePriceOrigin(origin *url.URL, raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == origin.Scheme && strings.EqualFold(u.Host, origin.Host)
}
