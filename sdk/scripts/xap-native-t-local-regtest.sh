#!/bin/sh
# Real BTC -> SN T arrival followed by normal RPC, pool and miner admission.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
export XAP_SDK_BTC_NATIVE_T=1
# The ordinary spend must work even with the existing D3 registration service enabled.
export XAP_SDK_BTC_NATIVE_T_D3=local
exec sh "$ROOT/xap-compact-threechain.sh"
