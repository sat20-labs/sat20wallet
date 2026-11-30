#!/bin/bash
# Run the isolated SDK, Transcend and PWA gates on one stable source candidate.
set -euo pipefail
umask 077
here="$(cd "$(dirname "$0")" && pwd -P)"
wallet="$(cd "$here/.." && pwd -P)"
project="$(cd "$wallet/.." && pwd -P)"
user_dir="$(cd "$project/.." && pwd -P)"
corebin="$project/xap-indexer/data/cache/bitcoin-download/bitcoin-31.0/bin"
export PATH="$corebin:/usr/local/go/bin:/usr/local/bin:$PATH"
root="$wallet/.cache/script-logs/test-runs/account-dkvs-stable-candidate"
mkdir -p "$root"

if [[ "${1:-}" == "--stages" ]]; then
  run="$2"
  stage() { printf '%s %s\n' "$1" "$(date -u '+%FT%TZ')" >> "$root/$run.stages"; }
safe_env=(env
  -u SAT20WALLET_RUN_LIVE_NETWORK_TESTS -u SAT20WALLET_LEGACY_INTEGRATION -u SAT20WALLET_CONTRACT_TESTNET
  -u SAT20_LIVE_CHANNEL_HEARTBEAT -u SAT20WALLET_CORE_E2E_CONFIG -u SAT20WALLET_CORE_E2E_CHILD_RUN
  -u SAT20WALLET_E2E_ARTIFACTS -u SAT20_REAL_L1_INDEXER -u SAT20_REAL_ESPLORA
  -u SAT20_REAL_SATOSHINET_ATTACH -u SAT20_REAL_SATOSHINET_PORT_BASE -u SAT20_REAL_REGTEST_RUNTIME
  -u SAT20_REAL_SDK_WALLET_DIR -u SAT20_REAL_TEST_WALLETS -u SAT20_REAL_RECOVERY_FIXTURES
  -u SAT20_REAL_BITCOIN_CLI -u SAT20_REAL_BITCOIN_DATADIR -u SAT20_REAL_BITCOIN_RPC_PORT
  -u SAT20_REAL_RGB_CROSS_LAYER -u SAT20_E2E_LOCAL_REAL -u SAT20_ACCOUNT_UI_CONFIG
  -u SAT20_ACCOUNT_UI_FIXTURE -u GOFLAGS -u GOOS
  -u GOARCH -u RGB11_HISTORY_ORACLE_DIR -u RGB11_REGTEST_BITCOIN_CLI
  -u RGB11_REGTEST_COMPOSE_DIR -u RGB11_REGTEST_EVIDENCE_DIR -u RGB11_REGTEST_SCHEMA
  -u SAT20WALLET_CONTRACT_TESTNET_DB -u SAT20WALLET_CONTRACT_TESTNET_MNEMONIC -u SAT20WALLET_AUTOPAY_DEPLOY_LIVE
  -u SAT20WALLET_AUTOPAY_DEPLOY_OPERATOR_ONLY -u SAT20WALLET_AUTOPAY_GAS_FUNDING -u SAT20WALLET_AUTOPAY_GAS_FUND_LIVE
  -u SAT20WALLET_EVM_CLOSE_LIVE -u SAT20WALLET_FAUCET_DEPLOY_LIVE -u SAT20WALLET_FAUCET_URL
  -u SAT20_TEST_MNEMONIC -u SAT20_REMOTE_RECOVERY_READONLY -u SAT20_ACCOUNT_DIAG_SNAPSHOT
  -u SAT20_ACCOUNT_DIAG_ACCOUNT_ID -u SAT20_RGB_DIAGNOSTIC_DIR -u SAT20_PWA_ISOLATION_SHARED_FIXTURE
  -u SAT20_PWA_SKIP_GUARD_CHILD -u SAT20_PWA_DKVS_AB_CHILD -u SAT20_PWA_DKVS_AB_SHARED
  -u SAT20_PWA_DKVS_AB_ARTIFACT_DIR
  -u SAT20_PWA_COMPLETE_POS_GROUP -u SAT20_PWA_DIAGNOSTIC -u SAT20_PWA_E2E_CASES
  -u SAT20_PWA_E2E_PORT -u SAT20_PWA_E2E_WASM -u SAT20_PWA_E2E_WASM_RUNTIME
  -u SAT20_PWA_RELEASE_CONTINUE -u SAT20_PWA_RGB_CASE -u SAT20_PWA_AUTOPAY_REVIEW
  -u SAT20_BROWSER_EXECUTABLE -u SAT20_TEST_IGNORE_INTERRUPT -u SAT20_TEST_LATE_OWNER
  -u SAT20_SP_EVIDENCE_DIR -u SAT20_REAL_PWA_EXISTING_URL -u SAT20_REAL_PWA_SDK_CASES
  -u SAT20_REAL_PWA_USAGE_CASE -u SATOSHINET_POS_CHECKING_INTERVAL -u SATOSHINET_POS_MINER_INTERVAL
  -u SATOSHINET_POS_PREWARNING_INTERVAL -u SATOSHINET_RPCTEST_POS_V2_HEIGHT)
  manifest() {
    /usr/bin/python3 - "$project" <<'PY_MANIFEST'
import hashlib, pathlib, subprocess, sys
base=pathlib.Path(sys.argv[1])
omit={"pwa/generated/wasm-integrity.ts","pwa/public/integrity-manifest.json","pwa/public/version.json"}
extensions={".go",".mod",".sum",".s",".c",".h",".rs",".toml",".proto",".sol",".vue",".js",".ts",".mts",".mjs",".cjs",".json",".yaml",".yml",".sh",".py",".wasm",".a",".css",".html",".scss"}
for name in ("sat20wallet","transcend","satoshinet","indexer","rgb11"):
    repo=base/name
    files=subprocess.check_output(["git","-C",str(repo),"ls-files","--cached","--others","--exclude-standard","-z"]).decode().split("\0")
    for relative in sorted(set(files)):
        if name=="sat20wallet" and (relative.startswith("scripts/account-dkvs-") or relative in omit):
            continue
        file=repo/relative
        if file.is_file() and file.suffix in extensions:
            print(hashlib.sha256(file.read_bytes()).hexdigest(),name+"/"+relative)
PY_MANIFEST
  }
  check_candidate() {
    local stage_name="$1"
    manifest > "$root/$run.$stage_name.sources"
    if ! cmp -s "$root/$run.start.sources" "$root/$run.$stage_name.sources"; then
      stage "candidate-drift:$stage_name"
      diff -u "$root/$run.start.sources" "$root/$run.$stage_name.sources" > "$root/$run.$stage_name.drift" || true
      exit 3
    fi
  }
  manifest > "$root/$run.start.sources"
  stage sdk-start
  set +e
  /bin/bash "$wallet/scripts/sat20wallet-sdk-native.sh"
  rc=$?
  set -e
  stage "sdk-exit=$rc"
  (( rc == 0 )) || exit "$rc"
  check_candidate after-sdk
  stage transcend-start
  set +e
  /bin/bash "$project/transcend/scripts/transcend-native.sh"
  rc=$?
  set -e
  stage "transcend-exit=$rc"
  (( rc == 0 )) || exit "$rc"
  check_candidate after-transcend
  stage pwa-start
  set +e
  "${safe_env[@]}" /usr/local/bin/npm --prefix "$wallet/pwa" run verify:release-gate > "$root/$run.pwa.log" 2>&1
  rc=$?
  set -e
  stage "pwa-exit=$rc"
  (( rc == 0 )) || exit "$rc"
  check_candidate after-pwa
  stage all-passed
fi
[[ "$#" -eq 0 ]] || exit 2
run="$(date -u +%Y%m%dT%H%M%SZ)-$$"
status="$root/$run.status"
log="$root/$run.log"
start_epoch="$(date +%s)"
start_at="$(date +%Y-%m-%dT%H:%M:%S%z)"
printf '%s\n' "$run" > "$root/latest.run"
printf 'state=RUNNING\nrun_id=%s\nlog_file=%s\n' "$run" "$log" > "$status"
cp "$status" "$root/latest.status"
supervisor="$user_dir/mcp/local_access/scripts/commands/test-run-supervisor.sh"
/usr/bin/nohup /bin/zsh "$supervisor" "$status" "$root/$run.tail" "$root/latest.status" "$root/latest.tail" "$root/latest.run" "$root/.latest.lock" "$run" "account-dkvs-release" "sdk-transcend-pwa" "$wallet" 45000000 "$start_at" "$start_epoch" "$log" -- /bin/bash "$here/account-dkvs-release-continuation.sh" --stages "$run" </dev/null >/dev/null 2>&1 &
printf 'run_id=%s\nsupervisor_pid=%s\nstatus_file=%s\nlog_file=%s\n' "$run" "$!" "$status" "$log"
