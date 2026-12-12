package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
)

// Recover only the selected carrier from the last closed server commitment.
// This function is called after releasing the capture read lock and before the
// original expansion business lock. It never writes a source, projection,
// backup, channel balance, or inventory.
func (p *Manager) prepareSTPRGBClosedChannelSource(f *stpRGBReservationEvidence, owner common.Wallet,
	asset *indexer.AssetName, point string) ([]byte, error) {
	if f == nil || owner == nil || asset == nil || asset.Protocol != rgb11wallet.Protocol {
		return nil, nil
	}
	if len(f.capturedInventory) != 0 {
		inventory, err := rgb11wallet.DecodeChannelInventory(f.capturedInventory)
		if err != nil {
			return nil, err
		}
		for _, source := range inventory.Sources {
			if source.OutPoint == point {
				return nil, nil // Existing current funding remains authoritative.
			}
		}
	}
	old, pkg, raw, err := p.readClosedRGBProof(owner, f.channelID, f.capturedHeight)
	if err != nil || pkg == nil {
		return nil, err
	}
	if owner.GetId() != f.walletID || owner.GetSubAccount() != f.account ||
		!bytes.Equal(owner.GetPaymentPubKey().SerializeCompressed(), f.paymentKey) {
		return nil, fmt.Errorf("RGB closed source owner changed after evidence capture")
	}
	last := pkg.Steps[len(pkg.Steps)-1]
	var selected *rgb11wallet.ChannelFunding
	for _, assignment := range last.Assignments {
		source, err := rgb11wallet.ChannelFundingFromStep(last, assignment.OutputIndex, assignment.Amount)
		if err != nil {
			return nil, err
		}
		if source.OutPoint != point {
			continue
		}
		name, err := stpRGB11FundingName(source)
		if err != nil {
			return nil, err
		}
		if selected != nil || name != *asset || !bytes.Equal(source.PkScript, old.GetChannelPkScript()) {
			return nil, fmt.Errorf("RGB closed source is not one complete selected private carrier")
		}
		selected = &source
	}
	if selected == nil {
		return nil, nil
	}
	ctx := context.Background()
	remote := old.RemoteCommitment
	chains, err := p.newSettlementChains(ctx, owner)
	if err != nil {
		return nil, err
	}
	actual, err := chains.bitcoinTx(remote.CommitTx.TxID(), true)
	if err != nil {
		return nil, err
	}
	// Reuse the existing exact channel-root, deterministic package and known
	// co-asset checks, but require the actual canonical confirmed witness.
	if _, err := (rgb11STPProtocol{}).VerifyChannelProof(p, old, actual, remote.AssetProofs[rgb11wallet.Protocol], STPOpForceClose); err != nil {
		return nil, err
	}
	proof, err := selected.RGB11Proof()
	if err != nil {
		return nil, err
	}
	output := indexer.NewTxOutput(selected.Value)
	output.OutPointStr, output.OutValue.PkScript = selected.OutPoint, append([]byte(nil), selected.PkScript...)
	output.Assets = indexer.TxAssets{{Name: selected.AssetName, Amount: *selected.Amount.Clone(), BindingSat: 0}}
	// This ephemeral source is not registered in the public-pool store. Its
	// current proof also checks the complete carrier and known historical
	// co-assets against independent Bitcoin/indexer facts.
	validated, err := p.validateRGB11ChannelSource(ctx, owner, f.channelID,
		&RGB11ChannelSource{Version: 1, ChannelID: f.channelID, Output: output, PublicProof: proof}, nativeproof.Current)
	if err != nil {
		return nil, err
	}
	descends, err := p.collectRGB11PrivateSettlementDescends(owner, f.channelID, pkg)
	if err != nil {
		return nil, err
	}
	if err := p.validateSTPRGBClosedPrivateTerminal(chains, validated, selected.OutPoint, selected.PkScript, actual.TxID(), descends); err != nil {
		return nil, err
	}
	funding, err := rgb11wallet.EncodeChannelInventory([]rgb11wallet.ChannelFunding{*selected})
	if err != nil {
		return nil, err
	}
	if err := chains.stable(); err != nil {
		return nil, err
	}
	f.closedSourceFunding = append([]byte(nil), funding...)
	f.closedSourceBackup = append([]byte(nil), raw...)
	return funding, nil
}

func (p *Manager) readClosedRGBProof(owner common.Wallet, channelID string, height int) (*Channel, *rgb11wallet.ChannelPackage, []byte, error) {
	raw, err := p.GetDB().Read([]byte(GetChannelBackupKey(channelID)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	var stored ChannelInDB
	if err := decodeLocalSTPChan(p.GetDB(), raw, &stored); err != nil {
		return nil, nil, nil, err
	}
	remote := stored.RemoteCommitment
	if remote == nil || len(remote.AssetProofs[rgb11wallet.Protocol]) == 0 || stored.Status != CS_CLOSED_FORCELY {
		return nil, nil, nil, nil
	}
	if owner == nil || owner.GetPaymentPubKey() == nil || !stored.IsInitiator || stored.ChannelId != channelID ||
		stored.CommitHeight < 0 || stored.CommitHeight >= height || stored.LocalWalletId != owner.GetId() ||
		stored.LocalChanCfg.WalletId != owner.GetSubAccount() || stored.LocalChanCfg.PaymentKey == nil ||
		!stored.LocalChanCfg.PaymentKey.IsEqual(owner.GetPaymentPubKey()) || remote.CommitTx == nil ||
		stored.ClosingTx == nil || remote.CommitTx.TxID() != stored.ClosingTx.TxID() {
		return nil, nil, nil, fmt.Errorf("RGB closed source backup has a foreign account, generation, or commitment")
	}
	witness, _, err := p.channelOwnerWitness(owner, channelID)
	if err != nil || !bytes.Equal(witness, stored.RedeemScript) {
		return nil, nil, nil, fmt.Errorf("RGB closed source changed its fixed private owner pair")
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(remote.AssetProofs[rgb11wallet.Protocol])
	if err != nil {
		return nil, nil, nil, err
	}
	old := &Channel{ChannelInDB: stored, manager: p, localWallet: owner}
	if err := verifySTPRGB11PackageContext(old, pkg); err != nil {
		return nil, nil, nil, err
	}
	if pkg.Steps[len(pkg.Steps)-1].Context.Branch != "server" {
		return nil, nil, nil, fmt.Errorf("RGB closed source is not the stored server-main branch")
	}
	return old, pkg, raw, nil
}

// This locates a candidate only. Expansion authenticates the exact output
// against confirmed Bitcoin and SatoshiNet evidence before signing.
func (p *Manager) nextClosedRGBCarrier(owner common.Wallet, channelID string, height int,
	parent string, asset indexer.AssetName, controlled map[string]*TxOutput) (string, error) {
	old, pkg, _, err := p.readClosedRGBProof(owner, channelID, height)
	if err != nil || pkg == nil {
		return "", err
	}
	if old.ClosingTx.TxID() != parent {
		return "", fmt.Errorf("RGB closed source does not match the recovery intent")
	}
	last := pkg.Steps[len(pkg.Steps)-1]
	for _, assignment := range last.Assignments {
		source, err := rgb11wallet.ChannelFundingFromStep(last, assignment.OutputIndex, assignment.Amount)
		if err != nil {
			return "", err
		}
		if source.AssetName == asset && bytes.Equal(source.PkScript, old.GetChannelPkScript()) {
			if _, managed := controlled[source.OutPoint]; !managed {
				return source.OutPoint, nil
			}
		}
	}
	return "", nil
}

// A retained private terminal is the opposite of a public-pool terminal: its
// exact fixed-client allocations must have been released by the confirmed
// force-close consumer. Sibling allocations are not claimed or settled here.
// Existing pre-signed commitments use v2 CLOSE, whereas
// a later force-close drain can use v2 FORCE_CLOSE. The exact stored forced
// server-main identity, not that operation label alone, authorizes this path.
// This separate predicate never relaxes public receipts.
func (p *Manager) validateSTPRGBClosedPrivateTerminal(chains *settlementChains, validated *nativeproof.Result,
	point string, script []byte, producer string, descends []string) error {
	bootstrap := p.GetBootstrapNodePaymentPubKey()
	if bootstrap == nil || validated == nil || chains == nil {
		return fmt.Errorf("RGB closed source has no independent settlement context")
	}
	if validated.Mode != nativeproof.Current || validated.Outpoint != point || !bytes.Equal(validated.PkScript, script) ||
		!canonicalSettlementTxID(producer) || len(script) == 0 {
		return fmt.Errorf("RGB closed source is not its exact current private carrier")
	}
	graph := &rgb11ReceiptGraph{manager: p, chains: chains, asset: validated.Asset,
		bootstrap: bootstrap.SerializeCompressed(), states: make(map[schemas.InputRef]*rgb11ReceiptAllocation),
		steps: make(map[string]*rgb11ReceiptStep), points: make(map[string][]*rgb11ReceiptAllocation),
		anchorChecked: make(map[string]bool), descends: make(map[string]*rgb11ReceiptDescend),
		usedDescends: make(map[string]bool), delayedPools: make(map[string]bool), requiredPrivate: string(script),
		closedPrivateProducer: producer}
	if err := graph.walkValidatedHistory(validated, descends); err != nil {
		return err
	}
	if err := graph.validateClosedPrivateTerminal(point, script, producer); err != nil {
		return err
	}
	return chains.stable()
}

// A graph-local predicate only: successful private source verification never
// exposes this graph or an unclaimed sibling as a receipt or current inventory.
func (graph *rgb11ReceiptGraph) validateClosedPrivateTerminal(point string, script []byte, producer string) error {
	step := graph.steps[producer]
	if step == nil || len(step.inputs) == 0 || !step.complete {
		return fmt.Errorf("RGB closed source has no complete force-close consumer")
	}
	for _, input := range step.inputs {
		if input.mapping == nil || input.mapping.public || !bytes.Equal(input.mapping.script, script) {
			return fmt.Errorf("RGB closed source producer did not consume its complete private mapping")
		}
	}
	for _, output := range step.outputs {
		if bytes.Equal(output.output.PkScript, script) {
			if output.mapping != nil {
				return fmt.Errorf("RGB closed source client allocation was not released or was remapped")
			}
		} else if !sameRGB11ReceiptMapping(output.mapping, step.inputs[0].mapping) {
			return fmt.Errorf("RGB closed source changed an unclaimed sibling's mapping")
		}
	}
	terminal := graph.points[point]
	if len(terminal) == 0 || !graph.seenRequiredPrivate {
		return fmt.Errorf("RGB closed source has no exact prior private mapping")
	}
	for _, allocation := range terminal {
		descend := graph.descends[allocation.producer]
		if allocation.producer != producer || allocation.consumer != "" || allocation.mapping != nil ||
			!bytes.Equal(allocation.output.PkScript, script) || descend == nil || !graph.usedDescends[descend.id] ||
			descend.payload.Version != 2 || (descend.payload.Operation != sindexer.DESCEND_OP_CLOSE &&
			descend.payload.Operation != sindexer.DESCEND_OP_FORCE_CLOSE) {
			return fmt.Errorf("RGB private source was not released by its exact confirmed force-close burn")
		}
	}
	for id, used := range graph.usedDescends {
		if !used {
			return fmt.Errorf("RGB closed source contains an unrelated descending locator %s", id)
		}
	}
	return nil
}

// Selection under the business lock is local-only. The source was validated
// and its full query closure captured before the lock; normal funding validation
// below rechecks it through that request's immutable evidence view.
func (protocol rgb11STPProtocol) closedChannelFunding(input *TxOutput, asset *indexer.AssetName) (rgb11wallet.ChannelFunding, bool, error) {
	if protocol.view == nil || protocol.view.facts == nil {
		return rgb11wallet.ChannelFunding{}, false, nil
	}
	raw := protocol.view.facts.closedSourceFunding
	if protocol.view.facts.acceptedSource != nil {
		raw = protocol.view.facts.acceptedSource.Inventory
	}
	if len(raw) == 0 {
		return rgb11wallet.ChannelFunding{}, false, nil
	}
	inventory, err := rgb11wallet.DecodeChannelInventory(raw)
	if err != nil || len(inventory.Sources) != 1 || len(inventory.LastPackage) != 0 {
		return rgb11wallet.ChannelFunding{}, false, fmt.Errorf("invalid captured RGB closed source")
	}
	source := inventory.Sources[0]
	if input == nil || asset == nil || input.OutPointStr != source.OutPoint || source.AssetName != *asset ||
		input.Value() != source.Value || !bytes.Equal(input.OutValue.PkScript, source.PkScript) {
		return rgb11wallet.ChannelFunding{}, false, fmt.Errorf("RGB closed source changed its exact selected carrier")
	}
	return source, true, nil
}

func (rgb11STPProtocol) closedRestoreAssetOutput(p *Manager, w common.Wallet, point string, name AssetName, retained bool) (*TxOutput, AssetName, error) {
	if retained {
		output, err := p.l1IndexerClient.getIndexedTxOutput(point)
		return output, name, err
	}
	scoped, err := p.newScopedRGB11Manager(localRGB11Account{WalletID: w.GetId(), AccountIndex: w.GetSubAccount(), Address: w.GetAddress(), Wallet: w})
	if err != nil {
		return nil, name, err
	}
	output, err := scoped.getL1TxOutput(point)
	if err != nil {
		return nil, name, err
	}
	local, err := p.RGB11LocalAsset(&name.AssetName)
	if err != nil {
		return nil, name, err
	}
	name.AssetName = *local
	return output, name, nil
}

func (rgb11STPProtocol) nextClosedCarrier(p *Manager, w common.Wallet, channelID string, height int,
	parent string, asset indexer.AssetName, known map[string]*TxOutput) (string, error) {
	return p.nextClosedRGBCarrier(w, channelID, height, parent, asset, known)
}

func (rgb11STPProtocol) acceptedFundingSource(raw []byte, point string) ([]byte, indexer.AssetInfo, error) {
	inventory, err := rgb11wallet.DecodeChannelInventory(raw)
	if err != nil {
		return nil, indexer.AssetInfo{}, err
	}
	for _, source := range inventory.Sources {
		if source.OutPoint != point {
			continue
		}
		proof, err := rgb11wallet.EncodeChannelInventory([]rgb11wallet.ChannelFunding{source})
		return proof, indexer.AssetInfo{Name: source.AssetName, Amount: *source.Amount.Clone()}, err
	}
	return nil, indexer.AssetInfo{}, fmt.Errorf("validated funding did not contain its exact RGB carrier")
}

func (rgb11STPProtocol) allowsExternalCarrierLock(lock *LockedUtxo) bool {
	return lock != nil && (lock.Reason == common.UtxoLockRGB || lock.Reason == common.UtxoLockRGBPending)
}
