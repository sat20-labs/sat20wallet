#!/bin/sh
# Exercise issuance combinations and deployment boundaries on real hosts.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
export XAP_DEPLOYMENT=1
XAP_DEPLOYMENT_BOUNDARY=0 sh "$ROOT/xap-compact-threechain.sh"
XAP_DEPLOYMENT_BOUNDARY=1 exec sh "$ROOT/xap-compact-threechain.sh"
