"""Markets plugin implementation: watchlist config, Yahoo Finance + Binance/Chinese fallbacks, caching.

Supports global equities (US, HK, CN, ETFs, indices) and cryptocurrencies with zero API keys.
Only the Python standard library and ``requests`` (already shipped by ihub) are used.
"""

from __future__ import annotations

import concurrent.futures
import datetime
import hashlib
import json
import os
import pathlib
import re
import threading
import time
from typing import Any

import requests

CONFIG_NAME = "markets.json"
TIMEOUT = 8
YAHOO_HOSTS = ("https://query1.finance.yahoo.com", "https://query2.finance.yahoo.com")
BINANCE_API = "https://api.binance.com/api/v3"

#: Fallback sources, used when Yahoo refuses (it rate-limits by IP and then answers ``429`` to every
#: request, which would otherwise leave every stock cell empty). Each is key-less, and they divide the
#: work by what they actually serve: Tencent quotes everything and history for HK/CN, Sina has US
#: 5-minute and daily bars, Nasdaq has the intraday line for the indices Sina does not carry.
TENCENT_QUOTE = "https://qt.gtimg.cn/q="
TENCENT_KLINE = "https://web.ifzq.gtimg.cn/appstock/app/fqkline/get"
TENCENT_MINUTE = "https://web.ifzq.gtimg.cn/appstock/app/minute/query"
TENCENT_SUGGEST = "https://smartbox.gtimg.cn/s3/"
SINA_US_DAILY = "https://stock.finance.sina.com.cn/usstock/api/jsonp_v2.php/var%20_=/US_MinKService.getDailyK"
SINA_US_MIN = "https://stock.finance.sina.com.cn/usstock/api/jsonp_v2.php/var%20_=/US_MinKService.getMinK"
NASDAQ_CHART = "https://api.nasdaq.com/api/quote/{symbol}/chart?assetclass={cls}"

#: Yahoo index tickers -> Tencent codes (quotes for all of them) / Nasdaq chart symbols.
US_INDEX_CODES = {"^IXIC": "usIXIC", "^GSPC": "usINX", "^DJI": "usDJI", "^NDX": "usNDX", "^HSI": "hkHSI"}
NASDAQ_INDEX_SYMBOLS = {"^IXIC": "COMP", "^NDX": "NDX"}
US_EXCHANGE_SUFFIXES = {"oq": "NASDAQ", "n": "NYSE", "am": "AMEX", "ps": "PINK", "p": "NYSE"}

#: Range preset -> calendar days, for the fallback sources (Yahoo takes its own range strings).
RANGE_DAYS = {"1d": 1, "5d": 7, "1mo": 31, "3mo": 93, "6mo": 186, "1y": 366}

HEADERS = {
    "User-Agent": (
        "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) "
        "AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
    ),
    "Accept": "application/json,text/plain,*/*",
}

#: Common crypto tickers so users can type `BTC` or `SOL` instead of `BTC-USD`.
CRYPTO_ALIASES: dict[str, str] = {
    "BTC": "BTC-USD",
    "ETH": "ETH-USD",
    "SOL": "SOL-USD",
    "BNB": "BNB-USD",
    "XRP": "XRP-USD",
    "DOGE": "DOGE-USD",
    "ADA": "ADA-USD",
    "AVAX": "AVAX-USD",
    "DOT": "DOT-USD",
    "LINK": "LINK-USD",
    "SUI": "SUI-USD",
    "TON": "TON-USD",
    "LTC": "LTC-USD",
    "UNI": "UNI-USD",
    "ARB": "ARB-USD",
    "OP": "OP-USD",
    "NEAR": "NEAR-USD",
    "APT": "APT-USD",
    "PEPE": "PEPE-USD",
    "SHIB": "SHIB-USD",
}

#: Default watchlist (ASCII only so locale checks stay clean; user can customize anytime).
DEFAULT_SYMBOLS: list[dict[str, str]] = [
    {"symbol": "NVDA", "name": "NVIDIA", "kind": "stock"},
    {"symbol": "AAPL", "name": "Apple", "kind": "stock"},
    {"symbol": "TSLA", "name": "Tesla", "kind": "stock"},
    {"symbol": "MSFT", "name": "Microsoft", "kind": "stock"},
    {"symbol": "^IXIC", "name": "NASDAQ", "kind": "index"},
    {"symbol": "BTC-USD", "name": "Bitcoin", "kind": "crypto"},
    {"symbol": "ETH-USD", "name": "Ethereum", "kind": "crypto"},
    {"symbol": "SOL-USD", "name": "Solana", "kind": "crypto"},
]

DEFAULT_CONFIG: dict[str, Any] = {
    "color_scheme": "us",  # "us" (green up / red down) | "cn" (red up / green down)
    "refresh_sec": 30,
    "symbols": DEFAULT_SYMBOLS,
}

#: Range presets -> (yahoo range, yahoo interval, binance interval, binance limit).
RANGE_MAP: dict[str, tuple[str, str, str, int]] = {
    "1d": ("1d", "5m", "15m", 96),
    "5d": ("5d", "15m", "1h", 120),
    "1mo": ("1mo", "1h", "4h", 180),
    "3mo": ("3mo", "1d", "1d", 90),
    "6mo": ("6mo", "1d", "1d", 180),
    "1y": ("1y", "1d", "1d", 365),
}

_CACHE_LOCK = threading.Lock()
_CACHE: dict[str, tuple[float, Any]] = {}
#: Set when Yahoo answers 429, so the next few minutes skip it instead of paying a timeout per symbol.
_YAHOO_COOLDOWN: dict[str, float] = {"until": 0.0}


def _cache_get(key: str, ttl: float) -> Any | None:
    now = time.monotonic()
    with _CACHE_LOCK:
        entry = _CACHE.get(key)
        if entry and now - entry[0] < ttl:
            return entry[1]
    return None


def _cache_set(key: str, value: Any) -> None:
    with _CACHE_LOCK:
        _CACHE[key] = (time.monotonic(), value)


def config_dir() -> pathlib.Path:
    """Host config root (`IHUB_SETTINGS_FILE` > `IHUB_CONFIG_DIR` > `~/.ihub`)."""
    explicit = os.environ.get("IHUB_SETTINGS_FILE", "").strip()
    if explicit:
        return pathlib.Path(explicit).expanduser().parent
    raw = os.environ.get("IHUB_CONFIG_DIR", "").strip()
    if raw:
        return pathlib.Path(raw).expanduser()
    return pathlib.Path.home() / ".ihub"


def config_path() -> pathlib.Path:
    return config_dir() / CONFIG_NAME


def slug(symbol: str) -> str:
    """Stable tile-id suffix derived from a ticker symbol."""
    raw = (symbol or "").strip().lower()
    cleaned = re.sub(r"[^a-z0-9-]+", "-", raw).strip("-")
    if cleaned:
        return cleaned[:32]
    digest = hashlib.sha1(raw.encode("utf-8")).hexdigest()[:6]
    return f"sym-{digest}"


def normalize_symbol(raw: str) -> str:
    """Normalize user input (e.g. `btc` -> `BTC-USD`, `nvda` -> `NVDA`, `btcusdt` -> `BTC-USD`)."""
    sym = (raw or "").strip().upper()
    if not sym:
        return ""
    if sym in CRYPTO_ALIASES:
        return CRYPTO_ALIASES[sym]
    if sym.endswith("USDT") and len(sym) > 4 and "-" not in sym:
        return f"{sym[:-4]}-USD"
    return sym


def infer_kind(symbol: str, quote_type: str = "") -> str:
    qt = (quote_type or "").upper()
    if qt == "CRYPTOCURRENCY" or symbol.endswith(("-USD", "-USDT", "-EUR", "-BTC")):
        return "crypto"
    if qt == "INDEX" or symbol.startswith("^"):
        return "index"
    if qt == "ETF":
        return "etf"
    return "stock"


def _sanitize_entry(item: Any) -> dict[str, str] | None:
    if isinstance(item, str):
        sym = normalize_symbol(item)
        if not sym:
            return None
        return {"symbol": sym, "name": sym, "kind": infer_kind(sym)}
    if not isinstance(item, dict):
        return None
    sym = normalize_symbol(str(item.get("symbol") or ""))
    if not sym:
        return None
    name = str(item.get("name") or sym).strip()[:40] or sym
    kind = str(item.get("kind") or "").strip().lower()
    if kind not in ("stock", "crypto", "index", "etf"):
        kind = infer_kind(sym)
    return {"symbol": sym, "name": name, "kind": kind}


def load_config() -> dict[str, Any]:
    path = config_path()
    if not path.exists():
        return {
            "color_scheme": DEFAULT_CONFIG["color_scheme"],
            "refresh_sec": DEFAULT_CONFIG["refresh_sec"],
            "symbols": [dict(x) for x in DEFAULT_SYMBOLS],
        }
    try:
        raw = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        return {
            "color_scheme": DEFAULT_CONFIG["color_scheme"],
            "refresh_sec": DEFAULT_CONFIG["refresh_sec"],
            "symbols": [dict(x) for x in DEFAULT_SYMBOLS],
        }
    scheme = raw.get("color_scheme") if raw.get("color_scheme") in ("us", "cn") else "us"
    try:
        refresh_sec = int(raw.get("refresh_sec", 30))
    except (TypeError, ValueError):
        refresh_sec = 30
    refresh_sec = max(0, min(300, refresh_sec))

    seen: set[str] = set()
    symbols: list[dict[str, str]] = []
    for item in raw.get("symbols") or []:
        entry = _sanitize_entry(item)
        if entry and entry["symbol"] not in seen:
            seen.add(entry["symbol"])
            symbols.append(entry)
    return {"color_scheme": scheme, "refresh_sec": refresh_sec, "symbols": symbols}


def save_config(cfg: dict[str, Any]) -> dict[str, Any]:
    path = config_path()
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(cfg, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    return cfg


def _num(val: Any) -> float | None:
    if val is None:
        return None
    try:
        f = float(val)
    except (TypeError, ValueError):
        return None
    if f != f:  # NaN check
        return None
    return f


def format_price(value: float | None, currency: str = "USD") -> str:
    if value is None:
        return "—"
    prefix = "$" if currency == "USD" else ("HK$" if currency == "HKD" else ("¥" if currency in ("CNY", "JPY") else ""))
    abs_v = abs(value)
    if abs_v >= 1000:
        return f"{prefix}{value:,.2f}"
    if abs_v >= 1:
        return f"{prefix}{value:.2f}"
    if abs_v >= 0.01:
        return f"{prefix}{value:.4f}"
    return f"{prefix}{value:.6f}"


def format_pct(value: float | None) -> str:
    if value is None:
        return "—"
    sign = "+" if value > 0 else ""
    return f"{sign}{value:.2f}%"


def _fetch_yahoo_chart(symbol: str, range_key: str = "1d") -> dict[str, Any]:
    y_range, y_interval, _, _ = RANGE_MAP.get(range_key, RANGE_MAP["1d"])
    if time.monotonic() < _YAHOO_COOLDOWN["until"]:
        raise RuntimeError("Yahoo Finance is rate-limiting this address")
    last_err: Exception | None = None
    data: dict[str, Any] | None = None
    for host in YAHOO_HOSTS:
        try:
            resp = requests.get(
                f"{host}/v8/finance/chart/{requests.utils.quote(symbol, safe='')}",
                params={"range": y_range, "interval": y_interval, "includePrePost": "false"},
                headers=HEADERS,
                timeout=TIMEOUT,
            )
            if resp.status_code == 429:
                # Yahoo throttles by IP and then answers 429 to everything: stop asking for a while so
                # a watchlist refresh does not spend a timeout per symbol before the fallback runs.
                _YAHOO_COOLDOWN["until"] = time.monotonic() + 60.0
            resp.raise_for_status()
            data = resp.json()
            break
        except Exception as exc:  # noqa: BLE001
            last_err = exc
    if data is None:
        raise last_err or RuntimeError("Yahoo Finance unreachable")

    chart = data.get("chart") or {}
    if chart.get("error"):
        desc = (chart["error"] or {}).get("description") or "symbol error"
        raise ValueError(str(desc))
    results = chart.get("result") or []
    if not results:
        raise ValueError(f"No data for {symbol}")

    res = results[0]
    meta = res.get("meta") or {}
    timestamps = res.get("timestamp") or []
    quote = ((res.get("indicators") or {}).get("quote") or [{}])[0] or {}
    opens = quote.get("open") or []
    highs = quote.get("high") or []
    lows = quote.get("low") or []
    closes = quote.get("close") or []
    volumes = quote.get("volume") or []

    candles: list[dict[str, Any]] = []
    for i, ts in enumerate(timestamps):
        c = _num(closes[i] if i < len(closes) else None)
        if c is None:
            continue
        o = _num(opens[i] if i < len(opens) else None)
        h = _num(highs[i] if i < len(highs) else None)
        l = _num(lows[i] if i < len(lows) else None)
        v = _num(volumes[i] if i < len(volumes) else None) or 0.0
        candles.append({
            "t": int(ts),
            "o": o if o is not None else c,
            "h": h if h is not None else c,
            "l": l if l is not None else c,
            "c": c,
            "v": v,
        })

    price = _num(meta.get("regularMarketPrice"))
    if price is None and candles:
        price = candles[-1]["c"]
    prev_close = _num(meta.get("chartPreviousClose"))
    if prev_close is None:
        prev_close = _num(meta.get("previousClose"))
    if prev_close is None and candles:
        prev_close = candles[0]["o"]

    change = (price - prev_close) if (price is not None and prev_close is not None) else None
    change_pct = ((change / prev_close) * 100.0) if (change is not None and prev_close) else None

    day_high = _num(meta.get("regularMarketDayHigh"))
    day_low = _num(meta.get("regularMarketDayLow"))
    if day_high is None and candles:
        day_high = max(x["h"] for x in candles)
    if day_low is None and candles:
        day_low = min(x["l"] for x in candles)

    day_open = candles[0]["o"] if candles else price
    volume = _num(meta.get("regularMarketVolume"))
    if volume is None and candles:
        volume = sum(x["v"] for x in candles)

    kind = infer_kind(symbol, str(meta.get("instrumentType") or ""))
    spark = [x["c"] for x in candles]
    if len(spark) > 48:
        step = len(spark) / 48.0
        spark = [spark[int(i * step)] for i in range(47)] + [spark[-1]]

    return {
        "symbol": str(meta.get("symbol") or symbol),
        "name": str(meta.get("shortName") or meta.get("longName") or symbol),
        "kind": kind,
        "currency": str(meta.get("currency") or "USD"),
        "exchange": str(meta.get("exchangeName") or meta.get("fullExchangeName") or ""),
        "market_state": "24/7" if kind == "crypto" else str(meta.get("marketState") or ""),
        "price": price,
        "prev_close": prev_close,
        "change": change,
        "change_pct": change_pct,
        "open": day_open,
        "high": day_high,
        "low": day_low,
        "high_52w": _num(meta.get("fiftyTwoWeekHigh")),
        "low_52w": _num(meta.get("fiftyTwoWeekLow")),
        "volume": volume,
        "updated_at": int(meta.get("regularMarketTime") or time.time()),
        "range": range_key,
        "spark": spark,
        "candles": candles,
        "source": "yahoo",
    }


def _fetch_binance_crypto(symbol: str, range_key: str = "1d") -> dict[str, Any]:
    """Fallback for crypto pairs (e.g. `BTC-USD` -> `BTCUSDT` on Binance)."""
    base = symbol.split("-")[0].upper()
    pair = f"{base}USDT"
    _, _, b_interval, b_limit = RANGE_MAP.get(range_key, RANGE_MAP["1d"])

    t_resp = requests.get(
        f"{BINANCE_API}/ticker/24hr",
        params={"symbol": pair},
        headers=HEADERS,
        timeout=TIMEOUT,
    )
    t_resp.raise_for_status()
    tk = t_resp.json()

    k_resp = requests.get(
        f"{BINANCE_API}/klines",
        params={"symbol": pair, "interval": b_interval, "limit": b_limit},
        headers=HEADERS,
        timeout=TIMEOUT,
    )
    k_resp.raise_for_status()
    raw_k = k_resp.json()

    candles = [
        {
            "t": int(row[0] // 1000),
            "o": float(row[1]),
            "h": float(row[2]),
            "l": float(row[3]),
            "c": float(row[4]),
            "v": float(row[5]),
        }
        for row in raw_k
    ]
    price = _num(tk.get("lastPrice"))
    prev_close = _num(tk.get("openPrice"))
    change = _num(tk.get("priceChange"))
    change_pct = _num(tk.get("priceChangePercent"))
    spark = [x["c"] for x in candles[-48:]]

    return {
        "symbol": symbol,
        "name": base,
        "kind": "crypto",
        "currency": "USD",
        "exchange": "Binance",
        "market_state": "24/7",
        "price": price,
        "prev_close": prev_close,
        "change": change,
        "change_pct": change_pct,
        "open": prev_close,
        "high": _num(tk.get("highPrice")),
        "low": _num(tk.get("lowPrice")),
        "high_52w": None,
        "low_52w": None,
        "volume": _num(tk.get("quoteVolume")),
        "updated_at": int(time.time()),
        "range": range_key,
        "spark": spark,
        "candles": candles,
        "source": "binance",
    }


# ---------------------------------------------------------------- fallback sources


def tencent_code(symbol: str) -> str:
    """Map a Yahoo-style ticker to the code Tencent quotes use (`0700.HK` -> `hk00700`)."""
    sym = (symbol or "").strip().upper()
    if not sym or sym.endswith("-USD") or sym.endswith("-USDT"):
        return ""
    if sym in US_INDEX_CODES:
        return US_INDEX_CODES[sym]
    if sym.startswith("^"):
        return ""
    if sym.endswith(".HK"):
        digits = sym[:-3].lstrip("0") or "0"
        return f"hk{int(digits):05d}" if digits.isdigit() else ""
    if sym.endswith((".SS", ".SH")):
        code = sym[:-3]
        return f"sh{code}" if code.isdigit() else ""
    if sym.endswith(".SZ"):
        code = sym[:-3]
        return f"sz{code}" if code.isdigit() else ""
    if re.fullmatch(r"[A-Z][A-Z0-9.\-]{0,9}", sym):
        return "us" + sym.replace("-", ".")
    return ""


def _epoch(value: str) -> int | None:
    """Parse one of the timestamp shapes the fallback sources use (local exchange time)."""
    text = str(value or "").strip()
    for fmt in ("%Y-%m-%d %H:%M:%S", "%Y/%m/%d %H:%M:%S", "%Y-%m-%d %H:%M", "%Y-%m-%d", "%Y%m%d%H%M%S", "%Y%m%d"):
        try:
            return int(time.mktime(time.strptime(text, fmt)))
        except ValueError:
            continue
    return None


def _get(url: str, headers: dict[str, str] | None = None, encoding: str = "utf-8") -> str:
    resp = requests.get(url, headers={**HEADERS, **(headers or {})}, timeout=TIMEOUT)
    resp.raise_for_status()
    return resp.content.decode(encoding, "replace")


def _candle(ts: Any, o: Any, h: Any, l: Any, c: Any, v: Any) -> dict[str, Any] | None:
    close = _num(c)
    if ts is None or close is None:
        return None
    open_ = _num(o)
    high = _num(h)
    low = _num(l)
    return {
        "t": int(ts),
        "o": open_ if open_ is not None else close,
        "h": high if high is not None else close,
        "l": low if low is not None else close,
        "c": close,
        "v": _num(v) or 0.0,
    }


def _spark_of(candles: list[dict[str, Any]]) -> list[float]:
    closes = [c["c"] for c in candles]
    if len(closes) > 48:
        step = len(closes) / 48.0
        closes = [closes[int(i * step)] for i in range(47)] + [closes[-1]]
    return closes


def _fetch_tencent_quote(symbol: str) -> dict[str, Any]:
    """Quote for US/HK/CN stocks, ETFs and indices (GBK text, `~`-separated fields)."""
    code = tencent_code(symbol)
    if not code:
        raise ValueError(f"no fallback quote for {symbol}")
    text = _get(TENCENT_QUOTE + code, {"Referer": "https://gu.qq.com/"}, encoding="gbk")
    start, end = text.find('"'), text.rfind('"')
    fields = text[start + 1:end].split("~") if start >= 0 and end > start else []
    if len(fields) < 35 or _num(fields[3]) is None:
        raise ValueError(f"no fallback quote for {symbol}")

    market = code[:2]
    price = _num(fields[3])
    prev_close = _num(fields[4])
    change = _num(fields[31])
    change_pct = _num(fields[32])
    if change is None and price is not None and prev_close is not None:
        change = price - prev_close
    if change_pct is None and change is not None and prev_close:
        change_pct = change / prev_close * 100.0

    if market == "us":
        currency, exchange = "USD", US_EXCHANGE_SUFFIXES.get(str(fields[2]).split(".")[-1].lower(), "US")
        volume = _num(fields[36])
        high_52w, low_52w = _num(fields[48]), _num(fields[49])
    elif market == "hk":
        currency, exchange, volume = "HKD", "HKEX", _num(fields[36])
        high_52w = low_52w = None
    else:
        currency = "CNY"
        exchange = "SSE" if market == "sh" else "SZSE"
        # Tencent quotes/mainland volume in 手 (100 shares)
        volume = (_num(fields[6]) or 0.0) * 100 or None
        high_52w = low_52w = None

    quote_time = _epoch(fields[30])
    return {
        "symbol": symbol,
        "name": str(fields[1]).strip() or symbol,
        "kind": infer_kind(symbol),
        "currency": currency,
        "exchange": exchange,
        "market_state": "",
        "price": price,
        "prev_close": prev_close,
        "change": change,
        "change_pct": change_pct,
        "open": _num(fields[5]),
        "high": _num(fields[33]),
        "low": _num(fields[34]),
        "high_52w": high_52w,
        "low_52w": low_52w,
        "volume": volume,
        "updated_at": quote_time or int(time.time()),
        "source": "tencent",
    }


def _tencent_minute_candles(code: str) -> list[dict[str, Any]]:
    data = json.loads(_get(f"{TENCENT_MINUTE}?code={code}", {"Referer": "https://gu.qq.com/"}))
    node = ((data.get("data") or {}).get(code) or {})
    minute = (node.get("data") or {})
    rows = minute.get("data") or []
    day = str(minute.get("date") or "")
    base = day if re.fullmatch(r"\d{8}", day) else datetime.date.today().strftime("%Y%m%d")
    bars: list[dict[str, Any]] = []
    for row in rows:
        parts = str(row).split()
        if len(parts) < 2 or len(parts[0]) != 4 or not parts[0].isdigit():
            continue
        stamp = f"{base[:4]}-{base[4:6]}-{base[6:]} {parts[0][:2]}:{parts[0][2:]}:00"
        bar = _candle(_epoch(stamp), parts[1], parts[1], parts[1], parts[1], parts[2] if len(parts) > 2 else 0)
        if bar:
            bars.append(bar)
    return bars


def _tencent_candles(code: str, range_key: str) -> list[dict[str, Any]]:
    """Intraday minutes for `1d`, daily bars (`qfqday`/`day`) for anything longer."""
    if range_key == "1d":
        bars = _tencent_minute_candles(code)
        if len(bars) >= 2:
            return bars
    days = RANGE_DAYS.get(range_key, 1)
    start = (datetime.date.today() - datetime.timedelta(days=max(days * 2, 10))).isoformat()
    end = datetime.date.today().isoformat()
    url = f"{TENCENT_KLINE}?param={code},day,{start},{end},{min(1000, days + 10)},qfq"
    data = json.loads(_get(url, {"Referer": "https://gu.qq.com/"}))
    node = (data.get("data") or {}).get(code) or {}
    rows = node.get("qfqday") or node.get("day") or []
    bars = []
    for row in rows:
        if len(row) < 6:
            continue
        # Tencent row order: date, open, close, high, low, volume
        bar = _candle(_epoch(row[0]), row[1], row[3], row[4], row[2], row[5])
        if bar:
            bars.append(bar)
    return bars


def _sina_json(url: str) -> Any:
    text = _get(url, {"Referer": "https://finance.sina.com.cn"}, encoding="gbk")
    match = re.search(r"\(\s*(\[.*\]|\{.*\}|null)\s*\)", text, re.S)
    if not match:
        return None
    body = match.group(1)
    return None if body == "null" else json.loads(body)


def _sina_us_candles(symbol: str, range_key: str) -> list[dict[str, Any]]:
    """US 5-minute bars (`1d`/`5d`) or daily bars from Sina (indices answer `null`)."""
    code = symbol.lower().replace("-", ".")
    rows: list[dict[str, Any]] = []
    if range_key in ("1d", "5d"):
        rows = _sina_json(f"{SINA_US_MIN}?symbol={code}&type=5") or []
    if not rows:
        rows = _sina_json(f"{SINA_US_DAILY}?symbol={code}&___qn=3") or []
    bars: list[dict[str, Any]] = []
    for row in rows:
        bar = _candle(_epoch(row.get("d")), row.get("o"), row.get("h"), row.get("l"), row.get("c"), row.get("v"))
        if bar:
            bars.append(bar)
    if not bars:
        return []
    if range_key == "1d":
        # The 5-minute series spans several sessions: keep the last one.
        last_day = datetime.datetime.fromtimestamp(bars[-1]["t"]).date()
        intraday = [b for b in bars if datetime.datetime.fromtimestamp(b["t"]).date() == last_day]
        if len(intraday) >= 2:
            return intraday
    cutoff = time.time() - RANGE_DAYS.get(range_key, 1) * 86400
    return [b for b in bars if b["t"] >= cutoff][-400:] or bars[-2:]


def _nasdaq_candles(symbol: str) -> list[dict[str, Any]]:
    """Nasdaq's intraday line — the only history available for ^IXIC/^NDX and a US last resort."""
    data_symbol = NASDAQ_INDEX_SYMBOLS.get(symbol, symbol.upper())
    asset = "index" if symbol.startswith("^") else "stocks"
    data = json.loads(_get(NASDAQ_CHART.format(symbol=data_symbol, cls=asset)))
    rows = ((data.get("data") or {}).get("chart") or [])
    bars = []
    for row in rows:
        if not isinstance(row, dict):
            continue
        ts = row.get("x")
        price = row.get("y")
        if ts is None or price is None:
            continue
        bar = _candle(int(ts) // 1000, price, price, price, price, 0)
        if bar:
            bars.append(bar)
    return bars


def _fetch_alt(symbol: str, range_key: str) -> dict[str, Any]:
    """Same result shape as `_fetch_yahoo_chart`, assembled from whichever fallback source has data."""
    problems: list[str] = []
    quote: dict[str, Any] | None = None
    try:
        quote = _fetch_tencent_quote(symbol)
    except Exception as exc:  # noqa: BLE001
        problems.append(str(exc))

    code = tencent_code(symbol)
    sources: list[Any] = []
    if code and not code.startswith("us"):
        sources.append(lambda: _tencent_candles(code, range_key))
    if not symbol.startswith("^"):
        sources.append(lambda: _sina_us_candles(symbol, range_key))
    if symbol.startswith("^") and symbol in NASDAQ_INDEX_SYMBOLS:
        sources.append(lambda: _nasdaq_candles(symbol))
    if not symbol.startswith("^") and code.startswith("us"):
        sources.append(lambda: _nasdaq_candles(symbol))

    candles: list[dict[str, Any]] = []
    for fetch in sources:
        try:
            candles = fetch()
        except Exception as exc:  # noqa: BLE001
            problems.append(str(exc))
            candles = []
        if candles:
            break

    if quote is None and not candles:
        raise ValueError(problems[0] if problems else f"no fallback source for {symbol}")
    if quote is None:
        last = candles[-1]
        currency = "HKD" if code.startswith("hk") else ("CNY" if code.startswith(("sh", "sz")) else "USD")
        quote = {
            "symbol": symbol,
            "name": symbol,
            "kind": infer_kind(symbol),
            "currency": currency,
            "exchange": "",
            "market_state": "",
            "price": last["c"],
            "prev_close": None,
            "change": None,
            "change_pct": None,
            "open": last["o"],
            "high": last["h"],
            "low": last["l"],
            "high_52w": None,
            "low_52w": None,
            "volume": last["v"],
            "updated_at": last["t"],
            "source": "fallback",
        }
    quote["range"] = range_key
    quote["spark"] = _spark_of(candles)
    quote["candles"] = candles
    return quote


def fetch_chart(symbol: str, range_key: str = "1d", *, include_candles: bool = True) -> dict[str, Any]:
    """Quote + OHLCV candles for one symbol: Yahoo first, then the key-less fallbacks."""
    sym = normalize_symbol(symbol)
    rkey = range_key if range_key in RANGE_MAP else "1d"
    ttl = 15.0 if rkey == "1d" else 60.0
    cache_key = f"chart:{sym}:{rkey}"
    cached = _cache_get(cache_key, ttl)
    if cached is not None:
        return dict(cached) if include_candles else {k: v for k, v in cached.items() if k != "candles"}

    try:
        result = _fetch_yahoo_chart(sym, rkey)
    except Exception:  # noqa: BLE001 — Yahoo refused (or does not know the symbol): try the fallbacks
        result = _fetch_binance_crypto(sym, rkey) if infer_kind(sym) == "crypto" else _fetch_alt(sym, rkey)

    _cache_set(cache_key, result)
    return dict(result) if include_candles else {k: v for k, v in result.items() if k != "candles"}


def fetch_quotes_batch(entries: list[dict[str, str]]) -> list[dict[str, Any]]:
    """Fetch quotes + sparklines for a list of watchlist entries in parallel."""
    if not entries:
        return []

    def _one(entry: dict[str, str]) -> dict[str, Any]:
        sym = entry["symbol"]
        try:
            data = fetch_chart(sym, "1d", include_candles=False)
            if entry.get("name") and entry["name"] != sym:
                data["display_name"] = entry["name"]
            else:
                data["display_name"] = data.get("name") or sym
            data["ok"] = True
            return data
        except Exception as exc:  # noqa: BLE001
            return {
                "ok": False,
                "symbol": sym,
                "name": entry.get("name") or sym,
                "display_name": entry.get("name") or sym,
                "kind": entry.get("kind") or infer_kind(sym),
                "error": str(exc),
            }

    workers = min(8, max(1, len(entries)))
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        return list(pool.map(_one, entries))


def _suggest_symbol(market: str, code: str, kind: str = "") -> str:
    """Tencent search result -> the Yahoo-style ticker the rest of the plugin uses."""
    code = (code or "").strip().lower()
    if not code:
        return ""
    is_index = kind.upper() == "ZS"
    if market == "us":
        if is_index:
            # Indices are written `^IXIC` here; Tencent also uses different codes for two of them.
            return {v: k for k, v in US_INDEX_CODES.items()}.get(f"us{code.upper()}", "^" + code.upper())
        parts = code.split(".")
        if len(parts) > 1 and parts[-1] in US_EXCHANGE_SUFFIXES:
            parts = parts[:-1]
        return ".".join(parts).upper().replace(".", "-")
    if market == "hk":
        if code.isdigit():
            return f"{int(code):04d}.HK"
        return US_INDEX_CODES.get(f"^{code.upper()}", "")
    if market in ("sh", "sz") and code.isdigit():
        return f"{code}.{'SS' if market == 'sh' else 'SZ'}"
    return ""


def _tencent_search(query: str) -> list[dict[str, str]]:
    """Symbol search via Tencent's suggest box — the fallback when Yahoo search is rate-limited."""
    text = _get(
        f"{TENCENT_SUGGEST}?v=2&q={requests.utils.quote(query)}&t=all",
        {"Referer": "https://gu.qq.com/"},
        encoding="gbk",
    )
    match = re.search(r'v_hint="(.*)"', text, re.S)
    if not match:
        return []
    try:
        payload = json.loads(f'"{match.group(1)}"')
    except ValueError:
        return []
    out: list[dict[str, str]] = []
    seen: set[str] = set()
    for entry in str(payload).split("^"):
        parts = entry.split("~")
        if len(parts) < 5:
            continue
        market, code, name, _pinyin, kind = parts[0], parts[1], parts[2], parts[3], parts[4]
        sym = _suggest_symbol(market, code, str(kind))
        if not sym or sym in seen:
            continue
        seen.add(sym)
        label = "index" if str(kind).upper() == "ZS" else ("etf" if str(kind).upper() == "ETF" else "stock")
        out.append({"symbol": sym, "name": str(name)[:40] or sym, "kind": label, "exchange": market.upper()})
    return out


def search_symbols(query: str) -> list[dict[str, str]]:
    """Search stocks, ETFs, indices, and cryptocurrencies via Yahoo Finance autocomplete."""
    q = (query or "").strip()
    if not q:
        return []
    cache_key = f"search:{q.lower()}"
    cached = _cache_get(cache_key, 120.0)
    if cached is not None:
        return cached

    results: list[dict[str, str]] = []
    # Quick local crypto alias match first so typing `BTC` or `SOL` always ranks at the top.
    upper = q.upper()
    if upper in CRYPTO_ALIASES:
        results.append({
            "symbol": CRYPTO_ALIASES[upper],
            "name": upper,
            "kind": "crypto",
            "exchange": "CRYPTO",
        })

    for host in YAHOO_HOSTS:
        try:
            resp = requests.get(
                f"{host}/v1/finance/search",
                params={"q": q, "quotesCount": 8, "newsCount": 0},
                headers=HEADERS,
                timeout=TIMEOUT,
            )
            resp.raise_for_status()
            payload = resp.json()
            seen = {r["symbol"] for r in results}
            for item in payload.get("quotes") or []:
                sym = str(item.get("symbol") or "").strip()
                if not sym or sym in seen:
                    continue
                seen.add(sym)
                results.append({
                    "symbol": sym,
                    "name": str(item.get("shortname") or item.get("longname") or sym)[:40],
                    "kind": infer_kind(sym, str(item.get("quoteType") or "")),
                    "exchange": str(item.get("exchDisp") or item.get("exchange") or ""),
                })
            break
        except Exception:  # noqa: BLE001
            continue

    # Yahoo search is rate-limited along with the rest of the API: fall back to Tencent's suggest box.
    if not results:
        try:
            results = _tencent_search(q)
        except Exception:  # noqa: BLE001
            results = []

    _cache_set(cache_key, results[:10])
    return results[:10]
