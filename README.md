<!-- This plugin lives in its own repository: inkandcoin/ihub-plugin-markets -->
> **Its own repository.** Code, issues and releases live in `inkandcoin/ihub-plugin-markets`; `registry.json` in `inkandcoin/ihub-plugins` only carries
> the marketplace entry.

# Markets (`markets`)

A live stock & cryptocurrency terminal plugin for [ihub](https://github.com/inkandcoin/ihub) — zero API keys required.

## Features

- **Stocks & Crypto**: Supports US stocks (`NVDA`, `AAPL`), Hong Kong (`0700.HK`), China A-shares (`600519.SS`), indices (`^IXIC`, `^GSPC`), ETFs (`SPY`, `QQQ`), and crypto (`BTC`, `ETH`, `SOL` — auto-normalized to `-USD`).
- **Never a dead cell**: Yahoo Finance answers first; when it refuses (it rate-limits by IP with `429`, which is what a blocked or shared network looks like), the same quote, chart and search come from key-less Chinese sources instead, and the plugin says which one answered instead of showing an empty price.
- **Interactive Terminal Panel**:
  - Live scrolling Bloomberg-style ticker tape
  - Split-pane watchlist with inline SVG sparklines & category filters (`All` / `Stocks` / `Crypto`)
  - High-DPI interactive Canvas chart with **Area** & **Candlestick (K-Line)** modes, **MA5 / MA20** overlays, volume histogram, and smooth crosshair scrubbing
  - Visual Day Range & 52-Week Range progress bars
  - Instant symbol search (`⌘K` / `/`) and one-click `红涨绿跌` / `绿涨红跌` color convention toggle
  - Auto-syncs with ihub's UI language (`zh-CN` / `en`) and Dark / Light system theme
- **Wall Tiles**: Emits one live wall card per watchlist symbol, each linking into the panel.
- **CLI & MCP**: `ihub markets quote NVDA`, `ihub markets list`, `ihub markets add`, `ihub markets remove`, plus `markets_quote` and `markets_watchlist` MCP tools. In the launcher, `markets NVDA` is enough (the `quote` subcommand is implicit).

## Quick Start

```bash
ihub plugin install markets
ihub plugin install inkandcoin/ihub-plugin-markets   # straight from the repository
ihub plugin install ~/Projects/ihub-plugin-markets --id markets   # from a local checkout
ihub markets list
ihub markets quote NVDA
ihub markets add 0700.HK Tencent
```

## Data sources (no API key)

Every source below is key-less and used only when the one before it cannot answer:

| Order | Source | Serves |
| --- | --- | --- |
| 1 | Yahoo Finance (`query1`/`query2`) | quotes + candles + search, all markets; English company names |
| 2 | Tencent (`qt.gtimg.cn`, `web.ifzq.gtimg.cn`) | quotes for US/HK/CN + indices, intraday minutes and daily K for HK/CN, symbol search |
| 3 | Sina (`US_MinKService`) | US stocks/ETFs: 5-minute bars and daily K |
| 4 | Nasdaq (`api.nasdaq.com`) | intraday line for `^IXIC`/`^NDX` and a US last resort |
| — | Binance (`api.binance.com`) | crypto (`BTC` → `BTC-USD` aliases, USDT pairs) |

Yahoo throttles by IP and then answers `429 Too Many Requests` to everything — on such a network the
plugin switches to the sources below it for 60 s at a time and keeps working: US/HK/CN quotes and
charts still render, names come back in Chinese from Tencent, and `^GSPC`/`^DJI` get a quote without
a chart (no source above carries their history). A symbol no source knows still fails loudly — a wall
cell shows the error and its hint, the CLI prints `(unavailable)`.

Quotes are cached for 15 s (`1d`) / 60 s (longer ranges); the panel refreshes on its own timer.
