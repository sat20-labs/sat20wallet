#!/usr/bin/env bash
# Linux 103 PWA acceptance through the existing launcher and owner.
set -euo pipefail
if [[ ${1-} == --help ]]; then
  printf '%s\n' 'Usage: test-pwa-all.sh [--plan]' \
    'Run the full PWA acceptance suite on 103; --plan only prints its plan.'
  exit 0
fi
if [[ ${NODE_OPTIONS+x} ]]; then
  printf '%s\n' 'Unset NODE_OPTIONS before launching the PWA runner.' >&2
  exit 2
fi
here=$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
cd -- "$here/../../.."
runner=pwa/scripts/verify/workspace-pwa-all.mjs
config_dir="$here/configs/.local"
plan=false
default_in=true
default_out=true
for token in "$@"; do
  case "$token" in
    --plan) plan=true ;;
    --official-in-config) default_in=false ;;
    --official-out-config) default_out=false ;;
  esac
done
if $default_in && [[ -e "$config_dir/rgb-in.json" || -L "$config_dir/rgb-in.json" ]]; then
  set -- "$@" --official-in-config "$config_dir/rgb-in.json"
fi
if $default_out && [[ -e "$config_dir/rgb-out.json" || -L "$config_dir/rgb-out.json" ]]; then
  set -- "$@" --official-out-config "$config_dir/rgb-out.json"
fi
if $plan; then
  exec node "$runner" "$@"
fi
# Refuse an invalid or unavailable group before invoking the launcher.
if preview=$(node "$runner" --plan "$@"); then
  :
else
  status=$?
  [[ -z "$preview" ]] || printf '%s\n' "$preview"
  exit "$status"
fi
if [[ $(uname -s) != Linux || $(pwd -P) != /data1/github/sat20wallet ]]; then
  printf '%s\n' 'PWA acceptance runs only in the original 103 checkout. Use --plan to inspect, or the macOS entry point for supported Mac groups.' >&2
  exit 2
fi
launcher=/data1/dev-tmp/sat20-tests/run
shim=pwa/scripts/verify/workspace-pwa-linux.mjs
if [[ ! -x "$launcher" || ! -f "$shim" || -L "$shim" ]]; then
  printf '%s\n' 'The existing 103 launcher and workspace-pwa-linux.mjs entry point must be installed before PWA acceptance.' >&2
  exit 2
fi
exec "$launcher" node "$shim" "$@"
