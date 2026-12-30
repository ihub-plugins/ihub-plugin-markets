package main

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	kit "ihub-plugin-markets/kit"
)

const (
	httpTimeoutSec = 8
	configName     = "markets.json"
)

var cryptoAliases = map[string]string{
	"BTC": "BTC-USD", "ETH": "ETH-USD", "SOL": "SOL-USD", "BNB": "BNB-USD", "XRP": "XRP-USD",
	"DOGE": "DOGE-USD", "ADA": "ADA-USD", "AVAX": "AVAX-USD", "DOT": "DOT-USD", "LINK": "LINK-USD",
	"SUI": "SUI-USD", "TON": "TON-USD", "LTC": "LTC-USD", "UNI": "UNI-USD", "ARB": "ARB-USD",
	"OP": "OP-USD", "NEAR": "NEAR-USD", "APT": "APT-USD", "PEPE": "PEPE-USD", "SHIB": "SHIB-USD",
}

type symEntry struct {
	Symbol string `json:"symbol"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
}

type marketConfig struct {
	ColorScheme string     `json:"color_scheme"`
	RefreshSec  int        `json:"refresh_sec"`
	Symbols     []symEntry `json:"symbols"`
}

func defaultSymbols() []symEntry {
	return []symEntry{
		{Symbol: "NVDA", Name: "NVIDIA", Kind: "stock"},
		{Symbol: "AAPL", Name: "Apple", Kind: "stock"},
		{Symbol: "TSLA", Name: "Tesla", Kind: "stock"},
		{Symbol: "MSFT", Name: "Microsoft", Kind: "stock"},
		{Symbol: "^IXIC", Name: "NASDAQ", Kind: "index"},
		{Symbol: "BTC-USD", Name: "Bitcoin", Kind: "crypto"},
		{Symbol: "ETH-USD", Name: "Ethereum", Kind: "crypto"},
		{Symbol: "SOL-USD", Name: "Solana", Kind: "crypto"},
	}
}

func configPath() string {
	return pluginDataPath(configName)
}

var slugBadRe = regexp.MustCompile(`[^a-z0-9-]+`)

func slug(symbol string) string {
	raw := strings.ToLower(strings.TrimSpace(symbol))
	cleaned := strings.Trim(slugBadRe.ReplaceAllString(raw, "-"), "-")
	if len(cleaned) > 32 {
		cleaned = cleaned[:32]
	}
	if cleaned != "" {
		return cleaned
	}
	sum := sha1.Sum([]byte(raw))
	return "sym-" + hex.EncodeToString(sum[:])[:6]
}

func normalizeSymbol(raw string) string {
	sym := strings.ToUpper(strings.TrimSpace(raw))
	if sym == "" {
		return ""
	}
	if alias, ok := cryptoAliases[sym]; ok {
		return alias
	}
	if strings.HasSuffix(sym, "USDT") && len(sym) > 4 && !strings.Contains(sym, "-") {
		return strings.TrimSuffix(sym, "USDT") + "-USD"
	}
	return sym
}

func inferKind(symbol, quoteType string) string {
	qt := strings.ToUpper(quoteType)
	switch {
	case qt == "CRYPTOCURRENCY" || strings.HasSuffix(symbol, "-USD") || strings.HasSuffix(symbol, "-USDT") || strings.HasSuffix(symbol, "-EUR") || strings.HasSuffix(symbol, "-BTC"):
		return "crypto"
	case qt == "INDEX" || strings.HasPrefix(symbol, "^"):
		return "index"
	case qt == "ETF":
		return "etf"
	default:
		return "stock"
	}
}

func sanitizeEntry(raw any) (symEntry, bool) {
	switch v := raw.(type) {
	case string:
		sym := normalizeSymbol(v)
		if sym == "" {
			return symEntry{}, false
		}
		return symEntry{Symbol: sym, Name: sym, Kind: inferKind(sym, "")}, true
	case map[string]any:
		sym := normalizeSymbol(anyString(v["symbol"]))
		if sym == "" {
			return symEntry{}, false
		}
		name := strings.TrimSpace(anyString(v["name"]))
		if name == "" {
			name = sym
		}
		r := []rune(name)
		if len(r) > 40 {
			name = string(r[:40])
		}
		kind := strings.ToLower(strings.TrimSpace(anyString(v["kind"])))
		switch kind {
		case "stock", "crypto", "index", "etf":
		default:
			kind = inferKind(sym, "")
		}
		return symEntry{Symbol: sym, Name: name, Kind: kind}, true
	default:
		return symEntry{}, false
	}
}

func anyString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func defaultConfig() marketConfig {
	return marketConfig{ColorScheme: "us", RefreshSec: 30, Symbols: defaultSymbols()}
}

func loadConfig() marketConfig {
	cfg := defaultConfig()
	raw, err := os.ReadFile(configPath())
	if err != nil {
		return cfg
	}
	var doc struct {
		ColorScheme string `json:"color_scheme"`
		RefreshSec  any    `json:"refresh_sec"`
		Symbols     []any  `json:"symbols"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return cfg
	}
	if doc.ColorScheme == "us" || doc.ColorScheme == "cn" {
		cfg.ColorScheme = doc.ColorScheme
	}
	rs := 30
	switch n := doc.RefreshSec.(type) {
	case float64:
		rs = int(n)
	case string:
		if v, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			rs = v
		}
	}
	if rs < 0 {
		rs = 0
	}
	if rs > 300 {
		rs = 300
	}
	cfg.RefreshSec = rs
	seen := map[string]bool{}
	out := []symEntry{}
	for _, item := range doc.Symbols {
		e, ok := sanitizeEntry(item)
		if ok && !seen[e.Symbol] {
			seen[e.Symbol] = true
			out = append(out, e)
		}
	}
	cfg.Symbols = out
	return cfg
}

func saveConfig(cfg marketConfig) error {
	if cfg.Symbols == nil {
		cfg.Symbols = []symEntry{}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return kit.WriteFileAtomic(configPath(), append(raw, '\n'), 0o644)
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case float64:
		if math.IsNaN(x) {
			return 0, false
		}
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func formatPrice(value any, currency string) string {
	f, ok := toFloat(value)
	if !ok {
		return "—"
	}
	prefix := ""
	switch currency {
	case "USD":
		prefix = "$"
	case "HKD":
		prefix = "HK$"
	case "CNY", "JPY":
		prefix = "¥"
	}
	absV := math.Abs(f)
	neg := ""
	if f < 0 {
		neg = "-"
	}
	absStr := ""
	switch {
	case absV >= 1000:
		absStr = formatCommaFixed(absV, 2)
	case absV >= 1:
		absStr = strconv.FormatFloat(absV, 'f', 2, 64)
	case absV >= 0.01:
		absStr = strconv.FormatFloat(absV, 'f', 4, 64)
	default:
		absStr = strconv.FormatFloat(absV, 'f', 6, 64)
	}
	return prefix + neg + absStr
}

func formatCommaFixed(v float64, prec int) string {
	s := strconv.FormatFloat(v, 'f', prec, 64)
	parts := strings.SplitN(s, ".", 2)
	whole := parts[0]
	frac := ""
	if len(parts) == 2 {
		frac = "." + parts[1]
	}
	var b strings.Builder
	n := len(whole)
	rem := n % 3
	if rem == 0 {
		rem = 3
	}
	b.WriteString(whole[:rem])
	for i := rem; i < n; i += 3 {
		b.WriteByte(',')
		b.WriteString(whole[i : i+3])
	}
	return b.String() + frac
}

func formatPct(value any) string {
	f, ok := toFloat(value)
	if !ok {
		return "—"
	}
	sign := ""
	if f > 0 {
		sign = "+"
	}
	return sign + strconv.FormatFloat(f, 'f', 2, 64) + "%"
}

func pluginDataPath(fileName string) string {
	dir := strings.TrimSpace(os.Getenv("IHUB_DATA_DIR"))
	if dir == "" {
		dir = filepath.Join(kit.ConfigRoot(), "data", "markets")
	}
	target := filepath.Join(dir, fileName)
	if _, err := os.Stat(target); os.IsNotExist(err) {
		legacy := filepath.Join(kit.ConfigRoot(), fileName)
		if fi, lerr := os.Stat(legacy); lerr == nil && !fi.IsDir() {
			if os.MkdirAll(filepath.Dir(target), 0o755) == nil {
				_ = os.Rename(legacy, target)
			}
		}
	}
	return target
}
