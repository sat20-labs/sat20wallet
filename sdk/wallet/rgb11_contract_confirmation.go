package wallet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/seals"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// ConfirmedRGB11ContractWithdrawal is derived from exact transactions included
// in canonical blocks on both chains. A peer ACK or a mempool observation is
// never sufficient to settle a contract's withdrawal history.
type ConfirmedRGB11ContractWithdrawal struct {
	ContractURL string
	Bitcoin     *wire.MsgTx
	Descend     *swire.MsgTx
	Amount      *Decimal
	Fee         int64
	PoolSources []*RGB11ChannelSource
}

func rgb11AllocationID(operation string, assignmentType, index uint32) string {
	return fmt.Sprintf("%s/%d/%d", operation, assignmentType, index)
}

// Only the unspent change of an already verified withdrawal gets this scope.
// It identifies the exact output, never a proof or authority to spend it.
type rgb11WithdrawChangeKey struct{}

func isRGB11WithdrawChange(ctx context.Context, source *RGB11ChannelSource) bool {
	if ctx == nil || source == nil || source.Output == nil || !poolHasReceipt(source) {
		return false
	}
	point, _ := ctx.Value(rgb11WithdrawChangeKey{}).(string)
	return point != "" && point == source.Output.OutPointStr
}

func (p *Manager) LoadConfirmedRGB11Withdrawal(ctx context.Context, owner common.Wallet, txid string) (*ConfirmedRGB11ContractWithdrawal, error) {
	raw, err := p.GetDB().Read(rgb11ContractWithdrawKey("signed", txid))
	if err != nil {
		return nil, err
	}
	var pair rgb11ContractBroadcastPair
	if json.Unmarshal(raw, &pair) != nil || pair.Version != 1 || pair.Proof == nil || len(pair.Proof.Consignment) == 0 {
		return nil, fmt.Errorf("invalid durable RGB11 withdrawal pair")
	}
	channel, assetText, template, err := ParseContractURL(pair.ContractURL)
	if err != nil {
		return nil, err
	}
	name := indexer.NewAssetNameFromString(assetText)
	if name == nil || name.Protocol != rgb11wallet.Protocol {
		return nil, fmt.Errorf("invalid RGB11 withdrawal asset")
	}
	local, err := p.RGB11LocalAsset(name)
	if err != nil {
		return nil, err
	}
	witness, _, err := p.channelOwnerWitness(owner, channel)
	if err != nil {
		return nil, err
	}
	script, err := GetPkScriptFromAddress(channel)
	if err != nil {
		return nil, err
	}
	chains, err := p.newSettlementChains(ctx, owner)
	if err != nil {
		return nil, err
	}
	bitcoin, err := chains.bitcoinTx(txid, true)
	if err != nil {
		return nil, err
	}
	var encoded bytes.Buffer
	if err := bitcoin.Serialize(&encoded); err != nil {
		return nil, err
	}
	if !bytes.Equal(encoded.Bytes(), pair.Bitcoin) {
		return nil, fmt.Errorf("confirmed Bitcoin witness differs from fixed signed pair")
	}
	if err := chains.verifyBitcoinSpend(bitcoin); err != nil {
		return nil, err
	}
	declared := new(swire.MsgTx)
	reader := bytes.NewReader(pair.Descend)
	if declared.Deserialize(reader) != nil || reader.Len() != 0 {
		return nil, fmt.Errorf("invalid durable RGB11 descend")
	}
	descend, err := chains.satoshiTx(declared.TxID())
	if err != nil {
		return nil, err
	}
	encoded.Reset()
	if err := descend.Serialize(&encoded); err != nil {
		return nil, err
	}
	if !bytes.Equal(encoded.Bytes(), pair.Descend) {
		return nil, fmt.Errorf("confirmed descend witness differs from fixed signed pair")
	}
	prev, err := chains.satoshiPrevious(descend)
	if err != nil {
		return nil, err
	}
	if err := VerifySignedTx_SatsNet(descend, prev); err != nil {
		return nil, err
	}
	var burned *Decimal
	for _, out := range descend.TxOut {
		kind, data, e := sindexer.ReadDataFromNullDataScript(out.PkScript)
		if e != nil || kind != sindexer.CONTENT_TYPE_DESCENDING {
			continue
		}
		if burned != nil || string(data) != txid || out.Value != 0 || len(out.Assets) != 1 || out.Assets[0].Name != *name || out.Assets[0].BindingSat != 0 || out.Assets[0].Amount.Sign() <= 0 {
			return nil, fmt.Errorf("invalid canonical RGB11 withdrawal burn")
		}
		burned = out.Assets[0].Amount.Clone()
	}
	if burned == nil {
		return nil, fmt.Errorf("canonical RGB11 descend has no asset burn")
	}
	var l2Input, l2Returned *Decimal
	for _, input := range descend.TxIn {
		previous := prev.FetchPrevOutput(input.PreviousOutPoint)
		for _, asset := range previous.Assets {
			if asset.Name != *name || asset.BindingSat != 0 || !bytes.Equal(previous.PkScript, script) {
				return nil, fmt.Errorf("RGB11 descend consumes an unrelated mapped source")
			}
			l2Input = l2Input.Add(&asset.Amount)
		}
	}
	for _, output := range descend.TxOut {
		if sindexer.IsOpReturn(output.PkScript) {
			continue
		}
		for _, asset := range output.Assets {
			if asset.Name != *name || asset.BindingSat != 0 || !bytes.Equal(output.PkScript, script) {
				return nil, fmt.Errorf("RGB11 descend returns assets outside its public channel")
			}
			l2Returned = l2Returned.Add(&asset.Amount)
		}
	}
	if l2Input.Cmp(l2Returned.Add(burned)) != 0 {
		return nil, fmt.Errorf("RGB11 descend does not conserve mapped asset quantity")
	}
	scope, err := p.stpRGB11Scope(owner)
	if err != nil {
		return nil, err
	}
	var reveals []seals.GraphBlindSeal
	for _, raw := range pair.Proof.ChangeSeals {
		seal, err := seals.DecodeGraphBlindSeal(raw)
		if err != nil {
			return nil, err
		}
		reveals = append(reveals, seal)
	}
	validator := rgb11wallet.NewRGB11ValidatorWithReveals(reveals...)
	history, err := validator.ValidateHistoricalConsignmentReport(ctx, pair.Proof.Consignment, scope.evidence)
	if err != nil {
		return nil, err
	}
	consumed := make(map[string]bool)
	for _, edge := range history.Consumers {
		if edge.WitnessTxID == txid {
			consumed[rgb11AllocationID(edge.InputOperationID, edge.AssignmentType, edge.AssignmentIndex)] = true
		}
	}
	inputAmounts := make(map[string]*Decimal)
	outputAmounts := make(map[string]*Decimal)
	for _, historical := range history.Allocations {
		allocation := historical.Allocation
		if allocation.AssetName != *local {
			return nil, fmt.Errorf("RGB11 withdrawal proof includes another asset or control allocation")
		}
		if consumed[rgb11AllocationID(allocation.OperationID, allocation.AssignmentType, allocation.AssignmentIndex)] {
			inputAmounts[allocation.OutPoint] = inputAmounts[allocation.OutPoint].Add(&allocation.Amount)
		}
		point, e := wire.NewOutPointFromString(allocation.OutPoint)
		if e != nil {
			return nil, e
		}
		if point.Hash.String() == txid {
			if uint64(point.Index) >= uint64(len(bitcoin.TxOut)) {
				return nil, fmt.Errorf("RGB11 proof references absent Bitcoin output")
			}
			outputAmounts[allocation.OutPoint] = outputAmounts[allocation.OutPoint].Add(&allocation.Amount)
		}
	}
	var totalIn, totalOut, outbound *Decimal
	var inputValue, outputValue, poolIn, poolOut, recipientCarriers int64
	var ancestry []string
	seenAncestry := make(map[string]bool)
	for _, input := range bitcoin.TxIn {
		point := input.PreviousOutPoint.String()
		previous, e := chains.bitcoinOutput(point)
		if e != nil {
			return nil, e
		}
		inputValue += previous.Value
		amount := inputAmounts[point]
		if bytes.Equal(previous.PkScript, script) {
			poolIn += previous.Value
		}
		if amount == nil || amount.Sign() == 0 {
			continue
		}
		if !bytes.Equal(previous.PkScript, script) {
			return nil, fmt.Errorf("RGB11 withdrawal consumes an external RGB11 carrier")
		}
		source, e := p.loadRGB11ChannelSource(channel, point)
		if e != nil {
			return nil, e
		}
		validated, e := p.validateRGB11SourceSpend(ctx, owner, channel, source, nativeproof.Historical, txid)
		if e != nil {
			return nil, e
		}
		if validated.Asset.Name != *local || validated.Asset.Amount.Cmp(amount) != 0 || validated.Value != previous.Value {
			return nil, fmt.Errorf("RGB11 withdrawal does not consume the full authenticated source")
		}
		spent, e := scope.evidence.GetOutspend(point)
		if e != nil || spent == nil || !spent.Spent || (spent.SpendingTx != "" && spent.SpendingTx != txid) {
			return nil, fmt.Errorf("RGB11 withdrawal source is not spent by the confirmed transaction")
		}
		if spent.SpendingTx == "" {
			if _, observed := verifyRGB11ExpectedSpend(scope.evidence, point, txid); !observed {
				return nil, fmt.Errorf("RGB11 withdrawal source has no confirmed spending evidence")
			}
		}
		totalIn = totalIn.Add(amount)
		delete(inputAmounts, point)
		for _, id := range source.DescendTxIDs {
			if !seenAncestry[id] {
				ancestry = append(ancestry, id)
				seenAncestry[id] = true
			}
		}
	}
	if len(inputAmounts) != 0 {
		return nil, fmt.Errorf("RGB11 history consumers do not match Bitcoin inputs")
	}
	material, err := nativeproof.BuildRGB11(pair.Proof.Consignment, pair.Proof.ChangeSeals)
	if err != nil {
		return nil, err
	}
	result := &ConfirmedRGB11ContractWithdrawal{ContractURL: pair.ContractURL, Bitcoin: bitcoin, Descend: descend, Amount: burned}
	for i, out := range bitcoin.TxOut {
		outputValue += out.Value
		if bytes.Equal(out.PkScript, script) {
			poolOut += out.Value
		}
		point := fmt.Sprintf("%s:%d", txid, i)
		amount := outputAmounts[point]
		if amount == nil || amount.Sign() == 0 {
			continue
		}
		totalOut = totalOut.Add(amount)
		if !bytes.Equal(out.PkScript, script) {
			outbound = outbound.Add(amount)
			recipientCarriers += out.Value
			continue
		}
		sourceOutput := indexer.NewTxOutput(out.Value)
		sourceOutput.OutPointStr, sourceOutput.OutValue.PkScript = point, append([]byte(nil), out.PkScript...)
		sourceOutput.Assets = indexer.TxAssets{{Name: *local, Amount: *amount.Clone(), BindingSat: 0}}
		source := &RGB11ChannelSource{Version: 1, ChannelID: channel, Output: sourceOutput, PublicProof: material, DescendTxIDs: append(append([]string(nil), ancestry...), descend.TxID())}
		result.PoolSources = append(result.PoolSources, source)
	}
	if totalIn.Sign() <= 0 || totalIn.Cmp(totalOut) != 0 || burned.Cmp(outbound) != 0 || poolIn <= 0 || poolOut != poolIn || inputValue < outputValue {
		return nil, fmt.Errorf("RGB11 withdrawal does not conserve its asset and full pool carrier")
	}
	// A zero-asset returned carrier still belongs to the pool and is checked
	// above, but cannot be registered as spendable RGB11 inventory.
	if len(result.PoolSources) > 1 {
		return nil, fmt.Errorf("RGB11 withdrawal returned multiple pool asset sources")
	}
	// Contract accounting includes the recipient's Bitcoin carrier, which
	// the operator funds in addition to the network fee. The original pool
	// carrier remains intact and cannot silently subsidize withdrawals.
	result.Fee = inputValue - outputValue + recipientCarriers
	if err := chains.stable(); err != nil {
		return nil, err
	}
	_ = witness // channelWitness authenticated the captured owner above.
	for _, source := range result.PoolSources {
		point := source.Output.OutPointStr
		spent, err := scope.evidence.GetOutspend(point)
		if err != nil || spent == nil {
			return nil, fmt.Errorf("RGB11 pool change evidence unavailable: %w", err)
		}
		if spent.Spent {
			if spent.SpendingTx == "" {
				if _, err := p.confirmedPoolSpender(scope.evidence, pair.ContractURL, point, ""); err != nil {
					return nil, fmt.Errorf("RGB11 pool change has an unknown successor: %w", err)
				}
			} else if !rgb11KnownObservedChannelSpend(scope.evidence, point, spent.SpendingTx) {
				return nil, fmt.Errorf("RGB11 pool change has an unknown successor")
			}
			continue
		}
		changeCtx := ctx
		if template == TEMPLATE_CONTRACT_TRANSCEND {
			changeCtx = context.WithValue(ctx, rgb11WithdrawChangeKey{}, point)
		}
		if err := p.RegisterRGB11SettlementSource(changeCtx, owner, channel, source); err != nil {
			return nil, err
		}
	}
	return result, nil
}
