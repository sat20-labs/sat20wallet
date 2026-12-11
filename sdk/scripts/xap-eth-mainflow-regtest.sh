#!/bin/sh
# Run the existing isolated three-host fixtures with the current SDK/node graph.
# Keep each scenario independent, report every exit status, and do not stop at
# the first failing tier.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
result=0
printf '\n=== XAP ETH local T ===\n'
if XAP_SDK_ET=1 XAP_SDK_ET_LOCAL_T=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_ETH_LOCAL_T_EXIT=0\n'
else
 code=$?
 printf '\nXAP_ETH_LOCAL_T_EXIT=%s\n' "$code"
 result=1
fi
printf '\n=== XAP ETH local M ===\n'
if XAP_SDK_ET=1 XAP_SDK_ET_LOCAL_M=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_ETH_LOCAL_M_EXIT=0\n'
else
 code=$?
 printf '\nXAP_ETH_LOCAL_M_EXIT=%s\n' "$code"
 result=1
fi
printf '\n=== XAP ETH local F ===\n'
if XAP_SDK_ET=1 XAP_SDK_ET_LOCAL_F=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_ETH_LOCAL_F_EXIT=0\n'
else
 code=$?
 printf '\nXAP_ETH_LOCAL_F_EXIT=%s\n' "$code"
 result=1
fi
printf '\n=== XAP ETH to SatoshiNet native T ===\n'
if XAP_SDK_ETH_SN_NATIVE_T=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_ETH_SN_NATIVE_T_EXIT=0\n'
else
 code=$?
 printf '\nXAP_ETH_SN_NATIVE_T_EXIT=%s\n' "$code"
 result=1
fi
exit "$result"
