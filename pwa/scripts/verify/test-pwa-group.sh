#!/usr/bin/env bash
# Select an exact policy group without bypassing the acceptance runner.
set -euo pipefail
if [[ ${1-} == --help || $# -eq 0 ]]; then
  printf '%s\n' 'Usage: test-pwa-group.sh GROUP [--plan]' \
    'Find exact group IDs with test-pwa-all.sh --plan.' \
    'Entries with fallback require their original group. Diagnostics use the separate selector shown in the plan.'
  [[ $# -gt 0 ]] || exit 2
  exit 0
fi
group=$1
shift
here=$(CDPATH= cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)
exec "$here/test-pwa-all.sh" "$@" --group "$group"
