#!/bin/sh
# Reuse the existing three-chain runner for BTC T/M/F issuance evidence.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
export XAP_SDK_ET=1 XAP_SDK_ET_BTC_PRIVATE_MINTS=1
exec sh "$ROOT/xap-compact-threechain.sh"
