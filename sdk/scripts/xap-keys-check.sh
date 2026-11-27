#!/bin/sh
set -eu
trap 'code=$?; printf "\nXAP_KEYS_CHECK_EXIT=%s\n" "$code"' EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export XAP_QUERY_PARAMETERS="$WORK/xap-indexer/data/scenario-v1"
export XAP_G19_PARAMETERS="$WORK/xaplib/data/g19-personal-v1"
unset XAP_SCENARIO_DIR XAP_QUERY_RUN_DIR XAP_BITCOIND XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_SDK_CONTINUOUS_MANAGER XAP_SDK_G19_ETHEREUM XAP_G19_SETUP XAP_G19_PROFILE_MATRIX
cd "$SDK"
printf '\n=== ETH BIP44/60 and XAP hardened HD branch, isolation and concurrency ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=5m -run '^(TestEthereumWallet|TestXAPWallet)' -v ./wallet
printf '\n=== XAP deterministic roles and mnemonic-only private recovery/respend ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=10m -run '^(TestXAPPersonalKeys|TestXAPHDRecovery|TestEthereumCarrier)' -v ./wallet/xap
go vet -mod=readonly ./common ./wallet/xap
printf '\n=== XAP production dependency boundary ===\n'
DEPS="$(go list -mod=readonly -deps ./wallet/xap)"
if printf '%s\n' "$DEPS" | grep -E '^github\.com/sat20-labs/(xap-indexer(/|$)|xap-sdk(/|$)|sat20wallet/sdk/(account(/|$)|wallet$|wallet/dkvs(/|$)))'; then
 echo 'Forbidden XAP production dependency' >&2; exit 1
fi
printf '\n=== Root executable and primary-command tests ===\n'
cd "$WORK/xap-indexer"
go test -mod=readonly -tags badger -count=1 -race -timeout=3m .
go vet -mod=readonly -tags badger ./...
make
./xap-indexer -h
printf '\n=== Browser-target key code and complete wallet build ===\n'
cd "$SDK"
GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -mod=readonly ./wallet/xap
OUT="$(mktemp -d /tmp/xap-hd-wallet.XXXXXX)"
GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -mod=readonly -ldflags='-s -w' -o "$OUT/sat20wallet.wasm" ./wasm
wc -c "$OUT/sat20wallet.wasm"
printf '\nRoot command, ETH BIP44/60, XAP private key recovery and WASM build PASS. Component asset tests use controlled host histories; real-node and browser runtime results are separate.\n'
