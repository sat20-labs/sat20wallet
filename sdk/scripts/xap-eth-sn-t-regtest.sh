#!/bin/sh
# Reuse the isolated three-host runner for the remaining ETH -> SN T case.
# The full ETH T/M/F batch remains available for final regression.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
printf '\n=== XAP ETH to SatoshiNet native T ===\n'
export XAP_SDK_ETH_SN_NATIVE_T=1
exec sh "$ROOT/xap-compact-threechain.sh"
