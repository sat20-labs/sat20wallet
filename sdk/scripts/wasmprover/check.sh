#!/bin/bash
# From the SDK, run bash scripts/wasmprover/check.sh [testnet|stack [serve]|pwa [review]|gpu [samples]]. Local regtest, or an offline testnet profile.
set -euo pipefail
mode=${1:-cpu}
case "$mode" in
    testnet) [[ $# == 1 ]] || exit 2 ;;
    cpu) variants=(go gc mcl) ;;
    stack)
        [[ $# == 1 || ( $# == 2 && ( "$2" == serve || "$2" == review ) ) ]] || { echo 'usage: check.sh stack [serve|review]' >&2; exit 2; }
        ;;
    pwa)
        [[ ${2:-review} == review && $# -le 2 ]] || { echo 'usage: check.sh pwa [review]' >&2; exit 2; }
        ;;
    g1|gpu)
        samples=${2:-1}
        [[ "$samples" =~ ^[1-9][0-9]*$ ]] || { echo 'expected a positive sample count' >&2; exit 2; }
        variants=("$mode-check")
        for ((i=0; i<samples; i++)); do variants+=("$mode"); done
        ;;
    *) echo 'usage: check.sh [testnet|cpu|g1|gpu|pwa|stack] [GPU samples]' >&2; exit 2 ;;
esac
cd "$(dirname "$0")/../.."
sdk=$(pwd -P)
bench="$sdk/scripts/wasmprover"
prover=$(go list -mod=readonly -m -f '{{.Dir}}' github.com/sat20-labs/xaplib)/research/wasmprover
indexer=$(go list -mod=readonly -m -f '{{.Dir}}' github.com/sat20-labs/xap-indexer)
tmp=$(mktemp -d /private/tmp/xap-wasm-bench.XXXXXXXX)
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
echo "Temporary XAP workspace $tmp"
if [[ "$mode" == testnet ]]; then
    # An offline profile check with no execution RPC, real wallet or activation height.
    cd wallet/xap
    node "$bench/pwa.mjs" "$tmp" "$(printf '%064d' 1)" 25a5cc106eea7138acab33231d7160d69cb777ee0c2c553fcddf5138993e6dd9 '' testnet
    exit
fi
tags=xapnative,xap_plan_chain,xap_account_regtest,xap_rules_20261216
host=xap_wasm_bench,$tags
mod="$tmp/compact-et.sdk.mod"
python3 scripts/xap-compact-et-modfile.py . "$mod"
node - "$tmp" "$sdk" <<'JS'
const [out,sdk]=process.argv.slice(2)
const file=sdk+'/wallet/xap/mf_browser_acceptance_test.go'
const path=sdk+'/scripts/wasmprover/host_test.go'
const fs=require('node:fs')
if (fs.existsSync(file)) throw Error("test overlay would hide an existing file")
const stack=sdk+'/wallet/xap/mf_stack_acceptance_test.go'
if (fs.existsSync(stack)) throw Error("test overlay would hide an existing file")
fs.writeFileSync(out+'/host.json',JSON.stringify({Replace:{[file]:path,[stack]:sdk+'/scripts/wasmprover/stack_test.go'}}))
JS
go list -modfile="$mod" -mod=mod -tags="$host" -overlay="$tmp/host.json" -deps -test ./wallet/xap >/dev/null
go test -p 2 -modfile="$mod" -mod=readonly -tags="$host" -overlay="$tmp/host.json" -c -o "$tmp/xap.test" ./wallet/xap
"$tmp/xap.test" -test.list '^TestWebMF$' | grep -qx TestWebMF

# The node, plugin and test driver use their ordinary database backend.
# Only the two independent indexers select the badger build tag.
if [[ "$mode" == stack ]]; then
    mkdir -m 700 "$tmp/node" "$tmp/l1"
    native="rpctest,wallet_plugin,$tags"
    go build -p 2 -modfile="$mod" -mod=readonly -tags="badger,$tags" -o "$tmp/service" github.com/sat20-labs/xap-indexer/cmd/plan
    go build -p 2 -modfile="$mod" -mod=readonly -tags="$native" -o "$tmp/node/satoshinet" github.com/sat20-labs/satoshinet
    go build -p 2 -modfile="$mod" -mod=readonly -tags="$native" -buildmode=plugin -o "$tmp/node/wallet.so" ./plugin
    (cd "$sdk/../../indexer" && go build -p 2 -mod=readonly -tags badger -o "$tmp/l1/indexer" .)
fi

# All runs use the same web artifacts. No pre-existing wallet data or keys.
(cd "$indexer" && go build -mod=readonly -tags="$tags" -o "$tmp/prepare" ./cmd/plan-params)
"$tmp/prepare" -prepare -layouts "$bench/layouts.json" -dir "$tmp/plan"
pin=$(shasum -a 256 "$tmp/plan/proofs/parameters.json" | cut -d' ' -f1)
[[ "$pin" =~ ^[0-9a-f]{64}$ ]]
if [[ "$mode" == pwa || "$mode" == stack ]]; then
    cd wallet/xap
    deadline=25m
    # Includes the full PWA build and independent node lifecycle.
    if [[ "$mode" == stack ]]; then deadline=45m; fi
    if [[ ${2:-} == serve ]]; then deadline=0; fi
    "$tmp/xap.test" -test.run '^TestWebMF$' -test.v -test.timeout="$deadline" \
        -web.variant=pwa -web.stack="$([[ "$mode" == stack ]] && echo true || echo false)" -web.dir="$tmp" -web.pin="$pin" -web.pwa="${2:-immediate}"
    exit
fi
ln -s "$sdk/wasm/xap_proof_files.go" "$tmp/xap_proof_files.go"
ln -s "$bench/browser.go" "$tmp/browser.go"
ln -s "$prover/mcl.mjs" "$tmp/mcl.mjs"
go run -mod=readonly scripts/xap-wasm-pgo.go > "$tmp/xap.pgo"
build_browser() {
    local version=$1
    shift
    GOOS=js GOARCH=wasm go build -p 2 -mod=readonly -trimpath -pgo="$tmp/xap.pgo" \
        -tags="pwa_wallet,$tags" -ldflags="-s -w -X github.com/sat20-labs/xaplib/txcore.webCatalog=$pin" \
        "$@" -o "$tmp/$version.wasm" "$tmp/browser.go" "$tmp/xap_proof_files.go"
}
if [[ "$mode" == cpu ]]; then
    node "$prover/overlay.mjs" "$tmp"
    build_browser go
    build_browser mcl -overlay="$tmp/prover.json"
else
    # Fetch the pinned browser sources outside the wallet module.
    (cd "$tmp" && go mod download -json github.com/consensys/gnark@v0.16.5 > webgpu.json)
    node - "$tmp" <<'JS'
const fs=require('node:fs'), d=process.argv[2]
const {Dir, Sum}=JSON.parse(fs.readFileSync(d+'/webgpu.json','utf8'))
if(Sum!=='h1:5usqHH6/rjb9nYvm5/97ht2F2cpC0kZXJBn7VtanyGo=') throw Error('wrong gnark WebGPU sources')
fs.symlinkSync(Dir+'/backend/accelerated/webgpu', d+'/webgpu')
JS
    ln -s "$prover/gpu.mjs" "$tmp/gpu.mjs"
    ln -s "$prover/bundle.cjs" "$tmp/bundle.cjs"
    node "$prover/overlay.mjs" "$tmp" webgpu
    build_browser gpu -modfile="$tmp/browser.mod" -overlay="$tmp/prover.json"
fi
# Use only the pinned browser build. run.cjs validates its digest before loading.
npm install --prefix "$tmp/deps" --cache "$tmp/npm-cache" --ignore-scripts --no-fund --no-audit mcl-wasm@2.7.0
shasum -a 256 "$tmp"/*.wasm
cd wallet/xap
for variant in "${variants[@]}"; do
    "$tmp/xap.test" -test.run '^TestWebMF$' -test.v -test.timeout=25m \
        -web.variant="$variant" -web.dir="$tmp" -web.pin="$pin"
done
