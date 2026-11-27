#!/bin/sh
set -eu
trap 'code=$?; printf "\nXAP_MIGRATION_CHECK_EXIT=%s\n" "$code"' EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export XAP_QUERY_PARAMETERS="$WORK/xap-indexer/data/scenario-v1"
export XAP_G19_PARAMETERS="$WORK/xaplib/data/g19-personal-v1"
unset XAP_SDK_G19_ETHEREUM XAP_SDK_G19_BTC_SN XAP_SDK_BTC_SN XAP_SDK_G19 XAP_QUERY_RUN_DIR XAP_BITCOIND XAP_SCENARIO_DIR XAP_SDK_PERSONAL XAP_SDK_SAFETY XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_G19_SETUP XAP_G19_PROFILE_MATRIX
cd "$SDK"
printf '\n=== Entire migrated XAP package, race (no owned nodes) ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=18m ./wallet/xap
go vet -mod=readonly ./wallet/xap
printf '\n=== Concentrated raw modules and local/HTTP evidence consumers ===\n'
cd "$WORK/xap-indexer"
go test -mod=readonly -tags badger -count=1 -race -timeout=5m ./indexer/... ./chainreader ./api
go vet -mod=readonly -tags badger ./...
printf '\n=== Original Bitcoin host after XAP removal: compilation only ===\n'
cd "$WORK/indexer"
go test -mod=readonly -tags badger -run '^$' -timeout=5m ./indexer/... ./rpcserver/...
printf '\n=== Original SatoshiNet host after XAP removal: compilation only ===\n'
cd "$WORK/satoshinet"
go test -mod=readonly -tags badger -run '^$' -timeout=5m ./indexer/... .
printf '\nMigrated XAP regression and old host integration compilation PASS. Live network and browser execution are reported separately.\n'
