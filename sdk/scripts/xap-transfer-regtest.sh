#!/bin/sh
# Run the XAP transfer and fee-pool scenarios with a disposable SDK module.
set -eu

cd "$(dirname "$0")/.."
tmp=$(mktemp -d /tmp/xap-transfer.XXXXXXXX)
mod="$tmp/compact-et.sdk.mod"
trap 'rm -f "$mod" "$tmp/compact-et.sdk.sum" && rmdir "$tmp"' EXIT
python3 scripts/xap-compact-et-modfile.py . "$mod"

base=badger,xapnative,xap_plan_chain,xap_account_regtest
tags="$base,xap_rules_20261216"
go list -modfile="$mod" -mod=mod -tags="$tags" -deps -test ./wallet/xap >/dev/null

# Both groups use the same opcodes. The withdrawal fixture pins the original
# fee schedule while the mixed transfer exercises the four-tier schedule.
go test -modfile="$mod" -mod=readonly -tags="$tags" -count=1 -v -timeout=15m \
    -run '^TestAccount(Cross|PlanExport|PlanETHOutputs)$' ./wallet/xap
go test -modfile="$mod" -mod=readonly -tags="$base" -count=1 -v -timeout=15m \
    -run '^TestAccountPlanFeeDraft$' ./wallet/xap
