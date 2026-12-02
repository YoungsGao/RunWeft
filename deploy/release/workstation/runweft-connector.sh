#!/usr/bin/env sh
set -eu

folder=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
project=$folder/connector
config=${RUNWEFT_CONNECTOR_CONFIG:-"$HOME/.agents-anywhere/runweft.json"}
if ! command -v uv >/dev/null 2>&1; then
  echo "Install uv from https://docs.astral.sh/uv/getting-started/installation/ first." >&2
  exit 1
fi

case "${1-}" in
  install)
    exec uv sync --project "$project" --locked --no-dev --python 3.13
    ;;
  pair)
    if [ "$#" -ne 2 ]; then
      echo "Usage: sh runweft-connector.sh pair https://your-domain" >&2
      exit 2
    fi
    if [ -e "$config" ]; then
      echo "This config is already paired. Run start, or set RUNWEFT_CONNECTOR_CONFIG to pair another file." >&2
      exit 1
    fi
    exec uv run --project "$project" --no-sync anywhere-cli pair "$2" --config "$config" --no-start
    ;;
  start)
    if [ ! -f "$config" ]; then
      echo "Pair the device first." >&2
      exit 1
    fi
    exec uv run --project "$project" --no-sync anywhere-cli start --config "$config"
    ;;
  *)
    echo "Usage: sh runweft-connector.sh {install|pair https://your-domain|start}" >&2
    exit 2
    ;;
esac
