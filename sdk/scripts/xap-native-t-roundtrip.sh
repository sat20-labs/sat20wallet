#!/bin/sh
# Exercise the owned BTC -> native SatoshiNet T -> BTC D3 -> BTC spend fixture.
# The underlying runner builds the actual XAP development node, SDK and indexer.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
export XAP_SDK_BTC_NATIVE_T=1
export XAP_SDK_BTC_NATIVE_T_D3=fresh
exec sh "$ROOT/xap-compact-threechain.sh"
