package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
)

const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

var (
	yahooHosts = []string{"https://query1.finance.yahoo.com", "https://query2.finance.yahoo.com"}
	binanceAPI = "https://api.binance.com/api/v3"

	tencentQuoteURL   = "https://qt.gtimg.cn/q="
	tencentKlineURL   = "https://web.ifzq.gtimg.cn/appstock/app/fqkline/get"
	tencentMinuteURL  = "https://web.ifzq.gtimg.cn/appstock/app/minute/query"
	tencentSuggestURL = "https://smartbox.gtimg.cn/s3/"

	sinaUSDailyURL = "https://stock.finance.sina.com.cn/usstock/api/jsonp_v2.php/var%20_=/US_MinKService.getDailyK"
	sinaUSMinURL   = "https://stock.finance.sina.com.cn/usstock/api/jsonp_v2.php/var%20_=/US_MinKService.getMinK"
	nasdaqChartFmt = "https://api.nasdaq.com/api/quote/%s/chart?assetclass=%s"
)

var usIndexCodes = map[string]string{
	"^IXIC": "usIXIC", "^GSPC": "usINX", "^DJI": "usDJI", "^NDX": "usNDX", "^HSI": "hkHSI",
}
var nasdaqIndexSyms = map[string]string{"^IXIC": "COMP", "^NDX": "NDX"}
var usExchangeSuffix = map[string]string{"oq": "NASDAQ", "n": "NYSE", "am": "AMEX", "ps": "PINK", "p": "NYSE"}

var rangeDays = map[string]int{"1d": 1, "5d": 7, "1mo": 31, "3mo": 93, "6mo": 186, "1y": 366}

type rangeSpec struct {
	yRange, yInterval, bInterval string
	bLimit                       int
}

var rangeMap = map[string]rangeSpec{
	"1d":  {"1d", "5m", "15m", 96},
	"5d":  {"5d", "15m", "1h", 120},
	"1mo": {"1mo", "1h", "4h", 180},
	"3mo": {"3mo", "1d", "1d", 90},
	"6mo": {"6mo", "1d", "1d", 180},
	"1y":  {"1y", "1d", "1d", 365},
}

var (
	cacheMu sync.Mutex
	cache   = map[string]cacheItem{}
)

type cacheItem struct {
	at  time.Time
	val any
}

func cacheGet(key string, ttl time.Duration) (any, bool) {
	cacheMu.Lock()
	defer cacheMu.Unlock()
	it, ok := cache[key]
	if !ok || time.Since(it.at) >= ttl {
		return nil, false
	}
	return it.val, true
}

func cacheSet(key string, val any) {
	cacheMu.Lock()
	cache[key] = cacheItem{at: time.Now(), val: val}
	cacheMu.Unlock()
}

var (
	yahooCoolMu  sync.Mutex
	yahooCoolEnd time.Time
)

type httpStatusError int

func (e httpStatusError) Error() string { return fmt.Sprintf("HTTP %d", int(e)) }

var sharedHTTP = &http.Client{
	Timeout: time.Duration(httpTimeoutSec) * time.Second,
	Transport: func() http.RoundTripper {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConns = 32
		tr.MaxIdleConnsPerHost = 8
		return tr
	}(),
}

func httpGet(rawURL string, extraHeaders map[string]string) ([]byte, int, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json,text/plain,*/*")
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := sharedHTTP.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, resp.StatusCode, httpStatusError(resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	return body, resp.StatusCode, err
}

func getText(rawURL string, headers map[string]string, encoding string) (string, error) {
	raw, _, err := httpGet(rawURL, headers)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(encoding, "gbk") {
		dec := simplifiedchinese.GBK.NewDecoder()
		out, err := dec.Bytes(raw)
		if err == nil {
			return string(out), nil
		}
	}
	return string(raw), nil
}

func epochFromText(v any) int64 {
	text := strings.TrimSpace(anyString(v))
	if text == "" {
		return 0
	}
	layouts := []string{"2006-01-02 15:04:05", "2006/01/02 15:04:05", "2006-01-02 15:04", "2006-01-02", "20060102150405", "20060102"}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func numOr(v any) any {
	if f, ok := toFloat(v); ok {
		return f
	}
	return nil
}

func maxAny(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ---------------------------------------------------------------- Yahoo

func fetchYahooChart(symbol, rangeKey string) (map[string]any, error) {
	rs, ok := rangeMap[rangeKey]
	if !ok {
		rs = rangeMap["1d"]
	}
	yahooCoolMu.Lock()
	cooling := time.Now().Before(yahooCoolEnd)
	yahooCoolMu.Unlock()
	if cooling {
		return nil, errors.New("Yahoo Finance is rate-limiting this address")
	}

	var doc map[string]any
	for _, host := range yahooHosts {
		u := host + "/v8/finance/chart/" + url.PathEscape(symbol) + "?range=" + url.QueryEscape(rs.yRange) +
			"&interval=" + url.QueryEscape(rs.yInterval) + "&includePrePost=false"
		raw, _, err := httpGet(u, nil)
		if err != nil {
			var se httpStatusError
			if errors.As(err, &se) && int(se) == 429 {
				yahooCoolMu.Lock()
				yahooCoolEnd = time.Now().Add(60 * time.Second)
				yahooCoolMu.Unlock()
			}
			continue
		}
		var parsed map[string]any
		if json.Unmarshal(raw, &parsed) == nil {
			doc = parsed
			break
		}
	}
	if doc == nil {
		return nil, errors.New("Yahoo Finance unreachable")
	}
	chart, _ := doc["chart"].(map[string]any)
	if chart == nil {
		return nil, errors.New("invalid chart payload")
	}
	if eobj := chart["error"]; eobj != nil {
		if em, ok := eobj.(map[string]any); ok {
			return nil, errors.New(firstNonEmptyStr(anyString(em["description"]), "symbol error"))
		}
		return nil, errors.New("symbol error")
	}
	results, _ := chart["result"].([]any)
	if len(results) == 0 {
		return nil, errors.New("No data for " + symbol)
	}
	res, _ := results[0].(map[string]any)
	meta, _ := res["meta"].(map[string]any)
	timestamps, _ := res["timestamp"].([]any)
	ind, _ := res["indicators"].(map[string]any)
	qarr, _ := ind["quote"].([]any)
	quote := map[string]any{}
	if len(qarr) > 0 {
		quote, _ = qarr[0].(map[string]any)
	}
	getArr := func(k string) []any {
		a, _ := quote[k].([]any)
		return a
	}
	opens, highs, lows, closes, volumes := getArr("open"), getArr("high"), getArr("low"), getArr("close"), getArr("volume")

	candles := []map[string]any{}
	for i, ts := range timestamps {
		if i >= len(closes) {
			break
		}
		c, ok := toFloat(closes[i])
		if !ok {
			continue
		}
		tf, _ := toFloat(ts)
		bar := map[string]any{"t": int64(tf), "c": c}
		bar["o"] = floatOrElse(getIdx(opens, i), c)
		bar["h"] = floatOrElse(getIdx(highs, i), c)
		bar["l"] = floatOrElse(getIdx(lows, i), c)
		bar["v"] = floatOrElse(getIdx(volumes, i), 0)
		candles = append(candles, bar)
	}

	price, hasPrice := toFloat(meta["regularMarketPrice"])
	if !hasPrice && len(candles) > 0 {
		price = candles[len(candles)-1]["c"].(float64)
		hasPrice = true
	}
	prev, hasPrev := toFloat(meta["chartPreviousClose"])
	if !hasPrev {
		prev, hasPrev = toFloat(meta["previousClose"])
	}
	if !hasPrev && len(candles) > 0 {
		prev = candles[0]["o"].(float64)
		hasPrev = true
	}
	var change, changePct any
	if hasPrice && hasPrev {
		change = price - prev
		if prev != 0 {
			changePct = (price - prev) / prev * 100.0
		}
	}

	dayHigh, hasHigh := toFloat(meta["regularMarketDayHigh"])
	dayLow, hasLow := toFloat(meta["regularMarketDayLow"])
	if len(candles) > 0 {
		if !hasHigh {
			h := candles[0]["h"].(float64)
			for _, b := range candles {
				if v := b["h"].(float64); v > h {
					h = v
				}
			}
			dayHigh = h
		}
		if !hasLow {
			l := candles[0]["l"].(float64)
			for _, b := range candles {
				if v := b["l"].(float64); v < l {
					l = v
				}
			}
			dayLow = l
		}
	}
	var dayOpen any = price
	if len(candles) > 0 {
		dayOpen = candles[0]["o"]
	}
	volume, hasVol := toFloat(meta["regularMarketVolume"])
	if !hasVol {
		sum := 0.0
		for _, b := range candles {
			sum += b["v"].(float64)
		}
		volume = sum
	}
	if !hasPrice {
		dayOpen = nil
	}

	kind := inferKind(symbol, anyString(meta["instrumentType"]))
	mktState := anyString(meta["marketState"])
	if kind == "crypto" {
		mktState = "24/7"
	}
	upd := int64(time.Now().Unix())
	if mt, ok := toFloat(meta["regularMarketTime"]); ok {
		upd = int64(mt)
	}

	return map[string]any{
		"symbol":       firstNonEmptyStr(anyString(meta["symbol"]), symbol),
		"name":         firstNonEmptyStr(anyString(meta["shortName"]), anyString(meta["longName"]), symbol),
		"kind":         kind,
		"currency":     firstNonEmptyStr(anyString(meta["currency"]), "USD"),
		"exchange":     firstNonEmptyStr(anyString(meta["exchangeName"]), anyString(meta["fullExchangeName"])),
		"market_state": mktState,
		"price":        nilIf(!hasPrice, price),
		"prev_close":   nilIf(!hasPrev, prev),
		"change":       change,
		"change_pct":   changePct,
		"open":         dayOpen,
		"high":         dayHigh,
		"low":          dayLow,
		"high_52w":     numOr(meta["fiftyTwoWeekHigh"]),
		"low_52w":      numOr(meta["fiftyTwoWeekLow"]),
		"volume":       numOr(volume),
		"updated_at":   upd,
		"range":        rangeKey,
		"spark":        sparkOfCandles(candles),
		"candles":      candles,
		"source":       "yahoo",
	}, nil
}

func getIdx(arr []any, i int) any {
	if i < 0 || i >= len(arr) {
		return nil
	}
	return arr[i]
}

func floatOrElse(v any, def float64) float64 {
	if f, ok := toFloat(v); ok {
		return f
	}
	return def
}

func nilIf(cond bool, v float64) any {
	if cond {
		return nil
	}
	return v
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func sparkOfCandles(candles []map[string]any) []float64 {
	closes := make([]float64, 0, len(candles))
	for _, c := range candles {
		closes = append(closes, c["c"].(float64))
	}
	if len(closes) > 48 {
		step := float64(len(closes)) / 48.0
		out := make([]float64, 0, 48)
		for i := 0; i < 47; i++ {
			out = append(out, closes[int(float64(i)*step)])
		}
		out = append(out, closes[len(closes)-1])
		return out
	}
	return closes
}

// ---------------------------------------------------------------- Binance

func fetchBinanceCrypto(symbol, rangeKey string) (map[string]any, error) {
	base := strings.Split(symbol, "-")[0]
	pair := strings.ToUpper(base) + "USDT"
	rs, ok := rangeMap[rangeKey]
	if !ok {
		rs = rangeMap["1d"]
	}
	tRaw, _, err := httpGet(binanceAPI+"/ticker/24hr?symbol="+url.QueryEscape(pair), nil)
	if err != nil {
		return nil, err
	}
	var tk map[string]any
	if json.Unmarshal(tRaw, &tk) != nil {
		return nil, errors.New("invalid binance ticker")
	}
	kRaw, _, err := httpGet(binanceAPI+"/klines?symbol="+url.QueryEscape(pair)+"&interval="+url.QueryEscape(rs.bInterval)+"&limit="+strconv.Itoa(rs.bLimit), nil)
	if err != nil {
		return nil, err
	}
	var rawK [][]any
	if json.Unmarshal(kRaw, &rawK) != nil {
		return nil, errors.New("invalid binance klines")
	}
	candles := []map[string]any{}
	for _, row := range rawK {
		if len(row) < 6 {
			continue
		}
		ts, _ := toFloat(row[0])
		o, _ := toFloat(row[1])
		h, _ := toFloat(row[2])
		l, _ := toFloat(row[3])
		c, _ := toFloat(row[4])
		v, _ := toFloat(row[5])
		candles = append(candles, map[string]any{"t": int64(ts) / 1000, "o": o, "h": h, "l": l, "c": c, "v": v})
	}
	sparkAll := make([]map[string]any, 0, 48)
	start := maxInt(0, len(candles)-48)
	sparkAll = append(sparkAll, candles[start:]...)
	spark := make([]float64, 0, len(sparkAll))
	for _, c := range sparkAll {
		spark = append(spark, c["c"].(float64))
	}
	return map[string]any{
		"symbol":       symbol,
		"name":         strings.ToUpper(base),
		"kind":         "crypto",
		"currency":     "USD",
		"exchange":     "Binance",
		"market_state": "24/7",
		"price":        numOr(tk["lastPrice"]),
		"prev_close":   numOr(tk["openPrice"]),
		"change":       numOr(tk["priceChange"]),
		"change_pct":   numOr(tk["priceChangePercent"]),
		"open":         numOr(tk["openPrice"]),
		"high":         numOr(tk["highPrice"]),
		"low":          numOr(tk["lowPrice"]),
		"high_52w":     nil,
		"low_52w":      nil,
		"volume":       numOr(tk["quoteVolume"]),
		"updated_at":   time.Now().Unix(),
		"range":        rangeKey,
		"spark":        spark,
		"candles":      candles,
		"source":       "binance",
	}, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ---------------------------------------------------------------- Fallbacks (Tencent / Sina / Nasdaq)

var usTickerRe = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,9}$`)
var digitsRe = regexp.MustCompile(`^\d+$`)

func tencentCode(symbol string) string {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	if sym == "" || strings.HasSuffix(sym, "-USD") || strings.HasSuffix(sym, "-USDT") {
		return ""
	}
	if c, ok := usIndexCodes[sym]; ok {
		return c
	}
	if strings.HasPrefix(sym, "^") {
		return ""
	}
	if strings.HasSuffix(sym, ".HK") {
		digits := strings.TrimLeft(sym[:len(sym)-3], "0")
		if digits == "" {
			digits = "0"
		}
		if !digitsRe.MatchString(digits) {
			return ""
		}
		n, _ := strconv.Atoi(digits)
		return fmt.Sprintf("hk%05d", n)
	}
	if strings.HasSuffix(sym, ".SS") || strings.HasSuffix(sym, ".SH") {
		code := sym[:len(sym)-3]
		if digitsRe.MatchString(code) {
			return "sh" + code
		}
		return ""
	}
	if strings.HasSuffix(sym, ".SZ") {
		code := sym[:len(sym)-3]
		if digitsRe.MatchString(code) {
			return "sz" + code
		}
		return ""
	}
	if usTickerRe.MatchString(sym) {
		return "us" + strings.ReplaceAll(sym, "-", ".")
	}
	return ""
}

func makeCandle(ts int64, o, h, l, c, v any) map[string]any {
	closeF, ok := toFloat(c)
	if ts == 0 || !ok {
		return nil
	}
	return map[string]any{
		"t": ts,
		"o": floatOrElse(o, closeF),
		"h": floatOrElse(h, closeF),
		"l": floatOrElse(l, closeF),
		"c": closeF,
		"v": floatOrElse(v, 0),
	}
}

func fetchTencentQuote(symbol string) (map[string]any, error) {
	code := tencentCode(symbol)
	if code == "" {
		return nil, errors.New("no fallback quote for " + symbol)
	}
	text, err := getText(tencentQuoteURL+code, map[string]string{"Referer": "https://gu.qq.com/"}, "gbk")
	if err != nil {
		return nil, err
	}
	start, end := strings.Index(text, `"`), strings.LastIndex(text, `"`)
	fields := []string{}
	if start >= 0 && end > start {
		fields = strings.Split(text[start+1:end], "~")
	}
	if len(fields) < 35 {
		return nil, errors.New("no fallback quote for " + symbol)
	}
	price, okP := toFloat(fields[3])
	if !okP {
		return nil, errors.New("no fallback quote for " + symbol)
	}
	prev, _ := toFloat(fields[4])
	change, okC := toFloat(fields[31])
	if !okC {
		change = price - prev
	}
	changePct, okCP := toFloat(fields[32])
	if !okCP && prev != 0 {
		changePct = change / prev * 100.0
	}
	market := code[:2]
	var currency, exchange string
	var volume, h52, l52 any
	switch market {
	case "us":
		currency = "USD"
		suffix := strings.ToLower(strings.Split(fields[2], ".")[maxInt(0, len(strings.Split(fields[2], "."))-1)])
		exchange = usExchangeSuffix[suffix]
		if exchange == "" {
			exchange = "US"
		}
		volume = numOr(fields[36])
		h52, l52 = numOr(fields[48]), numOr(fields[49])
	case "hk":
		currency, exchange = "HKD", "HKEX"
		volume = numOr(fields[36])
		h52, l52 = nil, nil
	default:
		currency = "CNY"
		if market == "sh" {
			exchange = "SSE"
		} else {
			exchange = "SZSE"
		}
		volLots, _ := toFloat(fields[6])
		if volLots*100 != 0 {
			volume = volLots * 100
		}
		h52, l52 = nil, nil
	}
	upd := epochFromText(fields[30])
	if upd == 0 {
		upd = time.Now().Unix()
	}
	return map[string]any{
		"symbol":       symbol,
		"name":         firstNonEmptyStr(strings.TrimSpace(fields[1]), symbol),
		"kind":         inferKind(symbol, ""),
		"currency":     currency,
		"exchange":     exchange,
		"market_state": "",
		"price":        price,
		"prev_close":   numOr(fields[4]),
		"change":       change,
		"change_pct":   changePct,
		"open":         numOr(fields[5]),
		"high":         numOr(fields[33]),
		"low":          numOr(fields[34]),
		"high_52w":     h52,
		"low_52w":      l52,
		"volume":       volume,
		"updated_at":   upd,
		"source":       "tencent",
	}, nil
}

func tencentMinuteCandles(code string) []map[string]any {
	text, err := getText(tencentMinuteURL+"?code="+url.QueryEscape(code), map[string]string{"Referer": "https://gu.qq.com/"}, "")
	if err != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal([]byte(text), &doc) != nil {
		return nil
	}
	data, _ := doc["data"].(map[string]any)
	node, _ := data[code].(map[string]any)
	inner, _ := node["data"].(map[string]any)
	rows, _ := inner["data"].([]any)
	day := anyString(inner["date"])
	base := day
	if len(base) != 8 || !digitsRe.MatchString(base) {
		base = time.Now().Format("20060102")
	}
	bars := []map[string]any{}
	for _, r := range rows {
		parts := strings.Fields(anyString(r))
		if len(parts) < 2 || len(parts[0]) != 4 || !digitsRe.MatchString(parts[0]) {
			continue
		}
		stamp := base[:4] + "-" + base[4:6] + "-" + base[6:] + " " + parts[0][:2] + ":" + parts[0][2:] + ":00"
		ts := epochFromText(stamp)
		v := any(0)
		if len(parts) > 2 {
			v = parts[2]
		}
		if b := makeCandle(ts, parts[1], parts[1], parts[1], parts[1], v); b != nil {
			bars = append(bars, b)
		}
	}
	return bars
}

func tencentCandles(code, rangeKey string) []map[string]any {
	if rangeKey == "1d" {
		bars := tencentMinuteCandles(code)
		if len(bars) >= 2 {
			return bars
		}
	}
	days := rangeDays[rangeKey]
	if days == 0 {
		days = 1
	}
	start := time.Now().AddDate(0, 0, -maxInt(days*2, 10)).Format("2006-01-02")
	end := time.Now().Format("2006-01-02")
	u := fmt.Sprintf("%s?param=%s,day,%s,%s,%d,qfq", tencentKlineURL, code, start, end, minInt(1000, days+10))
	text, err := getText(u, map[string]string{"Referer": "https://gu.qq.com/"}, "")
	if err != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal([]byte(text), &doc) != nil {
		return nil
	}
	data, _ := doc["data"].(map[string]any)
	node, _ := data[code].(map[string]any)
	rows, _ := node["qfqday"].([]any)
	if len(rows) == 0 {
		rows, _ = node["day"].([]any)
	}
	bars := []map[string]any{}
	for _, r := range rows {
		row, ok := r.([]any)
		if !ok || len(row) < 6 {
			continue
		}
		// Tencent row: date, open, close, high, low, volume
		if b := makeCandle(epochFromText(row[0]), row[1], row[3], row[4], row[2], row[5]); b != nil {
			bars = append(bars, b)
		}
	}
	return bars
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

var jsonpRe = regexp.MustCompile(`(?s)\(\s*(\[.*\]|\{.*\}|null)\s*\)`)

func sinaJSON(rawURL string) ([]map[string]any, error) {
	text, err := getText(rawURL, map[string]string{"Referer": "https://finance.sina.com.cn"}, "gbk")
	if err != nil {
		return nil, err
	}
	m := jsonpRe.FindStringSubmatch(text)
	if m == nil || m[1] == "null" {
		return nil, nil
	}
	var rows []map[string]any
	if json.Unmarshal([]byte(m[1]), &rows) != nil {
		return nil, nil
	}
	return rows, nil
}

func sinaUSCandles(symbol, rangeKey string) []map[string]any {
	code := strings.ToLower(strings.ReplaceAll(symbol, "-", "."))
	var rows []map[string]any
	if rangeKey == "1d" || rangeKey == "5d" {
		rows, _ = sinaJSON(sinaUSMinURL + "?symbol=" + url.QueryEscape(code) + "&type=5")
	}
	if len(rows) == 0 {
		rows, _ = sinaJSON(sinaUSDailyURL + "?symbol=" + url.QueryEscape(code) + "&___qn=3")
	}
	bars := []map[string]any{}
	for _, r := range rows {
		if b := makeCandle(epochFromText(r["d"]), r["o"], r["h"], r["l"], r["c"], r["v"]); b != nil {
			bars = append(bars, b)
		}
	}
	if len(bars) == 0 {
		return []map[string]any{}
	}
	if rangeKey == "1d" {
		lastDay := time.Unix(int64(bars[len(bars)-1]["t"].(int64)), 0).In(time.Local).Format("2006-01-02")
		intraday := []map[string]any{}
		for _, b := range bars {
			day := time.Unix(b["t"].(int64), 0).In(time.Local).Format("2006-01-02")
			if day == lastDay {
				intraday = append(intraday, b)
			}
		}
		if len(intraday) >= 2 {
			return intraday
		}
	}
	days := rangeDays[rangeKey]
	if days == 0 {
		days = 1
	}
	cutoff := time.Now().Unix() - int64(days*86400)
	kept := []map[string]any{}
	for _, b := range bars {
		if b["t"].(int64) >= cutoff {
			kept = append(kept, b)
		}
	}
	if len(kept) > 0 {
		if len(kept) > 400 {
			kept = kept[len(kept)-400:]
		}
		return kept
	}
	return bars[maxInt(0, len(bars)-2):]
}

func nasdaqCandles(symbol string) []map[string]any {
	dataSym := strings.ToUpper(symbol)
	if v, ok := nasdaqIndexSyms[symbol]; ok {
		dataSym = v
	}
	asset := "stocks"
	if strings.HasPrefix(symbol, "^") {
		asset = "index"
	}
	text, err := getText(fmt.Sprintf(nasdaqChartFmt, dataSym, asset), nil, "")
	if err != nil {
		return nil
	}
	var doc map[string]any
	if json.Unmarshal([]byte(text), &doc) != nil {
		return nil
	}
	data, _ := doc["data"].(map[string]any)
	rows, _ := data["chart"].([]any)
	bars := []map[string]any{}
	for _, r := range rows {
		rm, ok := r.(map[string]any)
		if !ok {
			continue
		}
		ts, okT := toFloat(rm["x"])
		price, okP := toFloat(rm["y"])
		if !okT || !okP {
			continue
		}
		pv := price
		if b := makeCandle(int64(ts)/1000, pv, pv, pv, pv, 0); b != nil {
			bars = append(bars, b)
		}
	}
	return bars
}

func fetchAlt(symbol, rangeKey string) (map[string]any, error) {
	problems := []string{}
	quote, errQ := fetchTencentQuote(symbol)
	if errQ != nil {
		problems = append(problems, errQ.Error())
	}
	code := tencentCode(symbol)
	type srcFn func() []map[string]any
	sources := []srcFn{}
	if code != "" && !strings.HasPrefix(code, "us") {
		c := code
		sources = append(sources, func() []map[string]any { return tencentCandles(c, rangeKey) })
	}
	if !strings.HasPrefix(symbol, "^") {
		sources = append(sources, func() []map[string]any { return sinaUSCandles(symbol, rangeKey) })
	}
	if strings.HasPrefix(symbol, "^") {
		if _, ok := nasdaqIndexSyms[symbol]; ok {
			sources = append(sources, func() []map[string]any { return nasdaqCandles(symbol) })
		}
	}
	if !strings.HasPrefix(symbol, "^") && strings.HasPrefix(code, "us") {
		sources = append(sources, func() []map[string]any { return nasdaqCandles(symbol) })
	}

	candles := []map[string]any{}
	for _, fn := range sources {
		candles = fn()
		if len(candles) > 0 {
			break
		}
	}
	if quote == nil && len(candles) == 0 {
		if len(problems) > 0 {
			return nil, errors.New(problems[0])
		}
		return nil, errors.New("no fallback source for " + symbol)
	}
	if quote == nil {
		last := candles[len(candles)-1]
		currency := "USD"
		if strings.HasPrefix(code, "hk") {
			currency = "HKD"
		} else if strings.HasPrefix(code, "sh") || strings.HasPrefix(code, "sz") {
			currency = "CNY"
		}
		quote = map[string]any{
			"symbol": symbol, "name": symbol, "kind": inferKind(symbol, ""), "currency": currency,
			"exchange": "", "market_state": "", "price": last["c"], "prev_close": nil, "change": nil,
			"change_pct": nil, "open": last["o"], "high": last["h"], "low": last["l"], "high_52w": nil,
			"low_52w": nil, "volume": last["v"], "updated_at": last["t"], "source": "fallback",
		}
	}
	quote["range"] = rangeKey
	quote["spark"] = sparkOfCandles(candles)
	quote["candles"] = candles
	return quote, nil
}

// ---------------------------------------------------------------- Public fetch API

func copyShallow(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func fetchChart(symbol, rangeKey string, includeCandles bool) (map[string]any, error) {
	sym := normalizeSymbol(symbol)
	rkey := rangeKey
	if _, ok := rangeMap[rkey]; !ok {
		rkey = "1d"
	}
	ttl := 60 * time.Second
	if rkey == "1d" {
		ttl = 15 * time.Second
	}
	key := "chart:" + sym + ":" + rkey
	if v, ok := cacheGet(key, ttl); ok {
		c := copyShallow(v.(map[string]any))
		if !includeCandles {
			delete(c, "candles")
		}
		return c, nil
	}
	res, err := fetchYahooChart(sym, rkey)
	if err != nil || res == nil {
		if inferKind(sym, "") == "crypto" {
			res, err = fetchBinanceCrypto(sym, rkey)
		} else {
			res, err = fetchAlt(sym, rkey)
		}
	}
	if err != nil || res == nil {
		return nil, err
	}
	cacheSet(key, res)
	c := copyShallow(res)
	if !includeCandles {
		delete(c, "candles")
	}
	return c, nil
}

type quoteIn struct {
	Symbol string
	Name   string
	Kind   string
}

func fetchQuotesBatch(entries []quoteIn) []map[string]any {
	out := make([]map[string]any, len(entries))
	if len(entries) == 0 {
		return out
	}
	workers := minInt(8, len(entries))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				e := entries[i]
				data, err := fetchChart(e.Symbol, "1d", false)
				if err == nil && data != nil {
					name := e.Name
					if name != "" && name != e.Symbol {
						data["display_name"] = name
					} else {
						data["display_name"] = firstNonEmptyStr(anyString(data["name"]), e.Symbol)
					}
					data["ok"] = true
					out[i] = data
					continue
				}
				errStr := "fetch failed"
				if err != nil {
					errStr = err.Error()
				}
				name := firstNonEmptyStr(e.Name, e.Symbol)
				kind := firstNonEmptyStr(e.Kind, inferKind(e.Symbol, ""))
				out[i] = map[string]any{
					"ok": false, "symbol": e.Symbol, "name": name, "display_name": name, "kind": kind, "error": errStr,
				}
			}
		}()
	}
	for i := range entries {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return out
}

// ---------------------------------------------------------------- Symbol search

func suggestSymbol(market, code, kind string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return ""
	}
	isIndex := strings.ToUpper(kind) == "ZS"
	switch market {
	case "us":
		if isIndex {
			inv := map[string]string{}
			for k, v := range usIndexCodes {
				inv[v] = k
			}
			if s, ok := inv["us"+strings.ToUpper(code)]; ok {
				return s
			}
			return "^" + strings.ToUpper(code)
		}
		parts := strings.Split(code, ".")
		if len(parts) > 1 {
			if _, ok := usExchangeSuffix[strings.ToLower(parts[len(parts)-1])]; ok {
				parts = parts[:len(parts)-1]
			}
		}
		return strings.ToUpper(strings.Join(parts, "."))
	case "hk":
		if digitsRe.MatchString(code) {
			n, _ := strconv.Atoi(code)
			return fmt.Sprintf("%04d.HK", n)
		}
		return usIndexCodes["^"+strings.ToUpper(code)]
	case "sh", "sz":
		if digitsRe.MatchString(code) {
			suf := "SS"
			if market == "sz" {
				suf = "SZ"
			}
			return code + "." + suf
		}
	}
	return ""
}

var vHintRe = regexp.MustCompile(`(?s)v_hint="(.*)"`)

func tencentSearch(query string) []map[string]any {
	u := tencentSuggestURL + "?v=2&q=" + url.QueryEscape(query) + "&t=all"
	text, err := getText(u, map[string]string{"Referer": "https://gu.qq.com/"}, "gbk")
	if err != nil {
		return nil
	}
	m := vHintRe.FindStringSubmatch(text)
	if m == nil {
		return nil
	}
	var payload string
	if json.Unmarshal([]byte(`"`+m[1]+`"`), &payload) != nil {
		return nil
	}
	out := []map[string]any{}
	seen := map[string]bool{}
	for _, entry := range strings.Split(payload, "^") {
		parts := strings.Split(entry, "~")
		if len(parts) < 5 {
			continue
		}
		market, code, name, kind := parts[0], parts[1], parts[2], parts[4]
		sym := suggestSymbol(market, code, kind)
		if sym == "" || seen[sym] {
			continue
		}
		seen[sym] = true
		label := "stock"
		if strings.ToUpper(kind) == "ZS" {
			label = "index"
		} else if strings.ToUpper(kind) == "ETF" {
			label = "etf"
		}
		r := []rune(name)
		if len(r) > 40 {
			name = string(r[:40])
		}
		out = append(out, map[string]any{
			"symbol": sym, "name": firstNonEmptyStr(name, sym), "kind": label, "exchange": strings.ToUpper(market),
		})
	}
	return out
}

func searchSymbols(query string) []map[string]any {
	q := strings.TrimSpace(query)
	if q == "" {
		return []map[string]any{}
	}
	key := "search:" + strings.ToLower(q)
	if v, ok := cacheGet(key, 120*time.Second); ok {
		return v.([]map[string]any)
	}
	results := []map[string]any{}
	upper := strings.ToUpper(q)
	if alias, ok := cryptoAliases[upper]; ok {
		results = append(results, map[string]any{"symbol": alias, "name": upper, "kind": "crypto", "exchange": "CRYPTO"})
	}
	for _, host := range yahooHosts {
		u := host + "/v1/finance/search?q=" + url.QueryEscape(q) + "&quotesCount=8&newsCount=0"
		raw, _, err := httpGet(u, nil)
		if err != nil {
			continue
		}
		var payload struct {
			Quotes []map[string]any `json:"quotes"`
		}
		if json.Unmarshal(raw, &payload) != nil {
			continue
		}
		seen := map[string]bool{}
		for _, r := range results {
			seen[strings.ToUpper(anyString(r["symbol"]))] = true
		}
		for _, item := range payload.Quotes {
			sym := strings.TrimSpace(anyString(item["symbol"]))
			if sym == "" || seen[sym] {
				continue
			}
			seen[sym] = true
			name := firstNonEmptyStr(anyString(item["shortname"]), anyString(item["longname"]), sym)
			r := []rune(name)
			if len(r) > 40 {
				name = string(r[:40])
			}
			results = append(results, map[string]any{
				"symbol": sym, "name": name, "kind": inferKind(sym, anyString(item["quoteType"])),
				"exchange": firstNonEmptyStr(anyString(item["exchDisp"]), anyString(item["exchange"])),
			})
		}
		break
	}
	if len(results) == 0 {
		results = tencentSearch(q)
	}
	if results == nil {
		results = []map[string]any{}
	}
	if len(results) > 10 {
		results = results[:10]
	}
	cacheSet(key, results)
	return results
}
