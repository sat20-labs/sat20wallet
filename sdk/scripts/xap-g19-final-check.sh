#!/bin/sh
set -eu
trap 'code=$?; printf "\nG19_FINAL_ACCEPTANCE_EXIT=%s\n" "$code"' EXIT
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/../wallet/xap" && pwd -P)"
WORK="$(CDPATH= cd -- "$ROOT/../../../.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export XAP_QUERY_PARAMETERS="$WORK/xap-indexer/data/scenario-v1"
export XAP_G19_PARAMETERS="$WORK/xaplib/data/g19-personal-v1"
unset XAP_G19_SETUP XAP_G19_PROFILE_MATRIX XAP_QUERY_RUN_DIR XAP_SCENARIO_DIR XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_BITCOIND XAP_SDK_G19 XAP_SDK_G19_BTC_SN XAP_SDK_G19_ETHEREUM XAP_SDK_BTC_SN XAP_SDK_PERSONAL XAP_SDK_SAFETY
for f in "$XAP_QUERY_PARAMETERS/fixture.gob" "$XAP_QUERY_PARAMETERS/g18/fixture.gob" "$XAP_G19_PARAMETERS/personal-1x1.bin" "$XAP_G19_PARAMETERS/personal-1x3.bin" "$XAP_G19_PARAMETERS/personal-2x1.bin" "$XAP_G19_PARAMETERS/personal-2x3.bin"; do
 test -f "$f" || { echo "Missing fixed development parameter: $f" >&2; exit 2; }
done
cd "$ROOT"
printf '\n=== Complete migrated XAP package with race; live cases need separate owned runner ===\n'
go test -mod=readonly -tags badger -count=1 -race -timeout=15m -v ./...
go vet -mod=readonly -tags badger ./...
printf '\nG19_FULL_XAP_PACKAGE_PASS\n'
cd "$WORK/xap-indexer"
printf '\n=== Complete concentrated indexer regression and vet ===\n'
go test -mod=readonly -tags badger -count=1 -timeout=10m ./...
go vet -mod=readonly -tags badger ./...
printf '\nG19_FULL_INDEXER_PASS\n'
printf '\n=== Complete library and nested raw module regression ===\n'
sh "$WORK/xaplib/scripts/g19-regression.sh"
printf '\nG19_COMPLETE_CROSS_REPOSITORY_PASS\n'
