[![CI](https://github.com/maksudoliymajlis-alt/tg-reposter/actions/workflows/ci.yml/badge.svg)](https://github.com/maksudoliymajlis-alt/tg-reposter/actions/workflows/ci.yml)

# tg-reposter — Zero-Dependency Telegram Channel Reposter & AI Ad Filter (Go)

Lightweight, single-binary Telegram channel reposter and multi-channel syndication daemon written in **Go**. Built for newsrooms and regional media networks that aggregate public feeds while stripping third-party promotional clutter, preserving UTF-16 Telegram message entities, and filtering covert sponsored posts.

## Key Features

- **Zero External Runtime Dependencies:** Compiles to a single static binary for `linux/amd64`, `linux/arm64`, and `darwin/arm64` (runs in <25 MB RAM on low-cost VPS or embedded ARM64 hardware).
- **UTF-16 Entity-Aware Sanitization:** Strips foreign channel signatures, `@usernames`, invite links, and multi-line social footers (Instagram / YouTube / Facebook / Web) while recalculating Telegram UTF-16 entity offsets accurately.
- **In-Bot MTProto Userbot Pairing:** Connect a reader account directly through the Telegram bot UI (`api_id` / `api_hash` + OTP/2FA) to ingest public channels where the bot is not an administrator.
- **Multi-Admin RBAC:** The first user running `/start` becomes the primary owner and can grant/revoke administrator access inside the bot menu.
- **Hybrid 2-Tier Ad Filtering & Multilingual News Rewrite:**
  1. Deterministic local heuristic scorer (stop-phrases, inline URL buttons, contact handles, `.gov` / emergency announcement allowlist).
  2. Optional free-tier **Google Gemini API** cascade with automatic model fallback and single-pass fact-preserving news rewrite (supports Uzbek Latin, Uzbek Cyrillic, and Russian).
- **Zero-Disk Media Group Forwarding:** Buffers and forwards Telegram albums (`media_group_id`) and syncs `edited_channel_post` updates in memory.

## Quick Start

```bash
cp .env.example .env
# Edit .env and set BOT_TOKEN=<your_botfather_token>

go test ./...
./run.sh -check
./run.sh
```

Open your bot in Telegram and send `/start` to initialize the owner account and configure source → target channel bindings.

## Cross-Compilation & Systemd Deployment

```bash
./build-linux.sh
sudo mkdir -p /opt/tg-reposter/data
sudo cp build/tg-reposter-linux-amd64 /opt/tg-reposter/tg-reposter
sudo cp .env.example /opt/tg-reposter/.env
sudo chmod 600 /opt/tg-reposter/.env
sudo cp deploy/tg-reposter.service /etc/systemd/system/tg-reposter.service
sudo systemctl daemon-reload && sudo systemctl enable --now tg-reposter
```

## License

MIT
