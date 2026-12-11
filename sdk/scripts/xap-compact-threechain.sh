#!/bin/sh
# CompactTx real three-chain acceptance. Every case builds the designated
# development node, plugin, SDK and XAP indexer under one offline graph.
set -eu
ETH_BTC_ONLY=0
SN_MULTI_D3=0
SN_M_FIRST=0
BTC_BASKET=0
BTC_WALLET=0
BTC_MIXED_M=0
BTC_BASKET_EXPORT=0
BTC_TARGET=0
BTC_T_SETTLE=0
BTC_SHARED=
ETH_REG_PRIORITY=0
case "$#:${1:-}" in
 0:) ;;
 1:--eth-btc-direct) ETH_BTC_ONLY=1 ;;
 1:--btc-t-settle)
  BTC_T_SETTLE=1
  export XAP_SDK_BTC_NATIVE_T=1
  ;;
 1:--btc-basket|1:--btc-wallet-restore)
  BTC_BASKET=1
  if [ "$1" = --btc-wallet-restore ]; then BTC_WALLET=1; fi
  export XAP_SDK_ET=1 XAP_SDK_ET_BTC_PRIVATE_MINTS=1
  ;;
 1:--btc-shared-carrier|1:--btc-shared-replay)
  BTC_SHARED=${1#--btc-shared-}
  export XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1
  ;;
 1:--btc-mixed-m)
  BTC_MIXED_M=1
  export XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1
  ;;
 1:--btc-basket-export)
  BTC_BASKET_EXPORT=1
  export XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1 XAP_SDK_ET_LOCAL_F=1
  ;;
 1:--btc-target)
  BTC_TARGET=1
  export XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1
  ;;
 1:--eth-reg-priority)
  ETH_REG_PRIORITY=1
  export XAP_SDK_ETH_SN_NATIVE_T=1
  ;;
 1:--sn-m-first)
  SN_M_FIRST=1
  export XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1
  ;;
 1:--sn-multi-d3)
  SN_MULTI_D3=1
  export XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1 XAP_SDK_ET_LOCAL_F=1
  ;;
 *) echo 'usage: xap-compact-threechain.sh [--eth-btc-direct|--sn-multi-d3|--sn-m-first|--btc-basket|--btc-wallet-restore|--btc-shared-carrier|--btc-shared-replay|--btc-mixed-m|--btc-basket-export|--btc-target|--eth-reg-priority|--btc-t-settle]' >&2; exit 2 ;;
esac
ET_MOD=
finish() {
 code=$?
 if [ -n "$ET_MOD" ]; then
  rm -f -- "$ET_MOD" "${ET_MOD%.mod}.sum" "$XAP_QUERY_RUN_DIR/sdk.test" \
   "$XAP_QUERY_RUN_DIR/xap-indexer" "$XAP_QUERY_RUN_DIR/tx-helper" || code=2
  for subdir in "" /satoshinet/node /satoshinet/core; do
   rm -f -- "$XAP_QUERY_RUN_DIR$subdir/satoshinet-rpctest" "$XAP_QUERY_RUN_DIR$subdir/wallet.so" || code=2
  done
 fi
 printf '\nCOMPACT_REAL_THREECHAIN_EXIT=%s\n' "$code"
 exit "$code"
}
trap finish EXIT
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
CACHE="$WORK/xap-indexer/data/cache"
BITCOIND="$CACHE/bitcoin-download/bitcoin-31.0/bin/bitcoind"
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
ET=${XAP_SDK_ET:-0}
ET_FULL=${XAP_SDK_ET_LOCAL_F-0}
ET_SEMI=${XAP_SDK_ET_LOCAL_M-0}
ET_BTC_PRIVATE=${XAP_SDK_ET_BTC_PRIVATE_MINTS-0}
NATIVE_M=${XAP_SDK_BTC_NATIVE_M:-0}
NATIVE_M2=${XAP_SDK_BTC_NATIVE_M2:-0}
NATIVE_F=${XAP_SDK_BTC_NATIVE_F:-0}
NATIVE_T=${XAP_SDK_BTC_NATIVE_T:-0}
ETH_D3=${XAP_SDK_NATIVE_T_ETH_D3:-0}
ETH_SN=${XAP_SDK_ETH_SN_NATIVE_T-0}
BTC_ETH_FULL_F=${XAP_SDK_BTC_ETH_FULL_F-0}
case "$ET" in 0|1) ;; *) echo 'XAP_SDK_ET must be 0 or 1' >&2; exit 2 ;; esac
case "$ET_FULL" in 0|1) ;; *) echo 'XAP_SDK_ET_LOCAL_F must be 0 or 1' >&2; exit 2 ;; esac
case "$ET_SEMI" in 0|1) ;; *) echo 'XAP_SDK_ET_LOCAL_M must be 0 or 1' >&2; exit 2 ;; esac
case "$ET_BTC_PRIVATE" in 0|1) ;; *) echo 'XAP_SDK_ET_BTC_PRIVATE_MINTS must be 0 or 1' >&2; exit 2 ;; esac
if [ "$ET_BTC_PRIVATE" = 1 ] && { [ "$ET" != 1 ] || [ "$ET_FULL" != 0 ] || [ "$ET_SEMI" != 0 ] || [ "${XAP_SDK_ET_LOCAL_T-0}" != 0 ]; }; then
  echo 'BTC private mints require the ordinary XAP_SDK_ET=1 public regtest profile' >&2; exit 2
fi
export XAP_SDK_ET_BTC_PRIVATE_MINTS="$ET_BTC_PRIVATE"
case "$NATIVE_M" in 0|1) ;; *) echo 'XAP_SDK_BTC_NATIVE_M must be 0 or 1' >&2; exit 2 ;; esac
case "$NATIVE_M2" in 0|1) ;; *) echo 'XAP_SDK_BTC_NATIVE_M2 must be 0 or 1' >&2; exit 2 ;; esac
case "$NATIVE_F" in 0|1) ;; *) echo 'XAP_SDK_BTC_NATIVE_F must be 0 or 1' >&2; exit 2 ;; esac
case "$NATIVE_T" in 0|1) ;; *) echo 'XAP_SDK_BTC_NATIVE_T must be 0 or 1' >&2; exit 2 ;; esac
case "$ETH_D3" in 0|1) ;; *) echo 'XAP_SDK_NATIVE_T_ETH_D3 must be 0 or 1' >&2; exit 2 ;; esac
case "$ETH_SN" in 0|1) ;; *) echo 'XAP_SDK_ETH_SN_NATIVE_T must be 0 or 1' >&2; exit 2 ;; esac
case "$BTC_ETH_FULL_F" in 0|1) ;; *) echo 'XAP_SDK_BTC_ETH_FULL_F must be 0 or 1' >&2; exit 2 ;; esac
if [ "$NATIVE_M2" = 1 ] && [ "$NATIVE_M" != 1 ]; then
 echo 'Native M2 requires the owned native M runner' >&2; exit 2
fi
if [ "$ET" = 1 ] && { [ "${XAP_DEPLOYMENT:-0}" = 1 ] || [ "${XAP_GAS_MULTIBATCH:-0}" = 1 ] || [ "${XAP_PSXT:-0}" = 1 ]; }; then
 echo 'E-T is an isolated case, not a legacy deployment/PSXT suite' >&2; exit 2
fi
if [ "$ET_FULL" = 1 ]; then
 if { [ "$ET" != 1 ] && [ "$ETH_SN" != 1 ]; } || [ "$NATIVE_M" != 0 ] || [ "$NATIVE_M2" != 0 ] || [ "$NATIVE_F" != 0 ] || [ "$NATIVE_T" != 0 ] || \
    [ "${XAP_SDK_ET_LOCAL_T-0}" != 0 ] || [ -n "${XAP_SDK_BTC_NATIVE_T_D3:-}" ] || [ -n "${XAP_SDK_ET_TOPOLOGY:-}" ] || \
    [ "${XAP_DEPLOYMENT_BOUNDARY:-0}" = 1 ]; then
  echo 'E-F requires the exclusive owned E-T runner and its separate offline setup' >&2; exit 2
 fi
 umask 077
fi
if [ "$ET_SEMI" = 1 ]; then
 if { [ "$ET" != 1 ] && [ "$ETH_SN" != 1 ]; } || { [ "$ET_FULL" != 0 ] && [ "$SN_MULTI_D3" != 1 ] && [ "$BTC_BASKET_EXPORT" != 1 ]; } || [ "$NATIVE_M" != 0 ] || [ "$NATIVE_M2" != 0 ] || [ "$NATIVE_F" != 0 ] || \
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
 if [ "$(uname -s)" != Darwin ] || [ "${XAP_SDK_ET-0}" != 0 ] || \
    [ "${XAP_SDK_BTC_NATIVE_M-0}" != 0 ] || [ "${XAP_SDK_BTC_NATIVE_M2-0}" != 0 ] || [ "${XAP_SDK_BTC_NATIVE_F-0}" != 0 ] || \
    [ "${XAP_SDK_BTC_NATIVE_T-0}" != 0 ] || [ "${XAP_SDK_NATIVE_T_ETH_D3-0}" != 0 ] || [ "${XAP_SDK_ET_LOCAL_T-0}" != 0 ] || \
    [ -n "${XAP_SDK_BTC_NATIVE_T_D3:-}" ] || [ -n "${XAP_SDK_ET_TOPOLOGY:-}" ] || [ "${XAP_DEPLOYMENT-0}" != 0 ] || \
    [ "${XAP_DEPLOYMENT_BOUNDARY-0}" != 0 ] || [ "${XAP_GAS_MULTIBATCH-0}" != 0 ] || [ "${XAP_PSXT-0}" != 0 ]; then
  echo 'Native ETH to SN T requires its exclusive owned three-host Darwin fixture' >&2; exit 2
 fi
 umask 077
fi
if [ "$BTC_ETH_FULL_F" = 1 ]; then
 if [ "$(uname -s)" != Darwin ] || [ "$ET" != 0 ] || [ "$ET_FULL" != 0 ] || [ "$ET_SEMI" != 0 ] || [ "$ET_BTC_PRIVATE" != 0 ] || \
    [ "$NATIVE_M" != 0 ] || [ "$NATIVE_M2" != 0 ] || [ "$NATIVE_F" != 0 ] || [ "$NATIVE_T" != 0 ] || [ "$ETH_D3" != 0 ] || [ "$ETH_SN" != 0 ] || \
    [ "${XAP_SDK_ET_LOCAL_T-0}" != 0 ] || [ -n "${XAP_SDK_BTC_NATIVE_T_D3:-}" ] || [ -n "${XAP_SDK_ET_TOPOLOGY:-}" ] || \
    [ "${XAP_DEPLOYMENT-0}" != 0 ] || [ "${XAP_DEPLOYMENT_BOUNDARY-0}" != 0 ] || \
    [ "${XAP_GAS_MULTIBATCH-0}" != 0 ] || [ "${XAP_PSXT-0}" != 0 ]; then
  echo 'BTC→ETH F requires its exclusive owned Darwin three-host fixture' >&2; exit 2
 fi
 umask 077
fi
if [ "$NATIVE_T" = 1 ]; then
 set -- "$BITCOIND" "$CACHE/xap-l1-indexer"
else
 set -- "$BITCOIND" "$CACHE/geth" "$CACHE/xap-l1-indexer"
fi
for file do
 test -f "$file" || { echo "Missing retained XAP node prerequisite: $file" >&2; exit 2; }
done
unset XAP_G19_SETUP XAP_G19_PROFILE_MATRIX XAP_SCENARIO_DIR XAP_NETWORK_BTC_RPC XAP_NETWORK_SN_RPC XAP_NETWORK_ETH_RPC XAP_BITCOIND XAP_DEV_NATIVE_M_TO_T_PROOF
export XAP_SDK_COMPACT=1 XAP_SDK_BTC_SN=1 XAP_SDK_G19_BTC_SN=1
if [ "$NATIVE_T" = 1 ]; then unset XAP_SDK_G19_ETHEREUM; else export XAP_SDK_G19_ETHEREUM=1; fi
umask 077
XAP_QUERY_RUN_DIR="$(mktemp -d /tmp/xap-sdk-btc-sn.XXXXXX)"
export XAP_QUERY_RUN_DIR
printf 'XAP-SDK-QUERY-REGTEST-1\n' > "$XAP_QUERY_RUN_DIR/query-session"
printf 'Owned CompactTx run: %s\n' "$XAP_QUERY_RUN_DIR"
cd "$SDK/wallet/xap"
# All shared imports in the node and plugin must resolve under the same
# SDK module graph, toolchain and tags. Keep the ordinary SDK lock unchanged.
trap 'exit 130' INT
trap 'exit 143' TERM
export GOWORK=off GOPROXY=off GONOPROXY=none GOTOOLCHAIN=local CGO_ENABLED=1
TAGS=badger,xapnative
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
 echo 'XAP resolved a different fixture or RGB11 graph; refusing the builds' >&2
 exit 2
fi
printf '%s\n' "$graph" > "$XAP_QUERY_RUN_DIR/compact-et-module-graph.txt"
go test -mod=readonly -modfile="$ET_MOD" -tags "$TAGS" -c -o "$XAP_QUERY_RUN_DIR/sdk.test" .
SN="$XAP_QUERY_RUN_DIR/satoshinet-rpctest"
PLUGIN="$XAP_QUERY_RUN_DIR/wallet.so"
# Build the node and plugin with identical native support and graph.
NODE_TAGS=rpctest,wallet_plugin,xapnative
(cd "$SDK" && \
 go build -mod=readonly -modfile="$ET_MOD" -tags "$NODE_TAGS" -o "$SN" github.com/sat20-labs/satoshinet && \
 go build -mod=readonly -modfile="$ET_MOD" -tags "$NODE_TAGS" -buildmode=plugin -o "$PLUGIN" ./plugin && \
 go build -mod=readonly -modfile="$ET_MOD" -tags "$TAGS" -o "$XAP_QUERY_RUN_DIR/xap-indexer" github.com/sat20-labs/xap-indexer && \
 go build -mod=readonly -modfile="$ET_MOD" -o "$XAP_QUERY_RUN_DIR/tx-helper" "$WORK/xap-indexer/scripts/satoshinet-regtest-tx.go")
shasum -a 256 "$XAP_QUERY_RUN_DIR/sdk.test" "$SN" "$PLUGIN" "$XAP_QUERY_RUN_DIR/xap-indexer" \
 "$XAP_QUERY_RUN_DIR/tx-helper" "$BITCOIND" "$CACHE/xap-l1-indexer" > "$XAP_QUERY_RUN_DIR/compact-build.sha256"
if [ "$NATIVE_T" = 0 ]; then shasum -a 256 "$CACHE/geth" >> "$XAP_QUERY_RUN_DIR/compact-build.sha256"; fi
PREPARE=TestCompactPrepareRegtest
if [ "$ET_FULL" = 1 ]; then PREPARE=TestCompactPrepareETFull; fi
if [ "$ET_SEMI" = 1 ]; then PREPARE=TestCompactPrepareETSemi; fi
if [ "$NATIVE_F" = 1 ]; then PREPARE=TestCompactPrepareNativeF; fi
if [ "$NATIVE_T" = 1 ]; then PREPARE=TestCompactPrepareNativeT; fi
if [ "$ETH_D3" = 1 ]; then PREPARE=TestCompactPrepareNativeTETHD3; fi
if [ "$ETH_SN" = 1 ]; then PREPARE=TestCompactPrepareNativeETHSNT; fi
if [ "$BTC_ETH_FULL_F" = 1 ]; then PREPARE=TestCompactPrepareBTCETHFullF; fi
set -- -test.run "^$PREPARE\$" -test.v -test.timeout 8m
if [ "$SN_MULTI_D3" = 1 ]; then set -- "$@" -xap.sn-multi-d3; fi
if [ "$BTC_BASKET_EXPORT" = 1 ]; then set -- "$@" -xap.btc-basket-export; fi
if [ "$BTC_BASKET" = 1 ]; then set -- "$@" -xap.btc-basket; fi
if [ -n "$BTC_SHARED" ]; then set -- "$@" "-xap.btc-shared-$BTC_SHARED"; fi
"$XAP_QUERY_RUN_DIR/sdk.test" "$@"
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
if [ "$ETH_BTC_ONLY" = 1 ]; then set -- "$@" --sdk-eth-btc-direct; fi
if [ "$SN_MULTI_D3" = 1 ]; then set -- "$@" --sdk-sn-multi-d3; fi
if [ "$SN_M_FIRST" = 1 ]; then set -- "$@" --sdk-sn-m-first; fi
if [ "$BTC_WALLET" = 1 ]; then
 set -- "$@" --sdk-btc-wallet-restore
elif [ "$BTC_BASKET" = 1 ]; then
 set -- "$@" --sdk-btc-basket
fi
if [ -n "$BTC_SHARED" ]; then set -- "$@" "--sdk-btc-shared-$BTC_SHARED"; fi
if [ "$BTC_MIXED_M" = 1 ]; then set -- "$@" --sdk-btc-mixed-m; fi
if [ "$BTC_BASKET_EXPORT" = 1 ]; then set -- "$@" --sdk-btc-basket-export; fi
if [ "$BTC_TARGET" = 1 ]; then set -- "$@" --sdk-btc-target; fi
if [ "$BTC_T_SETTLE" = 1 ]; then set -- "$@" --sdk-btc-t-settle; fi
if [ "$ETH_REG_PRIORITY" = 1 ]; then set -- "$@" --sdk-eth-reg-priority; fi
if [ "$BTC_ETH_FULL_F" = 1 ]; then set -- "$@" --sdk-btc-eth-full-f; fi
if [ "$ET_SEMI" = 1 ]; then set -- "$@" --sdk-et-local-semi; fi
python3 "$WORK/xap-indexer/scripts/satoshinet-regtest.py" "$@"
if [ "$BTC_WALLET" = 1 ]; then
 printf 'Bitcoin wallet restore acceptance log: %s/satoshinet/compact-et.log\n' "$XAP_QUERY_RUN_DIR"
elif [ "$BTC_BASKET" = 1 ]; then
 printf 'Bitcoin basket acceptance log: %s/satoshinet/compact-et.log\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ET_FULL" = 1 ] && [ "$ETH_SN" = 0 ]; then
 printf 'E-F acceptance report: %s/compact-et-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ET_SEMI" = 1 ] && [ "$ETH_SN" = 0 ]; then
 printf 'E-M acceptance report: %s/compact-et-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ET" = 1 ]; then
 printf 'E-T acceptance report: %s/compact-et-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$NATIVE_M" = 1 ]; then
 printf 'Native M acceptance report: %s/compact-native-m-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$NATIVE_F" = 1 ]; then
 printf 'Native F acceptance report: %s/compact-native-f-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$BTC_T_SETTLE" = 1 ]; then
 test -s "$XAP_QUERY_RUN_DIR/compact-btc-t-settle-report.json"
 printf 'Bitcoin per-asset settlement report: %s/compact-btc-t-settle-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$NATIVE_T" = 1 ]; then
 printf 'Native T acceptance report: %s/compact-native-t-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ETH_D3" = 1 ]; then
 printf 'Native T to ETH D3 acceptance report: %s/compact-native-t-eth-d3-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$SN_M_FIRST" = 1 ]; then
 test -s "$XAP_QUERY_RUN_DIR/compact-native-m-first-report.json"
 printf 'Native M first-spend report: %s/compact-native-m-first-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ -n "$BTC_SHARED" ]; then
 test -s "$XAP_QUERY_RUN_DIR/compact-btc-shared-$BTC_SHARED-report.json"
 printf 'Bitcoin shared carrier report: %s/compact-btc-shared-%s-report.json\n' "$XAP_QUERY_RUN_DIR" "$BTC_SHARED"
elif [ "$BTC_MIXED_M" = 1 ]; then
 test -s "$XAP_QUERY_RUN_DIR/compact-btc-mixed-m-report.json"
 printf 'Bitcoin mixed M report: %s/compact-btc-mixed-m-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$BTC_BASKET_EXPORT" = 1 ]; then
 test -s "$XAP_QUERY_RUN_DIR/compact-btc-basket-export-report.json"
 printf 'Bitcoin basket export report: %s/compact-btc-basket-export-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$BTC_TARGET" = 1 ]; then
 test -s "$XAP_QUERY_RUN_DIR/compact-btc-target-report.json"
 printf 'Bitcoin D3 target report: %s/compact-btc-target-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ETH_REG_PRIORITY" = 1 ]; then
 test -s "$XAP_QUERY_RUN_DIR/compact-eth-reg-priority-report.json"
 printf 'Ethereum registration priority report: %s/compact-eth-reg-priority-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$SN_MULTI_D3" = 1 ]; then
 test -s "$XAP_QUERY_RUN_DIR/compact-native-multi-d3-report.json"
 printf 'Native multi-destination acceptance report: %s/compact-native-multi-d3-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ETH_SN" = 1 ] && [ "$ET_FULL" = 1 ]; then
 printf 'Full-private three-chain acceptance report: %s/compact-native-eth-sn-t-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$ETH_SN" = 1 ]; then
 printf 'Native ETH to SN acceptance report: %s/compact-native-eth-sn-t-report.json\n' "$XAP_QUERY_RUN_DIR"
elif [ "$BTC_ETH_FULL_F" = 1 ]; then
 printf 'BTC to ETH F acceptance report: %s/compact-btc-eth-full-f-report.json\n' "$XAP_QUERY_RUN_DIR"
else
 printf 'CompactTx acceptance report: %s/compact-threechain-report.json\n' "$XAP_QUERY_RUN_DIR"
fi
