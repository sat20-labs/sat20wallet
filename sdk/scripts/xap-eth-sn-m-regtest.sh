#!/bin/sh
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
export XAP_SDK_ETH_SN_NATIVE_T=1 XAP_SDK_ET_LOCAL_M=1
exec sh "$ROOT/xap-compact-threechain.sh"
