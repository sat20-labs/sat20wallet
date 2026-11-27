#!/bin/sh
set -eu
trap 'code=$?; printf "\nXAP_BTC_SN_PERSONAL_EXIT=%s\n" "$code"' EXIT
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/../wallet/xap" && pwd -P)"
SDKROOT="$(CDPATH= cd -- "$ROOT/../.." && pwd -P)"
WORK="$(CDPATH= cd -- "$ROOT/../../../.." && pwd -P)"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
export XAP_QUERY_PARAMETERS="$WORK/xap-indexer/data/scenario-v1"
CACHE="$WORK/xap-indexer/data/cache"
MODE="${XAP_SDK_G19_BTC_SN:-0}"
ETHMODE="${XAP_SDK_G19_ETHEREUM:-0}"
case "$ETHMODE" in 0|1) ;; *) echo 'Invalid Ethereum test mode' >&2; exit 2;; esac
if [ "$ETHMODE" = 1 ]; then
 test "$MODE" = 1 || { echo 'Ethereum needs the G19 private runner' >&2; exit 2; }
 test -x "$CACHE/geth" || { echo 'Missing actual local Geth test binary' >&2; exit 2; }
fi
case "$MODE" in 0|1) ;; *) echo 'Invalid private test mode' >&2; exit 2;; esac
unset XAP_G19_SETUP XAP_G19_PROFILE_MATRIX
if [ "$MODE" = 1 ]; then
 export XAP_G19_PARAMETERS="$WORK/xaplib/data/g19-personal-v1"
 for shape in 1x1 1x3 2x1 2x3; do
  test -f "$XAP_G19_PARAMETERS/personal-$shape.bin" || { echo "Missing offline G19 $shape parameters" >&2; exit 2; }
 done
fi
BITCOIND="$CACHE/bitcoin-download/bitcoin-31.0/bin/bitcoind"
for f in "$XAP_QUERY_PARAMETERS/fixture.gob" "$XAP_QUERY_PARAMETERS/g18/fixture.gob" "$BITCOIND" "$CACHE/xap-l1-indexer" "$CACHE/xap-satoshinet" "$CACHE/wallet.so"; do
 test -f "$f" || { echo "Missing retained test prerequisite: $f" >&2; exit 2; }
done
unset XAP_SCENARIO_DIR XAP_POS_CHECKER XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_BITCOIND XAP_SDK_PERSONAL XAP_SDK_SAFETY
export XAP_QUERY_RUN_DIR="$(mktemp -d /tmp/xap-sdk-btc-sn.XXXXXX)"
export XAP_SDK_BTC_SN=1
printf 'XAP-SDK-QUERY-REGTEST-1\n' > "$XAP_QUERY_RUN_DIR/query-session"
printf 'Owned run: %s\n' "$XAP_QUERY_RUN_DIR"
cd "$ROOT"
printf '\n=== Build actual SDK with both native host modules and handlers ===\n'
go test -mod=readonly -tags badger -c -o "$XAP_QUERY_RUN_DIR/sdk.test" .
if [ "${XAP_SDK_CONTINUOUS_MANAGER:-0}" = 1 ]; then
 cd "$WORK/xap-indexer"
 go build -mod=readonly -tags badger -o "$XAP_QUERY_RUN_DIR/xap-indexer" .
fi
cd "$WORK/satoshinet"
go build -mod=readonly -o "$XAP_QUERY_RUN_DIR/tx-helper" "$WORK/xap-indexer/scripts/satoshinet-regtest-tx.go"
cd "$ROOT"
"$XAP_QUERY_RUN_DIR/sdk.test" -test.run '^(TestIndexSDKPrepareRegtest|TestPersonalSatoshiNetPrepare)$' -test.v -test.timeout 5m
printf '\n=== Fresh Bitcoin source history (no retained blockchain modification) ===\n'
set -- --bitcoind "$BITCOIND" --session-dir "$XAP_QUERY_RUN_DIR/node" --block-dir "$XAP_QUERY_RUN_DIR/blocks" --headers-out "$XAP_QUERY_RUN_DIR/source-headers.bin"
for h in 102 103 104 105 106 107 108; do set -- "$@" --payload-file "$XAP_QUERY_RUN_DIR/$h.bin"; done
python3 "$WORK/xaplib/scripts/opreturn-regtest.py" "$@"
printf '\n=== Existing real BTC/L1/SN runner and SDK personal two-chain E2E ===\n'
set -- --sdk-personal
if [ "$MODE" = 1 ]; then set -- "$@" --sdk-g19; fi
if [ "$ETHMODE" = 1 ]; then set -- "$@" --sdk-g19-ethereum --geth "$CACHE/geth"; fi
python3 "$WORK/xap-indexer/scripts/satoshinet-regtest.py" "$@" --scenario "$XAP_QUERY_RUN_DIR" --bitcoind "$BITCOIND" --indexer "$CACHE/xap-l1-indexer" --satoshinet "$CACHE/xap-satoshinet" --plugin "$CACHE/wallet.so" --tx-helper "$XAP_QUERY_RUN_DIR/tx-helper" --state-test "$XAP_QUERY_RUN_DIR/sdk.test"
if [ "$ETHMODE" = 1 ]; then
 printf '\nActual BTC/SN/Geth execution: private six directions, EVM failure/retry/replay and stable restore PASS. Ethereum signing uses the wallet SDK; Geth dev consensus is not PoS finality.\n'
elif [ "$MODE" = 1 ]; then
 printf '\nG19 actual private BTC/SN 2-in/3-out, all-output re-spend, multi-source merge and split: PASS. Not production POS-v2/ETH.\n'
else
 printf '\nActual personal BTC/SN round trip: PASS. Test-owned relay/source driver; not production POS-v2, ETH or private N/M.\n'
fi
printf 'Run artifacts: %s\n' "$XAP_QUERY_RUN_DIR"
