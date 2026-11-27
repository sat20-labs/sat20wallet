#!/bin/sh
set -eu
trap 'code=$?; printf "\nXAP_STANDALONE_CHECK_EXIT=%s\n" "$code"' EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export XAP_QUERY_PARAMETERS="$WORK/xap-indexer/data/scenario-v1"
export XAP_G19_PARAMETERS="$WORK/xaplib/data/g19-personal-v1"
unset XAP_SDK_G19_ETHEREUM XAP_SDK_G19_BTC_SN XAP_SDK_BTC_SN XAP_SDK_G19 XAP_QUERY_RUN_DIR XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_G19_SETUP XAP_G19_PROFILE_MATRIX
cd "$SDK"
gofmt -w wallet/xap/index_standalone_recovery_test.go
printf '\n=== Cold recovery without account-management or DKVS ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=10m -run '^TestXAPStandaloneIndexRecoveryAndRespend$' -v ./wallet/xap
printf '\n=== Production dependency boundary ===\n'
DEPS="$(go list -mod=readonly -deps ./wallet/xap)"
if printf '%s\n' "$DEPS" | grep -E '^github\.com/sat20-labs/(xap-indexer(/|$)|xap-sdk(/|$)|sat20wallet/sdk/(account(/|$)|wallet$|wallet/dkvs(/|$)))'; then
 echo 'Forbidden XAP production dependency' >&2; exit 1
fi
printf '\n=== Browser-target XAP package compilation ===\n'
GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -mod=readonly ./wallet/xap
printf '\n=== Migrated XAP package vet ===\n'
go vet -mod=readonly ./wallet/xap
printf '\nXAP standalone recovery and package boundaries: PASS. No PWA UI or mnemonic-derivation claim.\n'
