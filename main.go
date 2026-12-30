package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	kit "ihub-plugin-markets/kit"
)

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 512*1024)).Decode(dst); err != nil && err != io.EOF {
		kit.WriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return false
	}
	return true
}

func writeMarketsErr(w http.ResponseWriter, locale, msgKey, hintKey string, vars map[string]any) {
	kit.WriteJSON(w, http.StatusBadRequest, map[string]any{
		"ok": false, "error": tr(locale, msgKey, vars), "hint": tr(locale, hintKey, vars),
	})
}

func NewHandler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /api/settings", func(w http.ResponseWriter, r *http.Request) {
		kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "settings": map[string]any{"ui_language": kit.ConfiguredLocale()}})
	})

	mux.HandleFunc("GET /tile/cells", func(w http.ResponseWriter, r *http.Request) {
		locale := kit.Locale(r)
		cfg := loadConfig()
		entries := make([]quoteIn, len(cfg.Symbols))
		for i, s := range cfg.Symbols {
			entries[i] = quoteIn{Symbol: s.Symbol, Name: s.Name, Kind: s.Kind}
		}
		quotes := fetchQuotesBatch(entries)
		now := time.Now().Unix()
		cells := make([]kit.Cell, 0, len(cfg.Symbols))
		for i, s := range cfg.Symbols {
			sym := s.Symbol
			sid := slug(sym)
			title := sym
			if r := []rune(sym); len(r) > 16 {
				title = string(r[:16])
			}
			cell := kit.Cell{
				ID:         "markets." + sid,
				Title:      title,
				Zone:       "status",
				Order:      70 + i,
				StaleAfter: 900,
				Source:     "markets:" + sid,
				Href:       "/?tool=markets&symbol=" + sym,
				UpdatedAt:  now,
			}
			q := quotes[i]
			if !boolVal(q["ok"]) {
				msg := tr(locale, "err.fetch", map[string]any{"symbol": sym})
				cell.Status = "warn"
				cell.Summary = clip80(msg)
				cell.SourceError = &kit.SourceError{Message: msg, Hint: tr(locale, "err.fetch_hint", nil)}
			} else {
				currency := anyString(q["currency"])
				if currency == "" {
					currency = "USD"
				}
				priceStr := formatPrice(q["price"], currency)
				pct := q["change_pct"]
				pctF, _ := toFloat(pct)
				arrow := "•"
				if pctF > 0 {
					arrow = "▲"
				} else if pctF < 0 {
					arrow = "▼"
				}
				summary := tr(locale, "cell.summary", map[string]any{"price": priceStr, "arrow": arrow, "pct": formatPct(pct)})
				detail := []kit.DetailItem{}
				if _, okHi := toFloat(q["high"]); okHi {
					if _, okLo := toFloat(q["low"]); okLo {
						detail = append(detail, kit.DetailItem{Text: tr(locale, "cell.detail.range", map[string]any{
							"lo": formatPrice(q["low"], currency), "hi": formatPrice(q["high"], currency),
						})})
					}
				}
				if _, okH := toFloat(q["high_52w"]); okH {
					if _, okL := toFloat(q["low_52w"]); okL {
						detail = append(detail, kit.DetailItem{Text: tr(locale, "cell.detail.w52", map[string]any{
							"lo": formatPrice(q["low_52w"], currency), "hi": formatPrice(q["high_52w"], currency),
						})})
					}
				}
				cell.Status = "ok"
				cell.Summary = clip80(summary)
				cell.Detail = detail
			}
			cells = append(cells, cell)
		}
		kit.WriteJSON(w, http.StatusOK, map[string]any{"cells": cells})
	})

	mux.HandleFunc("GET /api/markets/config", func(w http.ResponseWriter, r *http.Request) {
		kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "config": loadConfig(), "path": configPath()})
	})

	mux.HandleFunc("POST /api/markets/config", func(w http.ResponseWriter, r *http.Request) {
		locale := kit.Locale(r)
		var data map[string]any
		if !decodeBody(w, r, &data) {
			return
		}
		cfg := loadConfig()
		if scheme, _ := data["color_scheme"].(string); scheme == "us" || scheme == "cn" {
			cfg.ColorScheme = scheme
		}
		if rs, exists := data["refresh_sec"]; exists && rs != nil {
			f, ok := toFloat(rs)
			if !ok {
				writeMarketsErr(w, locale, "err.config", "err.config_hint", nil)
				return
			}
			n := int(f)
			if n < 0 {
				n = 0
			}
			if n > 300 {
				n = 300
			}
			cfg.RefreshSec = n
		}
		if rawSym, exists := data["symbols"]; exists {
			if s, ok := rawSym.(string); ok {
				var parsed any
				if json.Unmarshal([]byte(s), &parsed) != nil {
					writeMarketsErr(w, locale, "err.config", "err.config_hint", nil)
					return
				}
				rawSym = parsed
			}
			if list, ok := rawSym.([]any); ok {
				cleaned := []symEntry{}
				seen := map[string]bool{}
				for _, item := range list {
					e, ok := sanitizeEntry(item)
					if ok && !seen[e.Symbol] {
						seen[e.Symbol] = true
						cleaned = append(cleaned, e)
					}
				}
				cfg.Symbols = cleaned
			}
		}
		if err := saveConfig(cfg); err != nil {
			kit.WriteJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
			return
		}
		kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "config": loadConfig(), "path": configPath()})
	})

	mux.HandleFunc("GET /api/markets/quotes", func(w http.ResponseWriter, r *http.Request) {
		cfg := loadConfig()
		symbolsParam := strings.TrimSpace(r.URL.Query().Get("symbols"))
		entries := []quoteIn{}
		if symbolsParam != "" {
			for _, part := range strings.Split(symbolsParam, ",") {
				s := strings.TrimSpace(part)
				if s == "" {
					continue
				}
				ns := normalizeSymbol(s)
				entries = append(entries, quoteIn{Symbol: ns, Name: ns, Kind: inferKind(ns, "")})
			}
		} else {
			for _, s := range cfg.Symbols {
				entries = append(entries, quoteIn{Symbol: s.Symbol, Name: s.Name, Kind: s.Kind})
			}
		}
		kit.WriteJSON(w, http.StatusOK, map[string]any{
			"ok": true, "color_scheme": cfg.ColorScheme, "refresh_sec": cfg.RefreshSec, "items": fetchQuotesBatch(entries),
		})
	})

	mux.HandleFunc("GET /api/markets/chart", func(w http.ResponseWriter, r *http.Request) {
		locale := kit.Locale(r)
		sym := normalizeSymbol(r.URL.Query().Get("symbol"))
		rng := r.URL.Query().Get("range")
		if rng == "" {
			rng = "1d"
		}
		if sym == "" {
			cfg := loadConfig()
			if len(cfg.Symbols) == 0 {
				writeMarketsErr(w, locale, "status.none", "err.config_hint", nil)
				return
			}
			sym = cfg.Symbols[0].Symbol
		}
		data, err := fetchChart(sym, rng, true)
		if err != nil || data == nil {
			writeMarketsErr(w, locale, "err.fetch", "err.fetch_hint", map[string]any{"symbol": sym})
			return
		}
		out := map[string]any{"ok": true}
		for k, v := range data {
			out[k] = v
		}
		kit.WriteJSON(w, http.StatusOK, out)
	})

	mux.HandleFunc("GET /api/markets/search", func(w http.ResponseWriter, r *http.Request) {
		q := strings.TrimSpace(r.URL.Query().Get("q"))
		items := []map[string]any{}
		if q != "" {
			items = searchSymbols(q)
		}
		kit.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "items": items})
	})

	return mux
}

func boolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func main() {
	if err := kit.Run("markets", NewHandler()); err != nil {
		log.Fatal(err)
	}
}

