#!/bin/sh
# Isolated real BTC -> SatoshiNet stock-registration -> ETH F1 spend baseline.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
XAP_SDK_BTC_ETH_FULL_F=1 sh "$ROOT/xap-compact-threechain.sh"
printf '\nXAP_BTC_ETH_FULL_F_EXIT=0\n'
