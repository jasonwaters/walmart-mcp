# walmart-mcp

An [MCP](https://modelcontextprotocol.io) server and CLI for reading your own Walmart.com order history, item details, delivery tips, and payment ledgers, built on [`eshaffer321/walmart-client-go`](https://github.com/eshaffer321/walmart-client-go).

Designed to run in Docker over Streamable HTTP behind an OAuth proxy (such as `sigbit/mcp-auth-proxy`), with multi-account support and zero-downtime cookie hot-reloading.

## MCP Tools

All tools are read-only and accept an optional `account` parameter (defaulting to the first discovered saved account):

| Tool | Description |
|---|---|
| `list_orders` | Lists recent Walmart orders (in-store, delivery, pickup) with optional `order_type`, `since`/`until`, `limit`, and `max_pages`. |
| `search_orders` | Searches order history for orders containing a specific item or keyword. |
| `get_order` | Fetches full order details: items, prices, tax, driver tip, total with tip, refunded items, store, and payment methods. |
| `get_order_ledger` | Fetches finalized payment charges (split credit card charges, charge dates, card last 4 digits, tip charges, Walmart Cash) for bank reconciliation. |
| `login_status` | Local-only inspection of saved Walmart accounts, cookie counts, and session age (never contacts Walmart). |

## Session Setup & Refresh

Walmart does not provide an OAuth refresh-token API for consumer order history; sessions are captured from a signed-in browser request:

1. Sign into `https://www.walmart.com` in Chrome and open `https://www.walmart.com/orders`.
2. Click **View details** on any order.
3. Open DevTools → **Network**, reload the page, and filter by `getOrder`.
4. Right-click the `getOrder` request → **Copy** → **Copy as cURL**.
5. Pipe it into `walmart-mcp` (verified against Walmart before saving, with `0600` permissions; hot-reloaded automatically without restarting the container):

```sh
# Local
pbpaste | walmart-mcp -account jason set-session

# Running in Docker
pbpaste | docker exec -i walmart-mcp walmart-mcp -account jason set-session
```

## Running Locally

```sh
# stdio (e.g., Claude Desktop / local MCP clients)
walmart-mcp mcp

# Streamable HTTP (with GET /health and /mcp)
walmart-mcp mcp -transport streamable-http -host 0.0.0.0 -port 8000
```

## Docker

Prebuilt images are published to GitHub Container Registry using [Semantic Versioning](https://semver.org/):

- `ghcr.io/jasonwaters/walmart-mcp:<X.Y.Z>` — pinned release (e.g. `0.1.0`)
- `ghcr.io/jasonwaters/walmart-mcp:<X.Y>` — latest patch within a minor release
- `ghcr.io/jasonwaters/walmart-mcp:latest` — latest stable release
- `ghcr.io/jasonwaters/walmart-mcp:edge` — latest `main` branch build

```sh
docker run --rm -p 8000:8000 \
  -v /path/to/config:/home/app/.config/walmart-mcp \
  ghcr.io/jasonwaters/walmart-mcp:0.1.0
```

Environment variables:

- `WALMART_SESSION_DIR`: Directory storing `cookies-<account>.json` files (default in container: `/home/app/.config/walmart-mcp`).
- `WALMART_SESSION`: Optional single cookie file override.

## Releasing

Tagging `vX.Y.Z` runs tests, publishes the versioned Docker tags (`X.Y.Z`, `X.Y`, `X`, `latest`) to GHCR with `main.version` embedded in the binary, and creates a GitHub Release:

```sh
git tag -a v0.1.0 -m "v0.1.0"
git push origin v0.1.0
```
