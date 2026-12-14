#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")"

if [ ! -f .env ]; then
  echo "Ошибка: файл .env не найден. Скопируйте .env.example в .env и впишите BOT_TOKEN."
  exit 1
fi

if [ ! -x ./tg-reposter ]; then
  if command -v go >/dev/null 2>&1; then
    echo "Собираю tg-reposter..."
    GOMAXPROCS="${GOMAXPROCS:-2}" GOMEMLIMIT="${GOMEMLIMIT:-2200MiB}" go build -p 1 -trimpath -ldflags="-s -w" -o ./tg-reposter ./cmd/tg-reposter
  else
    echo "Ошибка: файл ./tg-reposter не найден, а Go не установлен."
    exit 1
  fi
fi

exec ./tg-reposter "$@"
