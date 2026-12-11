#!/bin/sh
# Regression of F local lifecycle and the shared native T validation path.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
result=0
printf '\n=== XAP ETH local F ===\n'
if XAP_SDK_ET=1 XAP_SDK_ET_LOCAL_F=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_ETH_LOCAL_F_EXIT=0\n'
else
 code=$?
 printf '\nXAP_ETH_LOCAL_F_EXIT=%s\n' "$code"
 result=1
fi
printf '\n=== XAP ETH to SN native T ===\n'
if sh "$ROOT/xap-eth-sn-t-regtest.sh"; then
 printf '\nXAP_ETH_SN_T_EXIT=0\n'
else
 code=$?
 printf '\nXAP_ETH_SN_T_EXIT=%s\n' "$code"
 result=1
fi
exit "$result"
