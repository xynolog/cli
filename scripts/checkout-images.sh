#!/usr/bin/env bash
# checkout-images.sh <destination> — check xynolog/images out at <destination>, at the commit
# upstream.lock.json locks. The tests hold the launcher to those images' Dockerfiles, scripts and
# workflows, read there.
set -euo pipefail

[[ $# -eq 1 ]] || { echo "Usage: $0 <destination>" >&2; exit 2; }
ROOT="$(cd "$(dirname "$0")/.." && pwd -P)"
commit="$(python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))["images"]["commit"])' "$ROOT/upstream.lock.json")"
exec bash "$ROOT/build-tools/checkout-commit.sh" xynolog/images "$commit" "$1"
