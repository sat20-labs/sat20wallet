#!/bin/bash
# From the SDK, run bash scripts/wasmprover/check.sh. Local regtest only.
set -euo pipefail
cd "$(dirname "$0")/../.."
sdk=$(pwd -P)
bench="$sdk/scripts/wasmprover"
prover=$(go list -mod=readonly -m -f '{{.Dir}}' github.com/sat20-labs/xaplib)/research/wasmprover
indexer=$(go list -mod=readonly -m -f '{{.Dir}}' github.com/sat20-labs/xap-indexer)
tmp=$(mktemp -d /private/tmp/xap-wasm-bench.XXXXXXXX)
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
echo "Temporary regtest workspace $tmp"
tags=xapnative,xap_plan_chain,xap_account_regtest,xap_rules_20261216
host=badger,xap_wasm_bench,$tags
mod="$tmp/compact-et.sdk.mod"
python3 scripts/xap-compact-et-modfile.py . "$mod"
node - "$tmp" "$sdk" <<'JS'
const [out,sdk]=process.argv.slice(2)
const file=sdk+'/wallet/xap/mf_browser_acceptance_test.go'
const path=sdk+'/scripts/wasmprover/host_test.go'
const fs=require('node:fs')
if (fs.existsSync(file)) throw Error("test overlay would hide an existing file")
fs.writeFileSync(out+'/host.json',JSON.stringify({Replace:{[file]:path}}))
JS
go list -modfile="$mod" -mod=mod -tags="$host" -overlay="$tmp/host.json" -deps -test ./wallet/xap >/dev/null
go test -p 2 -modfile="$mod" -mod=readonly -tags="$host" -overlay="$tmp/host.json" -c -o "$tmp/xap.test" ./wallet/xap
"$tmp/xap.test" -test.list '^TestWebMF$' | grep -qx TestWebMF

# All runs use the same web artifacts. No pre-existing wallet data or keys.
(cd "$indexer" && go build -mod=readonly -tags="$tags" -o "$tmp/prepare" ./cmd/plan-params)
"$tmp/prepare" -prepare -layouts "$bench/layouts.json" -dir "$tmp/plan"
pin=$(shasum -a 256 "$tmp/plan/proofs/parameters.json" | cut -d' ' -f1)
[[ "$pin" =~ ^[0-9a-f]{64}$ ]]
ln -s "$sdk/wasm/xap_proof_files.go" "$tmp/xap_proof_files.go"
ln -s "$bench/browser.go" "$tmp/browser.go"
ln -s "$prover/mcl.mjs" "$tmp/mcl.mjs"
go run -mod=readonly scripts/xap-wasm-pgo.go > "$tmp/xap.pgo"
node "$prover/overlay.mjs" "$tmp"
build_browser() {
    local version=$1
    shift
    GOOS=js GOARCH=wasm go build -p 2 -mod=readonly -trimpath -pgo="$tmp/xap.pgo" \
        -tags="pwa_wallet,$tags" -ldflags="-s -w -X github.com/sat20-labs/xaplib/txcore.webCatalog=$pin" \
        "$@" -o "$tmp/$version.wasm" "$tmp/browser.go" "$tmp/xap_proof_files.go"
}
build_browser go
build_browser mcl -overlay="$tmp/prover.json"
# Use only the pinned browser build. run.cjs validates its digest before loading.
npm install --prefix "$tmp/deps" --cache "$tmp/npm-cache" --ignore-scripts --no-fund --no-audit mcl-wasm@2.7.0
shasum -a 256 "$tmp/go.wasm" "$tmp/mcl.wasm"
cd wallet/xap
for variant in go gc mcl; do
    "$tmp/xap.test" -test.run '^TestWebMF$' -test.v -test.timeout=25m \
        -web.variant="$variant" -web.dir="$tmp" -web.pin="$pin"
done
