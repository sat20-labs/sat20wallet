#!/bin/sh
set -eu
trap 'code=$?; printf "\nG19_BTC_SN_REGTEST_EXIT=%s\n" "$code"' EXIT
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/../wallet/xap" && pwd -P)"
SDKROOT="$(CDPATH= cd -- "$ROOT/../.." && pwd -P)"
WORK="$(CDPATH= cd -- "$ROOT/../../../.." && pwd -P)"
# Reuse the existing owned-network runner. It loads pinned parameters read-only,
# creates fresh /tmp data, and stops only its own nodes on success or failure.
export XAP_SDK_G19_BTC_SN=1
sh "$SDKROOT/scripts/xap-bitcoin-satoshinet-regtest.sh"
printf '\nG19 private Bitcoin/SatoshiNet network acceptance complete.\n'
