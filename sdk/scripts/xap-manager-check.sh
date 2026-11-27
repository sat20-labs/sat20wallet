#!/bin/sh
set -eu
trap 'code=$?; printf "\nXAP_MANAGER_CHECK_EXIT=%s\n" "$code"' EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export XAP_QUERY_PARAMETERS="$WORK/xap-indexer/data/scenario-v1"
export XAP_G19_PARAMETERS="$WORK/xaplib/data/g19-personal-v1"
unset XAP_SCENARIO_DIR XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_BITCOIND XAP_QUERY_RUN_DIR XAP_SDK_CONTINUOUS_MANAGER XAP_ASSET_RESTORE_PHASE XAP_ASSET_RESTORE_DIR
cd "$SDK"
printf '\n=== Continuous manager and Ethereum carrier: real proofs, controlled histories, race ===\n'
go test -mod=readonly -tags badger -race -count=1 -timeout=8m -run '^(TestXAPManager|TestEthereumCarrier)' -v ./wallet/xap
printf '\n=== Ethereum local address/signing boundaries, race ===\n'
go test -mod=readonly -count=1 -race -timeout=5m -run '^TestEthereumWallet' -v ./wallet
printf '\n=== Concentrated node sources, raw modules, manager, command and readers ===\n'
cd "$WORK/xap-indexer"
go test -mod=readonly -tags badger -race -count=1 -timeout=5m . ./indexer/... ./chainreader ./api ./cmd/...
printf '\n=== Effective ledger restoration, real child processes and corruption rejection ===\n'
go test -mod=readonly -tags badger -race -count=1 -timeout=10m -run '^TestEffectiveLedger' -v ./state
go vet -mod=readonly -tags badger ./...
cd "$SDK"
go vet -mod=readonly ./common ./wallet/xap
printf '\nManager, node sources, command, effective ledger and Ethereum signer scoped regression PASS. Full wallet, live process acceptance and production consensus are separate gates.\n'
