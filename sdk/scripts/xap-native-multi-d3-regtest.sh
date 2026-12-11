#!/bin/sh
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
exec sh "$ROOT/xap-compact-threechain.sh" --sn-multi-d3
