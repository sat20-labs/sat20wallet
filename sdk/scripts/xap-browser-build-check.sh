#!/bin/sh
set -eu
trap 'code=$?; printf "\nXAP_BROWSER_BUILD_CHECK_EXIT=%s\n" "$code"' EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WALLET="$(CDPATH= cd -- "$SDK/.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
cd "$SDK"
printf '\n=== Development WASM output isolation (dry run only) ===\n'
PLAN="$(make -n -C "$SDK/wasm")"
printf '%s\n' "$PLAN"
if printf '%s\n' "$PLAN" | grep -E '(~/github/sat20wallet/|/Users/yingfeng/github/sat20wallet/)'; then
 echo 'Build would overwrite the original wallet' >&2; exit 1
fi
printf '%s\n' "$PLAN" | grep -F "$WALLET/pwa/public/wasm/sat20wallet.wasm" >/dev/null
printf '%s\n' "$PLAN" | grep -F "$WALLET/client/public/wasm/sat20wallet.wasm" >/dev/null
printf '\n=== Standalone XAP production dependency boundary ===\n'
DEPS="$(go list -mod=readonly -deps ./wallet/xap)"
if printf '%s\n' "$DEPS" | grep -E '^github\.com/sat20-labs/(xap-indexer(/|$)|xap-sdk(/|$)|sat20wallet/sdk/(account(/|$)|wallet$|wallet/dkvs(/|$)))'; then
 echo 'Forbidden XAP production dependency' >&2; exit 1
fi
printf '\n=== Browser-target XAP package compilation ===\n'
GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -mod=readonly ./wallet/xap
RUN="$(mktemp -d /tmp/xap-wallet-wasm.XXXXXX)"
printf 'Owned WASM build directory: %s\n' "$RUN"
printf '\n=== Complete wallet WASM build with migrated module dependencies ===\n'
GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -mod=readonly -o "$RUN/sat20wallet.wasm" -ldflags='-s -w' ./wasm
wc -c "$RUN/sat20wallet.wasm"
printf '\n=== Development PWA type check ===\n'
cd "$WALLET/pwa"
npm run compile
printf '\nMigration browser build/type checks PASS. This does not claim XAP WASM exports, PWA UI integration or browser proof runtime acceptance. No original wallet artifact is overwritten.\n'
