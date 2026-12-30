package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func withTestServer(t *testing.T, failYahoo *bool) {
	t.Helper()
	t.Setenv("IHUB_CONFIG_DIR", t.TempDir())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/v8/finance/chart/"):
			if *failYahoo {
				w.WriteHeader(429)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			ts := make([]int, 60)
			closes := make([]float64, 60)
			for i := 0; i < 60; i++ {
				ts[i] = 1798508100 + i*300
				closes[i] = 100 + float64(i)
			}
			tsRaw, _ := json.Marshal(ts)
			clRaw, _ := json.Marshal(closes)
			fmt.Fprintf(w, `{"chart":{"error":null,"result":[{"meta":{"symbol":"NVDA","shortName":"NVIDIA","currency":"USD","exchangeName":"NASDAQ","regularMarketPrice":140.11,"chartPreviousClose":141.85,"regularMarketDayHigh":143.15,"regularMarketDayLow":139.33,"fiftyTwoWeekHigh":242.98,"fiftyTwoWeekLow":118.25,"instrumentType":"EQUITY","regularMarketTime":1798531201},"timestamp":%s,"indicators":{"quote":[{"close":%s}]}}]}}`, tsRaw, clRaw)
		case strings.HasPrefix(p, "/qt/"):
			fields := make([]string, 50)
			fields[1] = "英伟达"
			fields[2] = "NVDA.OQ"
			fields[3] = "140.11"
			fields[4] = "141.85"
			fields[5] = "141.86"
			fields[30] = "2026-12-30 10:00:00"
			fields[31] = "-1.74"
			fields[32] = "-1.23"
			fields[33] = "143.15"
			fields[34] = "139.33"
			fields[36] = "136197241"
			fields[48] = "242.98"
			fields[49] = "118.25"
			raw := []byte(`v_usNVDA="` + strings.Join(fields, "~") + `";`)
			enc, _ := simplifiedchinese.GBK.NewEncoder().Bytes(raw)
			_, _ = w.Write(enc)
		case strings.HasPrefix(p, "/sina/"):
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `var _=([{"d":"2026-12-29 09:35:00","o":"141.0","h":"143.0","l":"139.0","c":"140.11","v":"1000"},{"d":"2026-12-29 09:40:00","o":"141.1","h":"143.1","l":"139.1","c":"140.20","v":"1200"}]);`)
		case strings.HasPrefix(p, "/v1/finance/search"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"quotes":[{"symbol":"AAPL","shortname":"Apple","quoteType":"EQUITY","exchDisp":"Nasdaq"}]}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)

	// Override module-level endpoints to local server
	origHosts := yahooHosts
	origTQ, origSMin, origSDay := tencentQuoteURL, sinaUSMinURL, sinaUSDailyURL
	origTK, origTM := tencentKlineURL, tencentMinuteURL
	yahooHosts = []string{srv.URL}
	tencentQuoteURL = srv.URL + "/qt/"
	sinaUSMinURL = srv.URL + "/sina/min"
	sinaUSDailyURL = srv.URL + "/sina/day"
	tencentKlineURL = srv.URL + "/tk"
	tencentMinuteURL = srv.URL + "/tm"
	t.Cleanup(func() {
		yahooHosts = origHosts
		tencentQuoteURL, sinaUSMinURL, sinaUSDailyURL = origTQ, origSMin, origSDay
		tencentKlineURL, tencentMinuteURL = origTK, origTM
		cache = map[string]cacheItem{}
	})
}

func TestYahooChartParsingAndSpark(t *testing.T) {
	failY := false
	withTestServer(t, &failY)
	res, err := fetchChart("NVDA", "1d", true)
	if err != nil || res["source"] != "yahoo" {
		t.Fatalf("yahoo fetch failed: %v %+v", err, res)
	}
	spark := res["spark"].([]float64)
	if len(spark) != 48 || spark[47] != 159 {
		t.Fatalf("unexpected 48-point spark: len=%d last=%v", len(spark), spark)
	}
	if res["price"] != 140.11 {
		t.Fatalf("price mismatch: %v", res["price"])
	}
}

func TestFallbackTencentGBKAndSinaAndWallCells(t *testing.T) {
	failY := true
	withTestServer(t, &failY)

	if tencentCode("NVDA") != "usNVDA" || tencentCode("0700.HK") != "hk00700" || tencentCode("600519.SS") != "sh600519" || tencentCode("^IXIC") != "usIXIC" {
		t.Fatalf("tencent code mapping mismatch")
	}
	res, err := fetchChart("NVDA", "1d", true)
	if err != nil || res["source"] != "tencent" || res["name"] != "英伟达" {
		t.Fatalf("fallback quote failed or GBK garbled: %v %v %v", err, res["source"], res["name"])
	}
	candles := res["candles"].([]map[string]any)
	if len(candles) != 2 {
		t.Fatalf("expected sina candles fallback, got %d", len(candles))
	}

	// Wall tile endpoint: save config and render cells.
	if err := saveConfig(marketConfig{ColorScheme: "us", RefreshSec: 30, Symbols: []symEntry{{Symbol: "NVDA", Name: "NVIDIA", Kind: "stock"}, {Symbol: "^IXIC", Name: "NASDAQ", Kind: "index"}}}); err != nil {
		t.Fatal(err)
	}
	if slug("^IXIC") != "ixic" || slug("600519.SS") != "600519-ss" || slug("BTC-USD") != "btc-usd" {
		t.Fatalf("slug mapping mismatch")
	}
	mux := NewHandler()
	req := httptest.NewRequest(http.MethodGet, "/tile/cells", nil)
	req.Header.Set("X-IHub-Locale", "zh-CN")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"id":"markets.nvda"`) {
		t.Fatalf("unexpected tile response: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// NVDA fails or succeeds consistently; test format helpers directly too.
	if formatPrice(140.11, "USD") != "$140.11" || formatPrice(1234.5, "USD") != "$1,234.50" || formatPct(-1.23) != "-1.23%" {
		t.Fatal("price/pct formatting mismatch")
	}
	_ = body
}
