package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// ValidateRGB11DepositAnchor checks the actual RGB11 source and the
// customer's signed destination before a second pool owner signs an anchor.
// The public Bitcoin indexer is deliberately never asked for an RGB balance.
func (p *Manager) ValidateRGB11DepositAnchor(ctx context.Context, contract ContractRuntime, tx *swire.MsgTx) error {
	return p.validateRGB11DepositAnchor(ctx, contract, tx, nativeproof.Current)
}

func (p *Manager) validateRGB11DepositAnchor(ctx context.Context, contract ContractRuntime, tx *swire.MsgTx,
	mode nativeproof.Mode) error {
	return p.checkRGB11DepositAnchorProof(ctx, contract, tx, mode, nil)
}

func (p *Manager) checkRGB11DepositAnchorProof(ctx context.Context, contract ContractRuntime, tx *swire.MsgTx,
	mode nativeproof.Mode, dispatch *rgb11DepositDispatch) error {
	if contract == nil || tx == nil || len(tx.TxIn) != 1 || len(tx.TxOut) == 0 {
		return fmt.Errorf("invalid RGB11 contract deposit anchor")
	}
	data, _, err := CheckAnchorTxSig(tx, true)
	if err != nil {
		return err
	}
	if !bytes.Equal(data.WitnessScript, contract.GetRedeemScript()) {
		return fmt.Errorf("RGB11 anchor uses another public channel")
	}
	material, present, err := sindexer.NativeAssetProof(tx)
	if err != nil || !present || len(material) == 0 {
		return fmt.Errorf("RGB11 anchor proof unavailable: %w", err)
	}
	source, err := p.loadRGB11ChannelSource(contract.Address(), data.Utxo)
	if err != nil {
		return err
	}
	var result *nativeproof.Result
	if mode == nativeproof.Historical {
		// Only the canonical-anchor replay below uses this path. It verifies
		// an existing mapping, not today's eligibility for a new mapping.
		result, err = p.validateRGB11SourceProof(ctx, contract.GetRuntimeBase().GetLocalWallet(), contract.Address(), source, mode)
	} else {
		result, err = p.validateRGB11ChannelSource(ctx, contract.GetRuntimeBase().GetLocalWallet(), contract.Address(), source, mode)
	}
	if err != nil {
		return err
	}
	name := *contract.GetAssetName()
	proof, err := nativeproof.Decode(material)
	if err != nil {
		return err
	}
	id, err := dkvs.VerifyRGB11Name(proof.NameRecord, name.Ticker)
	resultID, idErr := rgb11wallet.RGB11ContractIDHex(result.ContractID)
	if err != nil || idErr != nil || id != resultID || result.Asset.Name != name {
		return ErrRGB11PublicIdentityMismatch
	}
	material, err = nativeproof.BuildRGB11(proof.Consignment, proof.Reveals)
	if err != nil {
		return err
	}
	if !bytes.Equal(source.PublicProof, material) {
		return fmt.Errorf("RGB11 anchor changed the authenticated source proof")
	}
	if len(data.Assets) != 1 || data.Assets[0].Name != name ||
		data.Assets[0].BindingSat != 0 || data.Assets[0].Amount.Precision != result.Asset.Amount.Precision ||
		data.Assets[0].Amount.Cmp(&result.Asset.Amount) != 0 {
		return fmt.Errorf("RGB11 anchor invoice must map the full canonical source")
	}
	if data.Value != 0 {
		return fmt.Errorf("invalid RGB11 anchor invoice value %d", data.Value)
	}
	raw, err := p.GetDB().Read(rgb11DepositKey("receive", data.Utxo))
	if err != nil {
		return err
	}
	var deposit RGB11ContractDeposit
	if json.Unmarshal(raw, &deposit) != nil || deposit.Intent.ContractURL != contract.URL() ||
		deposit.Source == nil || deposit.Source.Output == nil || deposit.Source.Output.OutPointStr != data.Utxo {
		return fmt.Errorf("RGB11 anchor has no matching durable customer authorization")
	}
	scope, err := p.stpRGB11Scope(contract.GetRuntimeBase().GetLocalWallet())
	if err != nil {
		return err
	}
	if dispatch == nil {
		if err := validateObservedRGB11Deposit(scope.evidence, &deposit, true); err != nil {
			return err
		}
	} else if err := dispatch.observe(scope, contract.URL(), data.Utxo, raw, &deposit, tx); err != nil {
		return err
	}
	script, err := GetPkScriptFromAddress(deposit.Intent.Recipient)
	if err != nil {
		return err
	}
	output := tx.TxOut[0]
	if !bytes.Equal(output.PkScript, script) || output.Value != data.Value || len(output.Assets) != 1 ||
		output.Assets[0].Name != name || output.Assets[0].BindingSat != 0 ||
		output.Assets[0].Amount.Precision != result.Asset.Amount.Precision || output.Assets[0].Amount.Cmp(&result.Asset.Amount) != 0 {
		return fmt.Errorf("RGB11 deposit anchor changed the customer's signed recipient or quantity")
	}
	for _, output := range tx.TxOut[1:] {
		if !sindexer.IsOpReturn(output.PkScript) || output.Value != 0 || len(output.Assets) != 0 {
			return fmt.Errorf("RGB11 deposit anchor has an unauthorized additional output")
		}
	}
	return nil
}

func (p *Manager) prepareRGB11DepositDispatch(ctx context.Context, contract ContractRuntime,
	tx *swire.MsgTx) (stpDepositDispatch, error) {
	if !p.IsServerMode() {
		return nil, p.ValidateRGB11DepositAnchor(ctx, contract, tx)
	}
	proof := &rgb11DepositDispatch{owner: p, epoch: p.l1CarrierReorgEpoch.Load()}
	if err := p.checkRGB11DepositAnchorProof(ctx, contract, tx, nativeproof.Current, proof); err != nil {
		return nil, err
	}
	return proof.checkDispatch, nil
}

// A block replay may encounter a deposit whose RGB carrier has already been
// spent by a later withdrawal. Recover the earlier mapping only from its
// actual canonical anchor, including its signed outputs and RGB11 proof.
func (p *Manager) validateRGB11DepositHistory(ctx context.Context, contract ContractRuntime, source *RGB11ChannelSource,
	anchorTxID string) error {
	stored, err := p.loadRGB11ChannelSource(contract.Address(), source.Output.OutPointStr)
	if err != nil {
		return err
	}
	before, after := *stored, *source
	before.DescendTxIDs, after.DescendTxIDs = nil, nil
	storedRaw, storedErr := json.Marshal(before)
	sourceRaw, sourceErr := json.Marshal(after)
	if storedErr != nil || sourceErr != nil || !bytes.Equal(storedRaw, sourceRaw) {
		return fmt.Errorf("historical RGB11 deposit source changed")
	}
	chains, err := p.newSettlementChains(ctx, contract.GetRuntimeBase().GetLocalWallet())
	if err != nil {
		return err
	}
	anchor, err := chains.satoshiTx(anchorTxID)
	if err != nil {
		return err
	}
	if err := p.validateRGB11DepositAnchor(ctx, contract, anchor, nativeproof.Historical); err != nil {
		return err
	}
	data, _, err := CheckAnchorPkScript(anchor.TxIn[0].SignatureScript, anchor.TxOut, true)
	if err != nil || data.Utxo != source.Output.OutPointStr {
		return fmt.Errorf("historical RGB11 deposit locator references another source")
	}
	return chains.stable()
}

func rgb11ContractTicker(source *RGB11ChannelSource, validated *nativeproof.Result) (*indexer.TickerInfo, error) {
	proof, err := nativeproof.Decode(source.PublicProof)
	if err != nil {
		return nil, err
	}
	container, err := coreconsignment.Decode(proof.Consignment)
	if err != nil {
		return nil, err
	}
	h := sha256.Sum256(proof.Consignment)
	info, err := rgb11TickerInfoFromValidatedContract(container, &rgb11wallet.ValidationReceipt{
		ContractID: validated.ContractID, SchemaID: validated.SchemaID,
		ConsignmentHash: hex.EncodeToString(h[:]),
	})
	if err != nil {
		return nil, err
	}
	if info.AssetName != validated.Asset.Name || info.Divisibility != validated.Asset.Amount.Precision {
		return nil, fmt.Errorf("RGB11 genesis metadata does not match the verified source")
	}
	return info, nil
}

// CreateRGB11DepositAnchor is shared by all public-channel
// templates. The source is recovered from authenticated RGB11 inventory,
// independently revalidated, and mapped in full before the invoice is signed.
func (p *Manager) CreateRGB11DepositAnchor(ctx context.Context, contract ContractRuntime,
	destAddr string, output *TxOutput, assetName *AssetName, memo []byte) (*swire.MsgTx, error) {
	if contract == nil || output == nil || assetName == nil ||
		assetName.Protocol != rgb11wallet.Protocol || *contract.GetAssetName() != assetName.AssetName {
		return nil, fmt.Errorf("invalid RGB11 contract anchor request")
	}
	source, err := p.loadRGB11ChannelSource(contract.Address(), output.OutPointStr)
	if err != nil {
		return nil, err
	}
	h := rgb11DepositHandoffFrom(ctx)
	validated := p.consumeDepositAnchorFacts(ctx, h, contract, destAddr, source)
	if validated == nil {
		if h != nil {
			// No deposit handoff authority enters fallback validation/signing.
			ctx = context.WithValue(ctx, rgb11DepositHandoffKey{}, (*rgb11DepositHandoff)(nil))
		}
		validated, err = p.validateRGB11ChannelSource(ctx, contract.GetRuntimeBase().GetLocalWallet(),
			contract.Address(), source, nativeproof.Current)
		if err != nil {
			return nil, err
		}
	}
	if len(output.Assets) != 1 || output.Assets[0].Name != validated.Asset.Name ||
		output.Assets[0].Amount.Cmp(&validated.Asset.Amount) != 0 || output.Value() != validated.Value {
		return nil, fmt.Errorf("RGB11 anchor must map its exact complete source")
	}
	ticker, err := rgb11ContractTicker(source, validated)
	if err != nil {
		return nil, err
	}
	mappedAsset := validated.Asset
	contractID, err := rgb11wallet.RGB11ContractIDHex(validated.ContractID)
	if err != nil {
		return nil, err
	}
	material, err := p.rgb11NamedProof(assetName.AssetName, contractID, source.PublicProof)
	if err != nil {
		return nil, err
	}
	mappedAsset.Name = assetName.AssetName
	destScript, err := GetPkScriptFromAddress(destAddr)
	if err != nil {
		return nil, err
	}
	script, err := sindexer.StandardAnchorScriptWithSig(output.OutPointStr, contract.GetRedeemScript(),
		0, swire.TxAssets{mappedAsset}, nil)
	if err != nil {
		return nil, err
	}
	tx := swire.NewMsgTx(swire.TxVersion)
	tx.AddTxIn(&swire.TxIn{PreviousOutPoint: *swire.NewOutPoint(&chainhash.Hash{}, swire.AnchorTxOutIndex),
		Sequence: swire.AnchorTxOutIndex, SignatureScript: script})
	tx.AddTxOut(swire.NewTxOut(0, swire.TxAssets{mappedAsset}, destScript))
	metadata := fmt.Sprintf("%s-%s-%d-0", mappedAsset.Name.String(), ticker.MaxSupply, ticker.Divisibility)
	for _, marker := range []struct {
		kind int
		data []byte
	}{
		{int(sindexer.CONTENT_TYPE_ASCENDING), []byte(metadata)},
		{int(sindexer.CONTENT_TYPE_CHANNELID), []byte(contract.Address())},
	} {
		// Content tags are byte-valued in the common script encoding.
		data, err := sindexer.NullDataScript(byte(marker.kind), marker.data)
		if err != nil {
			return nil, err
		}
		tx.AddTxOut(swire.NewTxOut(0, nil, data))
	}
	if len(memo) != 0 {
		tx.AddTxOut(swire.NewTxOut(0, nil, memo))
	}
	if err := sindexer.SetNativeAssetProof(tx, material); err != nil {
		return nil, err
	}
	sign, err := p.rgb11DepositAnchorSigner(ctx, contract, output.OutPointStr, contract.GetRuntimeBase().GetLocalWallet().SignMessage)
	if err != nil {
		return nil, err
	}
	if _, err := p.SignAnchorTx(tx, sign); err != nil {
		return nil, err
	}
	return tx, nil
}
