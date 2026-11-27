#!/bin/sh
# PSXT acceptance uses the existing owned three-node XAP runner, not SDK ./... .
set -eu
cd "$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
printf '%s\n' 'PSXT_E2E_START: fixed two-party partial proofs; existing XAP-only node runner'
export XAP_PSXT=1
sh scripts/xap-compact-threechain.sh
