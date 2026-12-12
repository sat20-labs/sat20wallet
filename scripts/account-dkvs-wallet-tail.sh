#!/bin/bash
# Retry only the SDK wallet package after test fixture corrections.
set -eu
umask 077
cd "$(dirname "$0")/../sdk"
shared_cases=(
  TestRealSatoshiNetTemplateLimitOrder:TestSDKTemplateContractSharedNetwork/TemplateLimitOrder
  TestTemplateLimitRefundBuy:TestSDKTemplateContractSharedNetwork/TemplateLimitRefundBuy
  TestRealSatoshiNetTemplateAMMMultiLiquidity:TestSDKTemplateContractSharedNetwork/TemplateAMMMultiLiquidity
  TestRealSatoshiNetTemplateExchangeGasForSatoshiAndClose:TestSDKTemplateContractSharedNetwork/TemplateExchangeGasForSatoshiAndClose
  TestTemplateAutopayPaysAndCloses:TestSDKTemplateContractSharedNetwork/TemplateAutopayPaysAndCloses
  TestTemplateLimitOrderAssetMatrix:TestSDKTemplateContractSharedNetwork/TemplateLimitOrderAssetMatrix
  TestTemplateAMMAssetMatrix:TestSDKTemplateContractSharedNetwork/TemplateAMMAssetMatrix
  TestRealSatoshiNetAgentPredictionTenBettors:TestSDKAgentPredictionSharedNetworkGroup/TenBettors
  TestRealSatoshiNetAgentPredictionPayoutByShare:TestSDKAgentPredictionSharedNetworkGroup/PayoutByShare
  TestSDKAccountReviewSharedNetworkPilot:TestSDKAccountNoPluginRecoverySharedNetworkGroup/ReviewLifecycleRestoreAndActivation
  TestSDKDKVSNoPluginSharedNetworkGroup:TestSDKAccountNoPluginRecoverySharedNetworkGroup/DKVSReplicaAndLocalRecovery
  TestSDKAccountReviewLifecycle:TestSDKAccountNoPluginRecoverySharedNetworkGroup/ReviewLifecycleRestoreAndActivation/ReviewLifecycle
  TestSDKAccountReviewRestoreValidation:TestSDKAccountNoPluginRecoverySharedNetworkGroup/ReviewLifecycleRestoreAndActivation/ReviewRestoreValidation
  TestSDKAccountReviewActivationWithoutPrebinding:TestSDKAccountNoPluginRecoverySharedNetworkGroup/ReviewLifecycleRestoreAndActivation/ReviewActivationWithoutPrebinding
  TestSDKAccountActivationRetry:TestSDKAccountNoPluginRecoverySharedNetworkGroup/ActivationRetry
  TestSDKAccountBackupKeyRecreatedFromRoot:TestSDKAccountNoPluginRecoverySharedNetworkGroup/BackupKeyRecreatedFromRoot
  TestSDKAccountDKVSSyncGate:TestSDKAccountNoPluginRecoverySharedNetworkGroup/DKVSSyncGate
  TestSDKDKVSModuleLocal:TestSDKAccountNoPluginRecoverySharedNetworkGroup/DKVSReplicaAndLocalRecovery/ModuleLocal
  TestSDKDKVSActiveMailbox:TestSDKDKVSPaidMailboxReleaseSharedNetworkGroup/ActiveMailbox
  TestSDKDKVSReleaseReviewNetwork:TestSDKDKVSPaidMailboxReleaseSharedNetworkGroup/ReleaseReviewNetwork
  TestSDKAccountReview:TestSDKUIFlows/AccountReview
  TestSDKSmartContractsAdditional:TestSDKSmartContractsReviewSharedNetworkGroup/Additional
  TestSDKSmartContractsTemplates:TestSDKSmartContractsTemplateReviewSharedNetworkGroup/Templates
  TestSDKSmartContractTemplateReleaseEscrow:TestSDKSmartContractsTemplateReviewSharedNetworkGroup/TemplateReleaseEscrow
  TestSDKSmartContractReleaseAssetValidation:TestSDKSmartContractsTemplateReviewSharedNetworkGroup/ReleaseAssetValidation
  TestRealSatoshiNetEVMSignedAssetVault:TestSDKEVMSharedNetworkGroup/SignedAssetVault
  TestRealSatoshiNetEVMAssetApps:TestSDKEVMSharedNetworkGroup/AssetApps
  TestRealSatoshiNetEVMStandardApps:TestSDKEVMSharedNetworkGroup/StandardApps
  TestRealSatoshiNetEVMAMMDefaultInvoke:TestSDKEVMSharedNetworkGroup/AMMDefaultInvoke
  TestRealSatoshiNetEVMAMMGasAsset:TestSDKEVMSharedNetworkGroup/AMMGasAsset
  TestRealSatoshiNetEVMInternalERC20:TestSDKEVMSharedNetworkGroup/InternalERC20
)
SKIP_PATTERN='^(TestSDKCoreModulesConnectedE2E|TestSDKCoreModulesValidation'
for entry in "${shared_cases[@]}"; do
  SKIP_PATTERN+="|${entry%%:*}"
done
SKIP_PATTERN+=')$'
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
root="$(cd .. && pwd -P)/.cache/script-logs/test-runs/account-dkvs-release-continuation"
mkdir -p "$root"
user_dir="$(cd ../.. && cd .. && pwd -P)"
logs="$user_dir/mcp/local_access/.cache/command-jobs"
skip=$(/usr/bin/python3 - "$logs" "$root" "$SKIP_PATTERN" <<'PY_PLAN'
import json,sys,re
from pathlib import Path
base,root=map(Path,sys.argv[1:3])
def read(j):
  for line in (base/j/"output.log").open():
    try: yield json.loads(line)
    except ValueError: continue
old=list(read("71764d75-4cc2-40b0-80ab-7b4c602b5c4b"))
new=list(read("f82cbc7c-4395-4361-b921-156193f72bf1"))
def roots(events):
  return {e["Test"]:e["Action"] for e in events if e.get("Test") and "/" not in e["Test"] and e["Action"] in ("pass","skip","fail")}
assert any("panic: test timed out after 50m" in e.get("Output","") for e in new)
assert not any(e.get("Test") and e["Action"]=="fail" for e in new)
expected=roots(old); current=roots(new)
assert current.keys() <= expected.keys()
assert all(current.get(k)=="pass" for k,v in expected.items() if v=="fail")
todo=[k for k in expected if k not in current and not re.search(sys.argv[3],k)]
assert len(todo)>0 and all(re.fullmatch(r"(Test|Example)[A-Za-z0-9_]+", t) for t in todo)
(root/"wallet-tail.tests").write_text("\n".join(todo)+"\n")
# No -run filter: several historical evidence tests regard their literal
# presence in test.run as an explicit opt-in. Preserve native defaults.
assert all(re.fullmatch(r"(Test|Example)[A-Za-z0-9_]+", t) for t in current)
print(sys.argv[3] + "|^(" + "|".join(current) + ")$")
PY_PLAN
)
"${safe_env[@]}" /usr/local/go/bin/go test -mod=readonly -list . ./wallet > "$root/wallet-tail.list"
/usr/bin/python3 - "$root/wallet-tail.list" "$skip" <<'PY_LIST' > "$root/wallet-tail.list.sorted"
import re,sys
roots=open(sys.argv[1]).read().splitlines()
print("\n".join(sorted(x for x in roots if re.fullmatch(r"(Test|Example)[A-Za-z0-9_]+",x) and not re.search(sys.argv[2],x))))
PY_LIST
sort "$root/wallet-tail.tests" > "$root/wallet-tail.tests.sorted"
cmp "$root/wallet-tail.list.sorted" "$root/wallet-tail.tests.sorted" >/dev/null
printf 'wallet-tail root_count=%s\n' "$(wc -l < "$root/wallet-tail.tests" | tr -d ' ')"
exec "${safe_env[@]}" /usr/local/go/bin/go test -mod=readonly -json -p=1 -parallel=1 -count=1 -timeout=35m -skip "$skip" ./wallet
