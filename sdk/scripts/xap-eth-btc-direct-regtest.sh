#!/bin/sh
# Run each single BTC destination with the same fixtures as the mixed cases.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_F=1 sh "$ROOT/xap-compact-threechain.sh" --eth-btc-direct
XAP_SDK_ETH_SN_NATIVE_T=1 sh "$ROOT/xap-compact-threechain.sh" --eth-btc-direct
XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1 sh "$ROOT/xap-compact-threechain.sh" --eth-btc-direct
