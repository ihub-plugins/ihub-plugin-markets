# Markets plugin for ihub (Go)

Standalone pure-Go external plugin for ihub: live stock, index and crypto quotes, interactive K-line
and intraday charts, watchlist search, and per-symbol wall cards — key-less.

独立的纯 Go 外部插件（不内嵌在宿主二进制里），按标准插件协议与 ihub 通信。

## Data sources / 行情源

Multi-source fallback chain with zero API keys:
- **Yahoo Finance** (`v8/finance/chart` + `v1/finance/search`) primary quotes & history; automatic cooldown on HTTP 429.
- **Binance** (`api/v3`) for crypto pairs (`BTC-USD` → `BTCUSDT`).
- **Tencent** (`qt.gtimg.cn` / `ifzq.gtimg.cn` with GBK decoding) for US / HK / CN quotes & candles.
- **Sina** and **Nasdaq** history fallbacks for US equities & indices.

## Build, test, install

```bash
make test       # offline unit tests using local httptest servers (no external network calls)
make build      # bundle in dist/markets/ (binary + manifest.json + panel/)
make install    # installs into ~/.ihub/plugins/markets via ihub plugin install
```

## Endpoints

- `GET /api/markets/config` / `POST /api/markets/config` — watchlist, color scheme (`us`/`cn`), refresh interval
- `GET /api/markets/quotes?symbols=` — batch quotes + 48-point sparklines
- `GET /api/markets/chart?symbol=&range=` — quote + candles (`1d`, `5d`, `1mo`, `3mo`, `6mo`, `1y`)
- `GET /api/markets/search?q=` — symbol autocomplete (Yahoo + Tencent fallback + local crypto aliases)

Wall tiles: one `markets.<slug>` card per watchlist symbol, served via `GET /tile/cells`.
Config file: `~/.ihub/markets.json` (unchanged from the legacy plugin).

## License

MIT (Ink & Coin Studio).
