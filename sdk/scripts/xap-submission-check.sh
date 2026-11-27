#!/bin/sh
set -eu
trap 'code=$?; printf "\nXAP_SUBMISSION_CHECK_EXIT=%s\n" "$code"' EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export XAP_QUERY_PARAMETERS="$WORK/xap-indexer/data/scenario-v1"
export XAP_G19_PARAMETERS="$WORK/xaplib/data/g19-personal-v1"
unset XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_QUERY_RUN_DIR XAP_SDK_CONTINUOUS_MANAGER XAP_ASSET_RESTORE_PHASE XAP_ASSET_RESTORE_DIR
cd "$SDK"
printf '\n=== Signed submission HTTP/SDK, uncertainty, positional outcomes and rollback ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=8m -run '^TestSubmission' -v ./wallet/xap
go vet -mod=readonly ./wallet/xap
cd "$WORK/xap-indexer"
printf '\n=== Native submission/observation, RPC, sources, command and ledger queries ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=5m . ./indexer/... ./chainreader ./api
go vet -mod=readonly -tags badger ./...
cd "$WORK/xaplib"
go test -mod=readonly -count=1 -race -timeout=3m ./indexapi
printf '\nSigned submission/status scoped acceptance PASS; live network and full-wallet acceptance are separate gates.\n'
