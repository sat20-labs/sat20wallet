#!/bin/sh
# Independent, owned regtest runs. M2 exercises native BTC M arrival and M->T;
# F exercises native BTC F arrival and its existing native move fixture.
# The underlying runner keeps the network, database and setup isolated.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
result=0
printf '\n=== XAP native M2 ===\n'
if XAP_SDK_BTC_NATIVE_M=1 XAP_SDK_BTC_NATIVE_M2=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_NATIVE_M2_EXIT=0\n'
else
 code=$?
 printf '\nXAP_NATIVE_M2_EXIT=%s\n' "$code"
 result=1
fi
printf '\n=== XAP native F ===\n'
if XAP_SDK_BTC_NATIVE_F=1 sh "$ROOT/xap-compact-threechain.sh"; then
 printf '\nXAP_NATIVE_F_EXIT=0\n'
else
 code=$?
 printf '\nXAP_NATIVE_F_EXIT=%s\n' "$code"
 result=1
fi
exit "$result"
