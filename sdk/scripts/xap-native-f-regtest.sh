#!/bin/sh
# Isolated real BTC -> SN F custody and native F proof regression.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
XAP_SDK_BTC_NATIVE_F=1 sh "$ROOT/xap-compact-threechain.sh"
printf '\nXAP_NATIVE_F_EXIT=0\n'
