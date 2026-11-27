#!/bin/sh
set -eu
trap 'code=$?; printf "\nG19_REAL_ETHEREUM_EXIT=%s\n" "$code"' EXIT
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/../wallet/xap" && pwd -P)"
SDKROOT="$(CDPATH= cd -- "$ROOT/../.." && pwd -P)"
WORK="$(CDPATH= cd -- "$ROOT/../../../.." && pwd -P)"
export XAP_SDK_G19_BTC_SN=1
export XAP_SDK_G19_ETHEREUM=1
export XAP_SDK_CONTINUOUS_MANAGER=1
sh "$SDKROOT/scripts/xap-bitcoin-satoshinet-regtest.sh"
printf '\nActual three-node private acceptance complete: wallet SDK ETH signatures, autonomous manager catch-up/private-send/reorg/restart; trusted regtest nodes, no production Beacon claim.\n'
