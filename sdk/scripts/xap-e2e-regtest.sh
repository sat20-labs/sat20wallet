#!/bin/sh
# Run the current Compact XAP acceptance groups in their owned environments.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
result=0
run_group() {
 label="$1"
 shift
 printf '\n=== %s ===\n' "$label"
 if "$@"; then
  printf 'XAP_E2E_GROUP %s 0\n' "$label"
 else
  printf 'XAP_E2E_GROUP %s %s\n' "$label" "$?"
  result=1
 fi
}
for group in \
 xap-native-multi-d3-regtest.sh \
 xap-native-t-local-regtest.sh \
 xap-native-t-m-mainflow-regtest.sh \
 xap-native-f-regtest.sh \
 xap-btc-private-mint-regtest.sh \
 xap-eth-local-mainflow-regtest.sh \
 xap-eth-sn-t-regtest.sh \
 xap-eth-sn-m-regtest.sh \
 xap-eth-sn-f-regtest.sh
do
 run_group "$group" sh "$ROOT/$group"
done
run_group eth-btc-direct-F env XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_F=1 sh "$ROOT/xap-compact-threechain.sh" --eth-btc-direct
run_group eth-btc-direct-T env XAP_SDK_ETH_SN_NATIVE_T=1 sh "$ROOT/xap-compact-threechain.sh" --eth-btc-direct
run_group eth-btc-direct-M env XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1 sh "$ROOT/xap-compact-threechain.sh" --eth-btc-direct
printf '\nXAP_E2E_EXIT=%s\n' "$result"
exit "$result"
