#!/bin/sh
# Exercise the wallet's ordinary registration against the pinned BTC M source.
set -eu
ROOT="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)"
XAP_SDK_BTC_NATIVE_M=1 exec sh "$ROOT/xap-compact-threechain.sh"
