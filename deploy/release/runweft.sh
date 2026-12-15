#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")"

if [[ ! -f .env ]]; then
  echo "Run bash install.sh <public-hostname|--local> first." >&2
  exit 1
fi
flags=(--project-name runweft --env-file .env -f compose.yaml -f compose.release.yaml)
if grep -qE '^AA_DOMAIN=.+$' .env; then
  flags+=(-f compose.https.yaml)
fi
if [[ "${RUNWEFT_REDIS:-0}" == 1 ]]; then
  flags+=(-f compose.redis.yaml)
fi
if [[ "${RUNWEFT_RABBITMQ:-0}" == 1 ]]; then
  flags+=(-f compose.mq.yaml)
fi
exec docker compose "${flags[@]}" "$@"
