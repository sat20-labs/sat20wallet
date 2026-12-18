package wallet

import (
	"encoding/json"
	"errors"
	"testing"

	indexer "github.com/sat20-labs/indexer/common"
	sdkcommon "github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

func TestRGB11ContractPathKeepsOfficialSuffix(t *testing.T) {
	for _, asset := range []string{"rgb11:f:qan17t9@xDlM", "rgb11:f:pad@A1bE", "ordx:f:ordinary"} {
		const channel = "pool-channel"
		kind := TEMPLATE_CONTRACT_TRANSCEND
		url := GenerateContractURl(channel, asset, kind)
		relative := GenerateContractRelativePath(asset, kind)
		gotChannel, gotAsset, gotKind, err := ParseContractURL(url)
		if err != nil || gotChannel != channel || gotAsset != asset || gotKind != kind {
			t.Fatalf("parse %q got %q, %q, %q, %v", url, gotChannel, gotAsset, gotKind, err)
		}
		if !IsValidContractURL(url) || ExtractChannelId(url) != channel || ExtractAssetName(url) != asset ||
			ExtractContractType(url) != kind || ExtractRelativePath(url) != relative {
			t.Fatalf("contract path helpers disagree for %q", url)
		}
		gotChannel, gotAsset, gotKind, err = ParseContractURL(relative)
		if err != nil || gotChannel != "" || gotAsset != asset || gotKind != kind || IsValidContractURL(relative) {
			t.Fatalf("parse relative %q got %q, %q, %q, %v", relative, gotChannel, gotAsset, gotKind, err)
		}
	}
}

func TestRGB11PublicPayoutUsesOnlyItsDepositClaim(t *testing.T) {
	const channel, point = "pool-channel", "deposit:0"
	poolURL := channel + URL_SEPARATOR + "rgb11:f:asset@name" + URL_SEPARATOR + TEMPLATE_CONTRACT_TRANSCEND
	otherURL := channel + URL_SEPARATOR + "rgb11:f:asset@name" + URL_SEPARATOR + TEMPLATE_CONTRACT_AMM
	database := newMemoryKVDB()
	locker := NewUtxoLocker(database, nil, L1_NETWORK_BITCOIN)
	rgb := &rgb11Manager{Manager: &Manager{db: database, utxoLockerL1: locker}}
	output := indexer.NewTxOutput(400)
	output.OutPointStr = point
	record := RGB11ContractDeposit{Version: RGB11ContractDepositVersion,
		Intent: RGB11ContractDepositIntent{Version: RGB11ContractDepositVersion, ContractURL: poolURL},
		Source: &RGB11ChannelSource{Version: 1, ChannelID: channel, Output: output}}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	key := rgb11DepositKey("receive", point)
	if err := locker.putWithProtectedInputs(key, raw, map[string]struct{}{point: {}}); err != nil {
		t.Fatal(err)
	}
	payout := func(url, reason string) string {
		t.Helper()
		invoice, err := UnsignedContractResultInvoice(ExtractRelativePath(url), reason, "")
		if err != nil {
			t.Fatal(err)
		}
		memo, err := sindexer.NullDataScript(sindexer.CONTENT_TYPE_INVOKERESULT, invoice)
		if err != nil {
			t.Fatal(err)
		}
		dependencies, err := rgbSignToWire(rgb11SigningDependency{PairedDescend: true})
		if err != nil {
			t.Fatal(err)
		}
		more, err := json.Marshal(wwire.RemoteSignMoreData_Contract{ContractURL: url, AssetDependencies: dependencies, MoreData: memo})
		if err != nil {
			t.Fatal(err)
		}
		rgb.channelSend = &rgb11ChannelSendContext{preserveChannelValue: true,
			data: rgb11wallet.ChannelSendData{ChannelID: channel, Reason: "contract", MoreData: more}}
		return rgb11PublicPayoutContract(&rgb.channelSend.data)
	}
	for _, contract := range []string{"", payout(otherURL, INVOKE_RESULT_WITHDRAW), payout(poolURL, INVOKE_RESULT_REFUND)} {
		if _, available, err := rgb.rgb11SpendInputClaim(point, contract); err != nil || available {
			t.Fatalf("ordinary/wrong-contract operation selected protected input: %q (%v)", contract, err)
		}
	}
	contract := payout(poolURL, INVOKE_RESULT_WITHDRAW)
	source, available, err := rgb.rgb11SpendInputClaim(point, contract)
	if err != nil || !available || source != string(key) {
		t.Fatalf("exact public payout could not use its receipt: source=%q available=%v err=%v", source, available, err)
	}
	if source, available, err := rgb.rgb11SpendInputClaim("unclaimed-return:1", contract); err != nil || !available || source != "" {
		t.Fatalf("unclaimed return was treated as a receipt-owned carrier: %q %v %v", source, available, err)
	}
	selected := []rgb11SpendAllocation{{proof: &rgb11wallet.AllocationProof{OutPoint: point}, inputClaimOwner: source}}
	if _, err := rgb.rgb11SpendInputClaims(selected, 0, false); err == nil {
		t.Fatal("non-direct operation received a public payout authorization")
	}
	claims, err := rgb.rgb11SpendInputClaims(selected, 0, true)
	if err != nil || len(claims) != 1 || claims[point] != string(key) {
		t.Fatalf("authorization is not limited to the selected carrier: %v %v", claims, err)
	}
	if err := locker.putWithProtectedInputs([]byte("shared-fee"), []byte("present"),
		map[string]struct{}{"fee:0": {}}); err != nil {
		t.Fatal(err)
	}
	if err := locker.tryReserveWithInputClaims([]string{point, "fee:0"}, sdkcommon.UtxoLockRGBPending,
		"withdrawal", claims); !errors.Is(err, ErrUtxoReserved) {
		t.Fatalf("payout was allowed to spend another source as a fee: %v", err)
	}
	if err := locker.tryReserveWithInputClaims([]string{point}, sdkcommon.UtxoLockRGBPending, "withdrawal", claims); err != nil {
		t.Fatalf("authorized payout reservation failed: %v", err)
	}
}
