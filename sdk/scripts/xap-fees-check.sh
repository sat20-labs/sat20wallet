#!/bin/sh
set -eu
trap 'code=$?; printf "\nXAP_FEES_CHECK_EXIT=%s\n" "$code"' EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export XAP_QUERY_PARAMETERS="$WORK/xap-indexer/data/scenario-v1"
export XAP_G19_PARAMETERS="$WORK/xaplib/data/g19-personal-v1"
unset XAP_QUERY_RUN_DIR XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_SDK_CONTINUOUS_MANAGER XAP_BITCOIND XAP_SCENARIO_DIR
cd "$SDK"
printf '\n=== Read-only host fees: actual ledger/HTTP/SDK and forged replies ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=5m -run '^TestHostFee' -v ./wallet/xap
go vet -mod=readonly ./wallet/xap
cd "$WORK/xap-indexer"
printf '\n=== Configured sources, nullable observations, root handler and evidence readers ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=5m . ./api ./indexer/... ./chainreader
go vet -mod=readonly -tags badger ./...
cd "$WORK/xaplib"
go test -mod=readonly -count=1 -race -timeout=2m ./indexapi
printf '\nRead-only host fee facts scoped acceptance PASS. This does not implement publication, automatic coin selection or a persistent nonce allocator.\n'
