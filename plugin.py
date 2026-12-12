"""Markets adapter (third-party plugin): live stocks & crypto quotes, wall tiles, CLI, MCP, panel.

Declares all three ihub faces plus dynamic per-symbol dashboard wall tiles:

* ``faces.routes`` — ``/api/markets/config``, ``/api/markets/quotes``, ``/api/markets/chart``,
  ``/api/markets/search``
* ``faces.mcp``    — ``markets_quote``, ``markets_watchlist``
* ``faces.cli``    — ``ihub markets quote | list | add | remove``
* ``presentation.tiles`` via ``TOOL_META["tiles"]`` — one wall cell per watchlist symbol
"""

from __future__ import annotations

import json
import pathlib
import sys
from typing import Any

from ihub.plugin_api import ToolError, clip, err, ok, translator

_HERE = str(pathlib.Path(__file__).resolve().parent)
if _HERE not in sys.path:
    sys.path.insert(0, _HERE)

import markets_impl as M  # noqa: E402

t = translator("markets")


# ---------------------------------------------------------------- declarations


def _status() -> str:
    cfg = M.load_config()
    if not cfg["symbols"]:
        return t("status.none")
    return t("status.ready", count=len(cfg["symbols"]))


def _tiles() -> list[dict[str, Any]]:
    """One wall tile per watchlist symbol."""
    cfg = M.load_config()
    tiles: list[dict[str, Any]] = []
    for i, item in enumerate(cfg["symbols"]):
        sym = item["symbol"]
        sid = M.slug(sym)
        tiles.append({
            "id": f"markets.{sid}",
            "zone": "status",
            "order": 70 + i,
            "title": sym[:16],
            "source": f"markets:{sid}",
            "stale_after": 900,
            "refresh": 120,
            "href": f"/?tool=markets&symbol={sym}",
            "group": "markets",
            "critical": False,
            "enabled": True,
            "params": {"symbol": sym},
            "fetch": _fetch_tiles,
            "span": "sm",
            "page": 1,
        })
    return tiles


TOOL_META = {"ready": lambda: True, "status": _status, "tiles": _tiles}


# ---------------------------------------------------------------- wall cells


def _fetch_tiles(specs: list[dict[str, Any]]) -> dict[str, dict[str, Any]]:
    """Fetch every requested watchlist tile in parallel; isolate single-symbol errors."""
    entries = [
        {"symbol": str((s.get("params") or {}).get("symbol") or ""), "name": s.get("title") or ""}
        for s in specs
    ]
    quotes = M.fetch_quotes_batch(entries)
    out: dict[str, dict[str, Any]] = {}
    for spec, q in zip(specs, quotes):
        cid = spec["id"]
        if not q.get("ok"):
            out[cid] = err(t("err.fetch", symbol=q.get("symbol") or cid), t("err.fetch_hint"))
            continue
        currency = str(q.get("currency") or "USD")
        price_str = M.format_price(q.get("price"), currency)
        pct = q.get("change_pct")
        pct_str = M.format_pct(pct)
        arrow = "▲" if (pct or 0) > 0 else ("▼" if (pct or 0) < 0 else "•")
        summary = t("cell.summary", price=price_str, arrow=arrow, pct=pct_str)
        detail: list[dict[str, str]] = []
        if q.get("high") is not None and q.get("low") is not None:
            detail.append({
                "text": t(
                    "cell.detail.range",
                    hi=M.format_price(q.get("high"), currency),
                    lo=M.format_price(q.get("low"), currency),
                ),
            })
        if q.get("high_52w") is not None and q.get("low_52w") is not None:
            detail.append({
                "text": t(
                    "cell.detail.w52",
                    hi=M.format_price(q.get("high_52w"), currency),
                    lo=M.format_price(q.get("low_52w"), currency),
                ),
            })
        # No `updated_at`: the host reads a missing one as "just read". The quote clock is the last
        # *trade* (hours old whenever the exchange is closed), so passing it would mark every closed
        # market's card "stale" even though the price is exactly right.
        out[cid] = ok(clip(summary, 80), detail=detail)
    return out


# ---------------------------------------------------------------- HTTP routes


def _config_get() -> dict[str, Any]:
    cfg = M.load_config()
    return {"ok": True, "config": cfg, "path": str(M.config_path())}


def _config_save(payload: Any = None) -> dict[str, Any]:
    if hasattr(payload, "model_dump"):
        data = payload.model_dump()
    elif isinstance(payload, dict):
        data = payload
    else:
        data = {}
    cfg = M.load_config()
    scheme = data.get("color_scheme")
    if scheme in ("us", "cn"):
        cfg["color_scheme"] = scheme
    if data.get("refresh_sec") is not None:
        try:
            cfg["refresh_sec"] = max(0, min(300, int(data["refresh_sec"])))
        except (TypeError, ValueError):
            raise ToolError(t("err.config"), hint=t("err.config_hint"))
    raw_symbols = data.get("symbols")
    if isinstance(raw_symbols, str):
        try:
            raw_symbols = json.loads(raw_symbols)
        except ValueError:
            raise ToolError(t("err.config"), hint=t("err.config_hint"))
    if isinstance(raw_symbols, list):
        cleaned: list[dict[str, str]] = []
        seen: set[str] = set()
        for item in raw_symbols:
            entry = M._sanitize_entry(item)
            if entry and entry["symbol"] not in seen:
                seen.add(entry["symbol"])
                cleaned.append(entry)
        cfg["symbols"] = cleaned
    M.save_config(cfg)
    return {"ok": True, "config": M.load_config(), "path": str(M.config_path())}


def _quotes_get(symbols: str = "") -> dict[str, Any]:
    cfg = M.load_config()
    if symbols.strip():
        entries = [
            {"symbol": M.normalize_symbol(s), "name": M.normalize_symbol(s), "kind": M.infer_kind(M.normalize_symbol(s))}
            for s in symbols.split(",")
            if s.strip()
        ]
    else:
        entries = cfg["symbols"]
    items = M.fetch_quotes_batch(entries)
    return {
        "ok": True,
        "color_scheme": cfg["color_scheme"],
        "refresh_sec": cfg["refresh_sec"],
        "items": items,
    }


def _chart_get(symbol: str = "", range: str = "1d") -> dict[str, Any]:
    sym = M.normalize_symbol(symbol)
    if not sym:
        cfg = M.load_config()
        if not cfg["symbols"]:
            raise ToolError(t("status.none"), hint=t("err.config_hint"))
        sym = cfg["symbols"][0]["symbol"]
    try:
        data = M.fetch_chart(sym, range or "1d", include_candles=True)
    except Exception:
        raise ToolError(t("err.fetch", symbol=sym), hint=t("err.fetch_hint"))
    return {"ok": True, **data}


def _search_get(q: str = "") -> dict[str, Any]:
    if not q.strip():
        return {"ok": True, "items": []}
    return {"ok": True, "items": M.search_symbols(q)}


# ---------------------------------------------------------------- MCP tools


def _mcp_quote(symbol: str, range: str = "1d") -> dict[str, Any]:
    data = _chart_get(symbol=symbol, range=range)
    data.pop("candles", None)
    return data


def _mcp_watchlist() -> dict[str, Any]:
    return _quotes_get()


# ---------------------------------------------------------------- CLI


def _cli_quote(symbol: str = "", range: str = "1d", json_out: bool = False) -> Any:
    data = _chart_get(symbol=symbol, range=range)
    if json_out:
        return data
    currency = str(data.get("currency") or "USD")
    pct = data.get("change_pct")
    arrow = "▲" if (pct or 0) > 0 else ("▼" if (pct or 0) < 0 else "•")
    print(t(
        "cli.quote_line",
        symbol=data["symbol"],
        name=data["name"],
        price=M.format_price(data.get("price"), currency),
        arrow=arrow,
        pct=M.format_pct(pct),
        hi=M.format_price(data.get("high"), currency),
        lo=M.format_price(data.get("low"), currency),
    ))
    return 0


def _cli_list(json_out: bool = False) -> Any:
    res = _quotes_get()
    if json_out:
        return res
    if not res["items"]:
        print(t("status.none"))
        return 0
    for q in res["items"]:
        if not q.get("ok"):
            print(t("cli.list_err", symbol=q["symbol"]))
            continue
        currency = str(q.get("currency") or "USD")
        pct = q.get("change_pct")
        arrow = "▲" if (pct or 0) > 0 else ("▼" if (pct or 0) < 0 else "•")
        print(t(
            "cli.list_line",
            symbol=q["symbol"].ljust(10),
            price=M.format_price(q.get("price"), currency).rjust(12),
            arrow=arrow,
            pct=M.format_pct(pct).rjust(8),
            name=str(q.get("display_name") or q.get("name") or ""),
        ))
    return 0


def _cli_add(symbol: str = "", name: str = "") -> int:
    sym = M.normalize_symbol(symbol)
    if not sym:
        raise ToolError(t("err.config"), hint=t("err.add_usage"))
    cfg = M.load_config()
    entry = {"symbol": sym, "name": (name or sym)[:40], "kind": M.infer_kind(sym)}
    cfg["symbols"] = [x for x in cfg["symbols"] if x["symbol"] != sym] + [entry]
    M.save_config(cfg)
    print(t("cli.added", symbol=sym, name=entry["name"]))
    return 0


def _cli_remove(symbol: str = "") -> int:
    sym = M.normalize_symbol(symbol)
    cfg = M.load_config()
    keep = [x for x in cfg["symbols"] if x["symbol"] != sym and x["symbol"].upper() != symbol.strip().upper()]
    if len(keep) == len(cfg["symbols"]):
        raise ToolError(t("err.unknown_symbol", symbol=symbol), hint=t("err.unknown_symbol_hint"))
    cfg["symbols"] = keep
    M.save_config(cfg)
    print(t("cli.removed", symbol=sym))
    return 0
