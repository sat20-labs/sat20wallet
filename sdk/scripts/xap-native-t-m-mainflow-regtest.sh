#!/bin/sh
# Current wire/profile only. Do not select the retired M2 h35/FF route.
# Verify the M registration path, the new SDK T signer and common UTXO
# transition on the BTC round trip, and T registration/export to ETH.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
result=0
printf '\n=== XAP native M registration ===\n'
if XAP_SDK_BTC_NATIVE_M=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_NATIVE_M_EXIT=0\n'
else
 code=$?
 printf '\nXAP_NATIVE_M_EXIT=%s\n' "$code"
 result=1
fi
printf '\n=== XAP native T BTC roundtrip (current SDK signer) ===\n'
if sh "$ROOT/xap-native-t-roundtrip.sh"; then
 printf '\nXAP_NATIVE_T_EXIT=0\n'
else
 code=$?
 printf '\nXAP_NATIVE_T_EXIT=%s\n' "$code"
 result=1
fi
printf '\n=== XAP native T export to ETH ===\n'
if XAP_SDK_NATIVE_T_ETH_D3=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_NATIVE_T_ETH_D3_EXIT=0\n'
else
 code=$?
 printf '\nXAP_NATIVE_T_ETH_D3_EXIT=%s\n' "$code"
 result=1
fi
exit "$result"
