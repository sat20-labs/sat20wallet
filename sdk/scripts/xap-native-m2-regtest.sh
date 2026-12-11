#!/bin/sh
# Current explicit-slot M registration and independently validated M -> T.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
export XAP_SDK_BTC_NATIVE_M=1 XAP_SDK_BTC_NATIVE_M2=1
exec sh "$ROOT/xap-compact-threechain.sh"
