#!/bin/sh
# Format only the source files touched by the common native-spend and BTC T lifecycle changes.
set -eu
export PATH="/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin"
SDK="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd -P)"
WORK="$(CDPATH= cd -- "$SDK/../.." && pwd -P)"
gofmt -w "$WORK/satoshinet_dev/blockchain/native_xap_utxo.go" \
 "$WORK/satoshinet_dev/blockchain/utxoviewpoint.go" \
 "$WORK/satoshinet_dev/blockchain/native_xap_btc_m_spend_commit_dev.go" \
 "$WORK/xap-indexer/state/compact_ledger.go" \
 "$SDK/wallet/xap/compact_regtest_setup_test.go" \
 "$SDK/wallet/xap/compact_btc_native_m_regtest_test.go" \
 "$SDK/wallet/xap/compact_btc_native_m2_source_test.go" \
 "$SDK/wallet/xap/bitcoin_paid_mint_transfer_sign.go" \
 "$SDK/wallet/xap/compact_btc_local_t_test.go"
