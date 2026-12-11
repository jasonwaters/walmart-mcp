# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.1.0] - 2026-12-11

### Added
- MCP server (`stdio` and stateless `streamable-http` with `GET /health`) exposing `list_orders`, `search_orders`, `get_order`, `get_order_ledger`, and `login_status`.
- CLI commands: `set-session`, `status`, `orders`, `order`, `ledger`, `mcp`, `version`.
- Multi-account cookie discovery (`cookies-<account>.json`) with mtime-based hot-reloading and per-manager call serialization.
- Hardened multi-stage `Dockerfile` and GitHub Actions workflow publishing SemVer-tagged images to `ghcr.io/jasonwaters/walmart-mcp`.
