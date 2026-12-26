#!/bin/bash
# Local account and basket acceptance. No arguments selects the full business flows.
# Optional arguments are exact test names without the TestAccount prefix.
# Use PlanTestnet alone to exercise the offline testnet wallet profile.
set -euo pipefail
cd "$(dirname "$0")/.."
suite=(
  "PlanDeployment PlanIssuance PlanMintLimits PlanMints PlanRune PlanFunding PlanStatement PlanSupply PlanShared PlanETHOutputs BTCRegtestBoundaries BTCRegtestIssuance"
  "Cross PlanChain PlanExport PlanRoundTrip PlanTargetReplay PlanHistoricalCut PlanFeeDraft PlanRecovery PlanETHFork PlanProcesses"
  "PlanNativeBlock PlanNativeFunds PlanNativeHistory PlanNativePayment PlanNativeExit PlanMixedFee"
  "BasketBTC BasketETH BasketMint BasketNative BasketFull BasketDebit Universal UniversalDefault"
  "PlanNativeBasket PlanNativeSplit PlanNativeM PlanNativeJoin PlanNativeMFees PlanNativeC PlanNativeF PlanNativeOrder PlanMarket CrossC"
)
selected=" $* "
if [[ "$selected" == " PlanTestnet " ]]; then
  suite=("PlanTestnet")
fi
for name in "$@"; do
  if [[ ! "$name" =~ ^[A-Za-z0-9]+$ || " ${suite[*]} " != *" $name "* ]]; then
    echo "Unknown account E2E case: $name" >&2
    exit 2
  fi
done

tmp=$(mktemp -d /tmp/xap-plan-chain.XXXXXXXX)
trap 'rm -f "$tmp/compact-et.sdk.mod" "$tmp/compact-et.sdk.sum" "$tmp/xap.test" "$tmp/xap-indexer" "$tmp/plan-service" && rmdir "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
echo "Account E2E $tmp"
tags=xapnative,xap_plan_chain,xap_account_regtest,xap_rules_20261216
mod="$tmp/compact-et.sdk.mod"
python3 scripts/xap-compact-et-modfile.py . "$mod"
target=./wallet/xap
if [[ "$selected" == " PlanTestnet " ]]; then
  # Only the wallet and its normal verifier. The regtest fixtures import
  # the standalone indexer and older EVM, which use separate Geth versions.
  tags+=,xap_testnet
  target=wallet/xap/account_plan_testnet_test.go
fi
packages=("$target")
service=""
if [[ $# = 0 || "$selected" = *" PlanProcesses "* ]]; then
  service=github.com/sat20-labs/xap-indexer/cmd/plan
  packages+=("$service")
fi
indexer=""
if [[ $# = 0 || "$selected" = *" BTCRegtest"* ]]; then
  indexer=github.com/sat20-labs/xap-indexer
  packages+=("$indexer")
fi
go list -modfile="$mod" -mod=mod -tags="$tags" -deps -test "${packages[@]}" >/dev/null
if [[ -n "$indexer" || -n "$service" ]]; then
  go list -modfile="$mod" -mod=mod -tags="badger,$tags" -deps "${packages[@]:1}" >/dev/null
fi
go test -p 2 -modfile="$mod" -mod=readonly -tags="$tags" -c -o "$tmp/xap.test" "$target"
if [[ -n "$indexer" ]]; then
  echo "Building XAP Indexer with the SDK module graph"
  go build -p 2 -modfile="$mod" -mod=readonly -tags="badger,$tags" -o "$tmp/xap-indexer" "$indexer"
fi
if [[ -n "$service" ]]; then
  go build -p 2 -modfile="$mod" -mod=readonly -tags="badger,$tags" -o "$tmp/plan-service" "$service"
fi
cd wallet/xap
cases=$("$tmp/xap.test" -test.list '^TestAccount')
options=(-test.v -test.timeout=240m)
if [[ "$selected" != " PlanTestnet " ]]; then
  options+=(-xap.liveindex="$tmp/xap-indexer" -xap.plan-service="$tmp/plan-service")
fi
result=0
for i in "${!suite[@]}"; do
  names=()
  for name in ${suite[i]}; do
    # Precision and size boundaries use the module tests by default.
    # The old Core policy comparison remains available by exact name.
    # The full-size offline setup has its own acceptance run.
    if [[ $# = 0 && ( "$name" = BTCRegtestBoundaries || "$name" = UniversalDefault ) ]]; then
      continue
    fi
    if [[ $# = 0 || "$selected" = *" $name "* ]]; then
      if ! grep -qx "TestAccount$name" <<<"$cases"; then
        echo "Missing TestAccount$name" >&2
        exit 1
      fi
      names+=("$name")
    fi
  done
  (( ${#names[@]} )) || continue
  printf 'Group %d %d SDK E2E\n' "$((i+1))" "${#names[@]}"
  pattern=$(IFS='|'; echo "^TestAccount(${names[*]})$")
  # Run all independent fixtures, preserving the test binary's exit status.
  # A skipped subcase, missing terminal line or zero matches is incomplete.
  if ! "$tmp/xap.test" "${options[@]}" -test.run "$pattern" 2>&1 |
    awk -v expected="${names[*]}" '
      BEGIN { n = split(expected, names, " "); for (i=1; i<=n; i++) required["TestAccount" names[i]] = 1 }
      { print; fflush() }
      /^[[:space:]]*--- (FAIL|SKIP):/ { bad = 1 }
      /^--- PASS: TestAccount/ { if ($3 !~ /\//) { passed[$3]++; count++ } }
      END {
        for (name in required) if (passed[name] != 1) {
          print "Missing single PASS for " name
          bad = 1
        }
        print "Passed", count+0, "of", n, "required top-level cases"
        if (bad) exit 1
      }'
  then
    result=1
  fi
  echo "End group $((i+1))"
done
exit "$result"
