# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.3.1] - 2026-12-11

### Added
- Randomized per-request jitter (`2.5s`–`6.5s`) and periodic longer pauses (`10s`–`18s` every 15 live calls) before uncached Walmart requests to break metronomic bot-timing signatures.

## [0.3.0] - 2026-12-11

### Added
- Persistent local on-disk cache (`$WALMART_SESSION_DIR/cache/<account>/`) for `get_order` and `get_order_ledger` responses (immutable for settled orders >7 days old, 1-hour TTL for recent orders, optional `refresh: true` bypass).
- Defensive bot-mitigation tuning: 4s order pacing / 12s ledger pacing, and explicit MCP tool guidance to pass `is_in_store` + `group_id` from `list_orders` to halve requests to Walmart.

## [0.2.1] - 2026-12-11

### Added
- Support verifying `/session` and `/session/status` Bearer tokens directly against a bcrypt `PASSWORD_HASH` (sharing `mcp-auth-proxy`'s `auth.env` so only one secret is needed).

## [0.2.0] - 2026-12-11

### Added
- Optional `POST /session` and `GET /session/status` HTTP endpoints gated by `WALMART_SESSION_UPLOAD_TOKEN` / `WALMART_SESSION_UPLOAD_TOKEN_FILE` for browser-extension session refresh.
- Structured cookie snapshot persistence (`SaveFromCookies` / `SaveAndVerifyFromCookies`) with `0600` atomic writes.
- Actionable HTTP `412` (PerimeterX `PXu6b0qd2S` / `/blocked`) error guidance for MCP clients.

## [0.1.0] - 2026-12-11

### Added
- MCP server (`stdio` and stateless `streamable-http` with `GET /health`) exposing `list_orders`, `search_orders`, `get_order`, `get_order_ledger`, and `login_status`.
- CLI commands: `set-session`, `status`, `orders`, `order`, `ledger`, `mcp`, `version`.
- Multi-account cookie discovery (`cookies-<account>.json`) with mtime-based hot-reloading and per-manager call serialization.
- Hardened multi-stage `Dockerfile` and GitHub Actions workflow publishing SemVer-tagged images to `ghcr.io/jasonwaters/walmart-mcp`.
