#!/bin/sh
# CompactTx real three-chain acceptance. The opt-in E-T case builds current
# SatoshiNet/node plugin under the same disposable offline SDK graph.
set -eu
ET_MOD=
finish() {
 code=$?
 if [ -n "$ET_MOD" ]; then rm -f -- "$ET_MOD" "${ET_MOD%.mod}.sum" || code=2; fi
 printf '\nCOMPACT_REAL_THREECHAIN_EXIT=%s\n' "$code"
 exit "$code"
}
trap finish EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../../.." && pwd -P)"
# sdk lives in <work>/sat20wallet_dev/sdk: correct the workspace explicitly.
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
CACHE="$WORK/xap-indexer/data/cache"
BITCOIND="$CACHE/bitcoin-download/bitcoin-31.0/bin/bitcoind"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
ET=${XAP_SDK_ET:-0}
ET_FULL=${XAP_SDK_ET_LOCAL_F-0}
ET_SEMI=${XAP_SDK_ET_LOCAL_M-0}
NATIVE_M=${XAP_SDK_BTC_NATIVE_M:-0}
NATIVE_M2=${XAP_SDK_BTC_NATIVE_M2:-0}
NATIVE_F=${XAP_SDK_BTC_NATIVE_F:-0}
NATIVE_T=${XAP_SDK_BTC_NATIVE_T:-0}
ETH_D3=${XAP_SDK_NATIVE_T_ETH_D3:-0}
ETH_SN=${XAP_SDK_ETH_SN_NATIVE_T-0}
case "$ET" in 0|1) ;; *) echo 'XAP_SDK_ET must be 0 or 1' >&2; exit 2 ;; esac
case "$ET_FULL" in 0|1) ;; *) echo 'XAP_SDK_ET_LOCAL_F must be 0 or 1' >&2; exit 2 ;; esac
case "$ET_SEMI" in 0|1) ;; *) echo 'XAP_SDK_ET_LOCAL_M must be 0 or 1' >&2; exit 2 ;; esac
case "$NATIVE_M" in 0|1) ;; *) echo 'XAP_SDK_BTC_NATIVE_M must be 0 or 1' >&2; exit 2 ;; esac
case "$NATIVE_M2" in 0|1) ;; *) echo 'XAP_SDK_BTC_NATIVE_M2 must be 0 or 1' >&2; exit 2 ;; esac
case "$NATIVE_F" in 0|1) ;; *) echo 'XAP_SDK_BTC_NATIVE_F must be 0 or 1' >&2; exit 2 ;; esac
case "$NATIVE_T" in 0|1) ;; *) echo 'XAP_SDK_BTC_NATIVE_T must be 0 or 1' >&2; exit 2 ;; esac
case "$ETH_D3" in 0|1) ;; *) echo 'XAP_SDK_NATIVE_T_ETH_D3 must be 0 or 1' >&2; exit 2 ;; esac
case "$ETH_SN" in 0|1) ;; *) echo 'XAP_SDK_ETH_SN_NATIVE_T must be 0 or 1' >&2; exit 2 ;; esac
if [ "$NATIVE_M2" = 1 ] && [ "$NATIVE_M" != 1 ]; then
 echo 'Native M2 requires the owned native M runner' >&2; exit 2
fi
if [ "$ET" = 1 ] && { [ "${XAP_DEPLOYMENT:-0}" = 1 ] || [ "${XAP_GAS_MULTIBATCH:-0}" = 1 ] || [ "${XAP_PSXT:-0}" = 1 ]; }; then
 echo 'E-T is an isolated case, not a legacy deployment/PSXT suite' >&2; exit 2
fi
if [ "$ET_FULL" = 1 ]; then
 if [ "$ET" != 1 ] || [ "$NATIVE_M" != 0 ] || [ "$NATIVE_M2" != 0 ] || [ "$NATIVE_F" != 0 ] || [ "$NATIVE_T" != 0 ] || \
    [ "${XAP_SDK_ET_LOCAL_T-0}" != 0 ] || [ -n "${XAP_SDK_BTC_NATIVE_T_D3:-}" ] || [ -n "${XAP_SDK_ET_TOPOLOGY:-}" ] || \
    [ "${XAP_DEPLOYMENT_BOUNDARY:-0}" = 1 ]; then
  echo 'E-F requires the exclusive owned E-T runner and its separate offline setup' >&2; exit 2
 fi
 umask 077
fi
if [ "$ET_SEMI" = 1 ]; then
 if [ "$ET" != 1 ] || [ "$ET_FULL" != 0 ] || [ "$NATIVE_M" != 0 ] || [ "$NATIVE_M2" != 0 ] || [ "$NATIVE_F" != 0 ] || \
    [ "$NATIVE_T" != 0 ] || [ "$ETH_D3" != 0 ] || [ "${XAP_SDK_ET_LOCAL_T-0}" != 0 ] || \
    [ -n "${XAP_SDK_BTC_NATIVE_T_D3:-}" ] || [ -n "${XAP_SDK_ET_TOPOLOGY:-}" ] || [ "${XAP_DEPLOYMENT_BOUNDARY:-0}" = 1 ]; then
  echo 'E-M requires the exclusive owned E-T runner and its separate offline setup' >&2; exit 2
 fi
 umask 077
fi
if [ "$NATIVE_M" = 1 ]; then
 if [ "$(uname -s)" != Darwin ] || [ "$ET" = 1 ] || [ "${XAP_DEPLOYMENT:-0}" = 1 ] || \
    [ "${XAP_GAS_MULTIBATCH:-0}" = 1 ] || [ "${XAP_PSXT:-0}" = 1 ]; then
  echo 'Native M requires its isolated Darwin fixture' >&2; exit 2
 fi
 umask 077
fi
if [ "$NATIVE_F" = 1 ]; then
 if [ "$(uname -s)" != Darwin ] || [ "$ET" = 1 ] || [ "$NATIVE_M" = 1 ] || [ "$NATIVE_M2" = 1 ] || \
    [ "${XAP_DEPLOYMENT:-0}" = 1 ] || [ "${XAP_GAS_MULTIBATCH:-0}" = 1 ] || [ "${XAP_PSXT:-0}" = 1 ]; then
  echo 'Native F requires its isolated Darwin fixture' >&2; exit 2
 fi
 umask 077
fi
if [ "$NATIVE_T" = 1 ]; then
 if [ "$(uname -s)" != Darwin ] || [ "$ET" = 1 ] || [ "$NATIVE_M" = 1 ] || [ "$NATIVE_M2" = 1 ] || [ "$NATIVE_F" = 1 ] || \
    [ "${XAP_SDK_G19_ETHEREUM:-0}" = 1 ] || [ "${XAP_DEPLOYMENT:-0}" = 1 ] || [ "${XAP_GAS_MULTIBATCH:-0}" = 1 ] || [ "${XAP_PSXT:-0}" = 1 ]; then
  echo 'Native T requires its isolated two-host Darwin fixture without Geth' >&2; exit 2
 fi
 umask 077
fi
if [ "$ETH_D3" = 1 ]; then
 if [ "$(uname -s)" != Darwin ] || [ "$ET" != 0 ] || [ "$ET_FULL" != 0 ] || [ "$NATIVE_M" != 0 ] || \
    [ "$NATIVE_M2" != 0 ] || [ "$NATIVE_F" != 0 ] || [ "$NATIVE_T" != 0 ] || \
    [ "${XAP_SDK_ET_LOCAL_T:-0}" != 0 ] || [ -n "${XAP_SDK_BTC_NATIVE_T_D3:-}" ] || [ -n "${XAP_SDK_ET_TOPOLOGY:-}" ] || \
    [ "${XAP_DEPLOYMENT:-0}" = 1 ] || [ "${XAP_DEPLOYMENT_BOUNDARY:-0}" = 1 ] || \
    [ "${XAP_GAS_MULTIBATCH:-0}" = 1 ] || [ "${XAP_PSXT:-0}" = 1 ]; then
  echo 'Native T to ETH D3 requires its own isolated three-host Darwin fixture' >&2; exit 2
 fi
 umask 077
fi
if [ "$ETH_SN" = 1 ]; then
 if [ "$(uname -s)" != Darwin ] || [ "${XAP_SDK_ET-0}" != 0 ] || [ "$ET_FULL" != 0 ] || [ "$ET_SEMI" != 0 ] || \
    [ "${XAP_SDK_BTC_NATIVE_M-0}" != 0 ] || [ "${XAP_SDK_BTC_NATIVE_M2-0}" != 0 ] || [ "${XAP_SDK_BTC_NATIVE_F-0}" != 0 ] || \
    [ "${XAP_SDK_BTC_NATIVE_T-0}" != 0 ] || [ "${XAP_SDK_NATIVE_T_ETH_D3-0}" != 0 ] || [ "${XAP_SDK_ET_LOCAL_T-0}" != 0 ] || \
    [ -n "${XAP_SDK_BTC_NATIVE_T_D3:-}" ] || [ -n "${XAP_SDK_ET_TOPOLOGY:-}" ] || [ "${XAP_DEPLOYMENT-0}" != 0 ] || \
    [ "${XAP_DEPLOYMENT_BOUNDARY-0}" != 0 ] || [ "${XAP_GAS_MULTIBATCH-0}" != 0 ] || [ "${XAP_PSXT-0}" != 0 ]; then
  echo 'Native ETH to SN T requires its exclusive owned three-host Darwin fixture' >&2; exit 2
 fi
 umask 077
fi
SN="$CACHE/xap-satoshinet"
PLUGIN="$CACHE/wallet.so"
if [ "$NATIVE_T" = 1 ]; then
 set -- "$BITCOIND" "$CACHE/xap-l1-indexer"
else
 set -- "$BITCOIND" "$CACHE/geth" "$CACHE/xap-l1-indexer"
fi
if [ "$ET" = 0 ] && [ "$NATIVE_M" = 0 ] && [ "$NATIVE_F" = 0 ] && [ "$NATIVE_T" = 0 ] && [ "$ETH_D3" = 0 ] && [ "$ETH_SN" = 0 ]; then set -- "$@" "$SN" "$PLUGIN"; fi
for file do
 test -f "$file" || { echo "Missing retained XAP node prerequisite: $file" >&2; exit 2; }
done
unset XAP_G19_SETUP XAP_G19_PROFILE_MATRIX XAP_SCENARIO_DIR XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_BITCOIND XAP_DEV_NATIVE_M_TO_T_PROOF
export XAP_SDK_COMPACT=1 XAP_SDK_BTC_SN=1 XAP_SDK_G19_BTC_SN=1
if [ "$NATIVE_T" = 1 ]; then unset XAP_SDK_G19_ETHEREUM; else export XAP_SDK_G19_ETHEREUM=1; fi
XAP_QUERY_RUN_DIR="$(mktemp -d /tmp/xap-sdk-btc-sn.XXXXXX)"
export XAP_QUERY_RUN_DIR
printf 'XAP-SDK-QUERY-REGTEST-1\n' > "$XAP_QUERY_RUN_DIR/query-session"
printf 'Owned CompactTx run: %s\n' "$XAP_QUERY_RUN_DIR"
cd "$SDK/wallet/xap"
if [ "$ET" = 1 ] || [ "$NATIVE_M" = 1 ] || [ "$NATIVE_F" = 1 ] || [ "$NATIVE_T" = 1 ] || [ "$ETH_D3" = 1 ] || [ "$ETH_SN" = 1 ]; then
 # All shared imports in the node and plugin must resolve under the same
 # SDK module graph, toolchain and tags. Keep the ordinary SDK lock unchanged.
 trap 'exit 130' INT
 trap 'exit 143' TERM
 export GOWORK=off GOPROXY=off GONOPROXY=none GOTOOLCHAIN=local CGO_ENABLED=1
 TAGS=badger
 if [ "$NATIVE_M" = 1 ] || [ "$NATIVE_F" = 1 ] || [ "$NATIVE_T" = 1 ] || [ "$ETH_D3" = 1 ] || [ "$ET_SEMI" = 1 ] || [ "$ETH_SN" = 1 ]; then TAGS=badger,xapnative; fi
 ET_MOD="$XAP_QUERY_RUN_DIR/compact-et.sdk.mod"
 python3 "$SDK/scripts/xap-compact-et-modfile.py" "$SDK" "$ET_MOD"
 graph=$(go list -mod=readonly -modfile="$ET_MOD" -m -f '{{.Path}}|{{.Version}}|{{.Dir}}' \
   github.com/sat20-labs/satoshinet github.com/sat20-labs/indexer github.com/sat20-labs/xap-indexer \
   github.com/sat20-labs/xaplib github.com/sat20-labs/xaplib/chainindex github.com/sat20-labs/rgb11)
 pinned=$(printf '%s\n' \
   "github.com/sat20-labs/satoshinet|v0.0.0|$WORK/satoshinet_dev" \
   "github.com/sat20-labs/indexer|v1.2.3-0.20261121161103-16ac7bf018ec|$WORK/indexer" \
   "github.com/sat20-labs/xap-indexer|v0.0.0|$WORK/xap-indexer" \
   "github.com/sat20-labs/xaplib|v0.0.0|$WORK/xaplib" \
   "github.com/sat20-labs/xaplib/chainindex|v0.0.0|$WORK/xaplib/chainindex")
 if [ "$(printf '%s\n' "$graph" | sed '$d')" != "$pinned" ] || \
    [ "$(printf '%s\n' "$graph" | tail -1 | cut -d'|' -f1-2)" != 'github.com/sat20-labs/rgb11|v1.0.1-0.20261122044538-d71d2bf3142e' ]; then
  echo 'E-T resolved a different fixture or RGB11 graph; refusing the builds' >&2
  exit 2
 fi
 printf '%s\n' "$graph" > "$XAP_QUERY_RUN_DIR/compact-et-module-graph.txt"
 go test -mod=readonly -modfile="$ET_MOD" -tags "$TAGS" -c -o "$XAP_QUERY_RUN_DIR/sdk.test" .
 SN="$XAP_QUERY_RUN_DIR/satoshinet-rpctest"
 PLUGIN="$XAP_QUERY_RUN_DIR/wallet.so"
 NODE_TAGS=rpctest,wallet_plugin
 # The native T D3 sats projection is enabled only with both rpctest and
 # xapnative. Build the node and plugin with the same tags and module graph.
 if [ "$NATIVE_T" = 1 ]; then NODE_TAGS="$NODE_TAGS,xapnative"; fi
 (cd "$SDK" && \
  go build -mod=readonly -modfile="$ET_MOD" -tags "$NODE_TAGS" -o "$SN" github.com/sat20-labs/satoshinet && \
  go build -mod=readonly -modfile="$ET_MOD" -tags "$NODE_TAGS" -buildmode=plugin -o "$PLUGIN" ./plugin && \
  go build -mod=readonly -modfile="$ET_MOD" -tags "$TAGS" -o "$XAP_QUERY_RUN_DIR/xap-indexer" github.com/sat20-labs/xap-indexer && \
  go build -mod=readonly -modfile="$ET_MOD" -o "$XAP_QUERY_RUN_DIR/tx-helper" "$WORK/xap-indexer/scripts/satoshinet-regtest-tx.go")
else
 go test -mod=readonly -tags badger -c -o "$XAP_QUERY_RUN_DIR/sdk.test" .
 (cd "$WORK/xap-indexer" && go build -mod=readonly -tags badger -o "$XAP_QUERY_RUN_DIR/xap-indexer" .)
 (cd "$WORK/satoshinet" && go build -mod=readonly -o "$XAP_QUERY_RUN_DIR/tx-helper" "$WORK/xap-indexer/scripts/satoshinet-regtest-tx.go")
fi
PREPARE=TestCompactPrepareRegtest
if [ "$ET_FULL" = 1 ]; then PREPARE=TestCompactPrepareETFull; fi
if [ "$ET_SEMI" = 1 ]; then PREPARE=TestCompactPrepareETSemi; fi
if [ "$NATIVE_F" = 1 ]; then PREPARE=TestCompactPrepareNativeF; fi
if [ "$NATIVE_T" = 1 ]; then PREPARE=TestCompactPrepareNativeT; fi
if [ "$ETH_D3" = 1 ]; then PREPARE=TestCompactPrepareNativeTETHD3; fi
if [ "$ETH_SN" = 1 ]; then PREPARE=TestCompactPrepareNativeETHSNT; fi
"$XAP_QUERY_RUN_DIR/sdk.test" -test.run "^$PREPARE\$" -test.v -test.timeout 8m
set -- --bitcoind "$BITCOIND" --session-dir "$XAP_QUERY_RUN_DIR/node" --block-dir "$XAP_QUERY_RUN_DIR/blocks" --headers-out "$XAP_QUERY_RUN_DIR/source-headers.bin"
for h in 102 103 104 105 106 107 108; do set -- "$@" --payload-file "$XAP_QUERY_RUN_DIR/$h.bin"; done
python3 "$WORK/xaplib/scripts/opreturn-regtest.py" "$@"
set -- --sdk-personal --sdk-g19 --sdk-compact \
 --scenario "$XAP_QUERY_RUN_DIR" --bitcoind "$BITCOIND" --indexer "$CACHE/xap-l1-indexer" --satoshinet "$SN" --plugin "$PLUGIN" \
 --tx-helper "$XAP_QUERY_RUN_DIR/tx-helper" --state-test "$XAP_QUERY_RUN_DIR/sdk.test"
if [ "$NATIVE_T" = 1 ]; then set -- "$@" --sdk-native-t; else set -- "$@" --sdk-g19-ethereum --geth "$CACHE/geth"; fi
if [ "$NATIVE_M" = 1 ]; then set -- "$@" --sdk-native-m; fi
if [ "$NATIVE_F" = 1 ]; then set -- "$@" --sdk-native-f; fi
if [ "$ETH_D3" = 1 ]; then set -- "$@" --sdk-native-t-eth-d3; fi
if [ "$ETH_SN" = 1 ]; then set -- "$@" --sdk-native-eth-t; fi
if [ "$ET_SEMI" = 1 ]; then set -- "$@" --sdk-et-local-semi; fi
python3 "$WORK/xap-indexer/scripts/satoshinet-regtest.py" "$@"
if [ "$ET_FULL" = 1 ]; then
 printf 'E-F acceptance report: %s/compact-et-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ET_SEMI" = 1 ]; then
 printf 'E-M acceptance report: %s/compact-et-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ET" = 1 ]; then
 printf 'E-T acceptance report: %s/compact-et-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$NATIVE_M" = 1 ]; then
 printf 'Native M acceptance report: %s/compact-native-m-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$NATIVE_F" = 1 ]; then
 printf 'Native F acceptance report: %s/compact-native-f-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$NATIVE_T" = 1 ]; then
 printf 'Native T acceptance report: %s/compact-native-t-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ETH_D3" = 1 ]; then
 printf 'Native T to ETH D3 acceptance report: %s/compact-native-t-eth-d3-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ETH_SN" = 1 ]; then
 printf 'Native ETH to SN T acceptance report: %s/compact-native-eth-sn-t-report.json\n' "$XAP_QUERY_RUN_DIR"
else
 printf 'CompactTx acceptance report: %s/compact-threechain-report.json\n' "$XAP_QUERY_RUN_DIR"
fi
