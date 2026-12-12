package wallet

import (
	"fmt"
	"testing"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

// This is only the generic authenticated-handoff boundary; actual deposit
// materialization and proof validation have separate consensus fixtures.
func TestPublicContractInvokeBindsAuthenticatedHandoff(t *testing.T) {
	pool := precisionSeparationRuntime(t)
	tx := wire.NewMsgTx(2)
	tx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	outpoint := fmt.Sprintf("%s:0", tx.TxID())
	output := indexer.NewTxOutput(1000)
	output.OutPointStr = outpoint
	param, err := (&InvokeParam{Action: INVOKE_API_DEPOSIT}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	invoke := &InvokeTx{Tx: tx, TxOutput: output, Address: pool.ChannelAddr, Invoker: "beneficiary",
		InvokeParam: &sindexer.ContractInvokeData{ContractPath: pool.URL(), InvokeParam: param}}
	invoke.authenticatedAssetInput = &authenticatedContractInput{
		protocol: pool.AssetName.Protocol, contractURL: pool.URL(), recipient: invoke.Invoker, outpoint: outpoint,
		invokeParam: string(param), output: output,
	}
	if err := pool.CheckInvokeTx(invoke); err != nil {
		t.Fatalf("the exact adapter handoff must enter the normal ledger path: %v", err)
	}
	t.Run("beneficiary", func(t *testing.T) {
		changed := *invoke
		changed.Invoker = "different-beneficiary"
		if err := pool.CheckInvokeTx(&changed); err == nil {
			t.Fatal("another beneficiary reused the authenticated handoff")
		}
	})
	t.Run("outpoint", func(t *testing.T) {
		changed := *invoke
		changed.InvokeVout = 1
		if err := pool.CheckInvokeTx(&changed); err == nil {
			t.Fatal("another output reused the authenticated handoff")
		}
	})
	t.Run("action", func(t *testing.T) {
		changed := *invoke
		other := *invoke.InvokeParam
		other.InvokeParam = []byte("withdraw")
		changed.InvokeParam = &other
		if err := pool.CheckInvokeTx(&changed); err == nil {
			t.Fatal("another action reused the authenticated handoff")
		}
	})
	t.Run("ordinary", func(t *testing.T) {
		pool.AssetName = indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_ORDX, Type: indexer.ASSET_TYPE_FT, Ticker: "plain-flow"}
		if publicDepositLedger(pool) != nil || proofBackedPublicSettlement(pool) != nil || pool.launchPoolFunding() != nil {
			t.Fatal("ordinary public contract entered a protocol-specific ledger")
		}
		if err := pool.CheckInvokeTx(invoke); err == nil {
			t.Fatal("an unrelated asset contract reused the authenticated handoff")
		}
	})
}

func TestPublicDepositCarrierAccountingStaysWithItsProtocol(t *testing.T) {
	ordinary := indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_RUNES, Type: indexer.ASSET_TYPE_FT, Ticker: "POOL"}
	proofBacked := precisionSeparationAsset()
	const carrierSats = 1000
	for _, fixture := range []struct {
		name          string
		contractAsset indexer.AssetName
		depositAsset  indexer.AssetName
		fromL1        bool
		keepCarrier   bool
	}{
		{"ordinary L1", ordinary, ordinary, true, false},
		{"proof-backed L1", proofBacked, proofBacked, true, true},
		{"proof-backed L2", proofBacked, proofBacked, false, false},
		{"unrelated L1 asset", proofBacked, ordinary, true, false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			p := NewSwapContractRuntime(&precisionSeparationContractManager{database: newMemoryKVDB()})
			*p.GetAssetName() = fixture.contractAsset
			p.ChannelAddr = "deposit-policy"
			output := indexer.NewTxOutput(carrierSats)
			output.UtxoId, output.OutPointStr = indexer.ToUtxoId(20, 1, 0), "deposit-source:0"
			output.Assets = indexer.TxAssets{{Name: fixture.depositAsset, Amount: *indexer.NewDefaultDecimal(42)}}
			var param *DepositInvokeParam
			if fixture.depositAsset != fixture.contractAsset {
				param = &DepositInvokeParam{AssetName: fixture.depositAsset.String(), Amt: "42"}
			}
			// Only ledger accounting is exercised here, not admission or proof validation.
			item := p.updateContract_deposit("beneficiary", OutputToSatsNet(output), param, true, fixture.fromL1)
			if item.InValue != carrierSats {
				t.Fatalf("ledger lost the BTC carrier: %d", item.InValue)
			}
			expectedFee := int64(carrierSats)
			if fixture.keepCarrier {
				expectedFee = 0
			}
			if item.ServiceFee != expectedFee {
				t.Fatalf("service fee = %d, want %d", item.ServiceFee, expectedFee)
			}
			if !fixture.fromL1 || fixture.depositAsset != fixture.contractAsset {
				return
			}
			// A pending ordinary sat balance keeps its ledger value. A deposit
			// mapping only the asset quantity excludes carrier sats from its plan.
			item.RemainingValue = carrierSats
			if value := p.genDepositInfo(20).TotalValue; value != expectedFee {
				t.Fatalf("planned value = %d, want %d", value, expectedFee)
			}
		})
	}
}

func TestPublicDepositAnchorPolicyKeepsExistingAssetSelection(t *testing.T) {
	pool := precisionSeparationRuntime(t)
	source := indexer.NewTxOutput(1000)
	local := precisionSeparationAsset()
	local.Ticker = "local@bbbb"
	source.Assets = indexer.TxAssets{{Name: local, Amount: *indexer.NewDefaultDecimal(2)}}
	anchor := pool.contractDepositAnchorAsset(source)
	if anchor.AssetName != pool.AssetName || anchor.N != 0 {
		t.Fatal("proof-backed deposit anchor did not map to the public asset name")
	}
	policy := publicDepositPolicy(pool)
	if policy == nil || policy.l1DepositAnchoredValue(1000, 0) != 0 {
		t.Fatal("proof-backed deposit must account for the signed anchor value, not the physical carrier")
	}
	settlement := proofBackedPublicSettlement(pool)
	if settlement == nil || !settlement.deferPublicInvokeResult(INVOKE_RESULT_WITHDRAW) || settlement.deferPublicInvokeResult(INVOKE_RESULT_DEPOSIT) {
		t.Fatal("only the paired withdrawal is deferred")
	}
	pool.AssetName = indexer.AssetName{Protocol: indexer.PROTOCOL_NAME_ORDX, Type: indexer.ASSET_TYPE_FT, Ticker: "ordinary"}
	source.Assets[0].Name, source.Assets[0].BindingSat = pool.AssetName, 7
	anchor = pool.contractDepositAnchorAsset(source)
	if publicDepositPolicy(pool) != nil || anchor.AssetName != pool.AssetName || anchor.N != 7 {
		t.Fatal("ordinary deposit did not keep the source asset and its binding")
	}
	anchor = pool.contractDepositAnchorAsset(indexer.NewTxOutput(1000))
	if anchor.AssetName != indexer.ASSET_PLAIN_SAT || anchor.N != 1 {
		t.Fatal("assetless deposit no longer maps to ordinary sats")
	}
}
