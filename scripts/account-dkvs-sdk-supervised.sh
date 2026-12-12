#!/bin/sh
# Office Mac SDK acceptance launcher. Reuse the installed Bitcoin Core test tools.
set -eu
here=$(CDPATH= cd -- "$(dirname "$0")" && pwd -P)
if ! command -v bitcoind >/dev/null 2>&1; then
  corebin="$here/../../xap-indexer/data/cache/bitcoin-download/bitcoin-31.0/bin"
  test -x "$corebin/bitcoind"
  PATH="$corebin:$PATH"
fi
export PATH="/usr/local/go/bin:$PATH"
exec /bin/zsh "$here/sat20wallet-sdk-test-launch.sh" all
