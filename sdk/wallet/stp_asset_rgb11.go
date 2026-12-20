package wallet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/anchors"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	"github.com/sat20-labs/rgb11/seals"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// RGB quantities are client validated. A Bitcoin/indexer output without an
// RGB entry is not a proof that the carrier has no RGB state.
type rgb11STPProtocol struct {
	stpUTXORecovery
	view     *stpRGBEvidenceView
	prepared *ChannelInDB
}

// Bind only a value copy for this reservation. Registered protocols and the
// manager's network provider never acquire reservation-local mutable state.
func (view *stpRGBEvidenceView) hasEvidence() bool {
	return view != nil
}

func (view *stpRGBEvidenceView) bindProtocol(protocol STPAssetProtocol) STPAssetProtocol {
	if rgb, ok := protocol.(rgb11STPProtocol); ok {
		rgb.view = view
		return rgb
	}
	return protocol
}

func (view *stpRGBEvidenceView) retainsClosedFunding() bool {
	return view != nil && view.facts != nil && len(view.facts.closedSourceFunding) != 0
}

func (view *stpRGBEvidenceView) verifiedFundingTicker(p *Manager, name *indexer.AssetName) (*indexer.TickerInfo, error) {
	if view == nil || view.facts == nil || view.facts.fundingName == nil {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	info, err := loadTickerInfo(p.db, name)
	if err != nil {
		return nil, err
	}
	if info == nil || info.AssetName != *name || info.ContractID != view.facts.fundingName.contractID {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	return info, nil
}

func (protocol rgb11STPProtocol) evidence(p *Manager) (rgb11wallet.BitcoinEvidenceProvider, error) {
	if protocol.view != nil {
		return protocol.view, nil
	}
	return stpRGB11Evidence(p)
}

// Only internal construction reaches this helper. Peer proof receipt must
// independently rebuild the transaction rather than grant Prepared status.
func (protocol rgb11STPProtocol) validateConstructedPackage(pkg *rgb11wallet.ChannelPackage, tx *wire.MsgTx,
	evidence rgb11wallet.BitcoinEvidenceProvider, localMain ...bool) ([]byte, error) {
	if err := completeSTPAssetView(protocol.view); err != nil {
		return nil, err
	}
	raw, err := rgb11wallet.EncodeChannelPackage(pkg)
	if err != nil {
		return nil, err
	}
	if protocol.view != nil {
		if err := protocol.view.addLocallyConstructed(tx, raw); err != nil {
			return nil, err
		}
	}
	if len(localMain) != 0 && localMain[0] {
		if err := protocol.rememberBuiltRGBMain(pkg, tx, raw); err != nil {
			return nil, err
		}
		return raw, completeSTPAssetView(protocol.view)
	}
	if protocol.publishedPayRoot() != nil {
		return nil, fmt.Errorf("%w: RGB candidate has no local constructed facts", errSTPRGBEvidenceMissing)
	}
	report, err := protocol.checkSpliceCandidate(pkg, tx, raw, evidence, true)
	if err != nil {
		return nil, err
	}
	if err := completeSTPAssetView(protocol.view); err != nil {
		return nil, err
	}
	if facts := protocol.spliceCandidateFacts(pkg); facts != nil {
		outputs, err := rgbProofOutputs(tx, report.TerminalAllocations)
		if err != nil {
			return nil, err
		}
		facts.rememberSpliceOutputs(pkg, tx, raw, outputs)
	}
	return raw, nil
}

func (rgb11STPProtocol) Protocol() string             { return rgb11wallet.Protocol }
func (rgb11STPProtocol) BindingSat(*AssetName) uint32 { return 0 }

func (rgb11STPProtocol) AssetNameN(_, _ int) int { return 0 }

func (rgb11STPProtocol) ValidateAsset(name *indexer.AssetName, operation STPAssetOperation) error {
	if err := validateSTPFungibleAsset(name, rgb11wallet.Protocol, operation); err != nil {
		return err
	}
	if _, err := dkvs.RGB11NameKey(name.Ticker); err != nil {
		return fmt.Errorf("RGB11 STP requires the registered asset name")
	}
	return nil
}

func (protocol rgb11STPProtocol) NormalizeContract(name *indexer.AssetName) error {
	return protocol.ValidateAsset(name, STPOpContract)
}

func (rgb11STPProtocol) Policy(*AssetName) STPAssetPolicy {
	return STPAssetPolicy{PartialTransfer: true, FixedOutputIndexes: true,
		SplicePayloadSize: 34, AlwaysSplicePayload: true, NoOrdinalInputStub: true}
}

func (rgb11STPProtocol) EstimateSplicePayload(*AssetName, int) ([]byte, error) {
	return anchors.OpretScript([32]byte{}), nil
}

func (rgb11STPProtocol) BuildTransfer(_ *Manager, _ STPAssetTransferRequest) (*STPAssetPlan, error) {
	// Public send already has a managed prepare/receiver-ACK/authorization
	// route. A generic unsigned builder cannot replace that durability gate.
	return nil, fmt.Errorf("RGB11 transfers require the managed RGB11 transfer planner")
}

func (p *Manager) stpRGB11Scope(owner common.Wallet) (*rgb11Manager, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.evidence == nil {
		return nil, ErrRGB11Inconsistent
	}
	if owner == nil {
		return p.captureRGB11NetworkScope(false)
	}
	scope, known := p.localRGB11ScopeForAddress(owner.GetAddress())
	if known && scope.walletID == owner.GetId() && scope.accountIndex == owner.GetSubAccount() {
		account, ok := p.materializeLocalRGB11Scope(scope)
		if ok && account.Wallet.GetPaymentPubKey().IsEqual(owner.GetPaymentPubKey()) {
			return p.newScopedRGB11Manager(account)
		}
	}
	return nil, fmt.Errorf("RGB11 channel wallet is not a known local account")
}

func stpRGB11Evidence(p *Manager) (rgb11wallet.BitcoinEvidenceProvider, error) {
	if p == nil || p.rgbManager == nil || p.rgbManager.evidence == nil {
		return nil, ErrRGB11Inconsistent
	}
	return p.rgbManager.evidence, nil
}

func stpRGB11Inventory(channel *Channel, views ...stpAssetEvidenceView) (*rgb11wallet.ChannelInventory, error) {
	if channel == nil {
		return nil, fmt.Errorf("missing RGB11 channel")
	}
	var view stpAssetEvidenceView
	if len(views) != 0 {
		view = views[0]
	}
	raw, err := channel.manager.runtimeRGBFunding(channel, view)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return &rgb11wallet.ChannelInventory{Version: 1}, nil
	}
	return rgb11wallet.DecodeChannelInventory(raw)
}

// Commitment construction checks its saved Bitcoin proof against the channel
// name without consulting a registry or the wallet's Bitcoin inventory.
func stpRGB11FundingName(source rgb11wallet.ChannelFunding) (indexer.AssetName, error) {
	contract, err := coreconsignment.Decode(source.Consignment)
	if err != nil {
		return indexer.AssetName{}, err
	}
	name, err := rgb11wallet.ContractAssetKeyFromContainer(contract, source.AssetName.Type)
	if err != nil || name != source.AssetName {
		return indexer.AssetName{}, ErrRGB11PublicIdentityMismatch
	}
	return name, nil
}

// CheckRGB11ChannelUTXO authenticates the channel's saved allocation against
// the controlled output. The L1 indexer supplies only Bitcoin evidence.
func (p *Manager) CheckRGB11ChannelUTXO(channel *Channel, output *TxOutput, asset indexer.AssetInfo) error {
	inventory, err := stpRGB11Inventory(channel)
	if err != nil {
		return err
	}
	for _, source := range inventory.Sources {
		if source.OutPoint != output.OutPointStr {
			continue
		}
		name, err := stpRGB11FundingName(source)
		if err != nil {
			return err
		}
		if source.Value != output.Value() || !bytes.Equal(source.PkScript, output.OutValue.PkScript) ||
			name != asset.Name || asset.BindingSat != 0 || asset.Amount.Validate() != nil ||
			source.Amount.Precision != asset.Amount.Precision || source.Amount.Cmp(&asset.Amount) != 0 {
			return fmt.Errorf("stored RGB11 funding does not match controlled output")
		}
		evidence := newIndexerBitcoinEvidenceProvider(p.GetIndexerClient())
		result, err := rgb11wallet.ValidateChannelFunding(context.Background(), source, evidence, nativeproof.Current, GetChainParam().Name)
		if err != nil {
			return err
		}
		if result.Value != output.Value() {
			return fmt.Errorf("RGB11 proof carrier value mismatch")
		}
		return nil
	}
	return fmt.Errorf("missing RGB11 channel funding proof")
}

func (protocol rgb11STPProtocol) PrepareInputs(p *Manager, req STPAssetInputRequest) (*STPAssetInputs, error) {
	if err := protocol.ValidateAsset(req.Asset, req.Operation); err != nil {
		return nil, err
	}
	if req.Operation == STPOpSpliceOut {
		return &STPAssetInputs{}, nil
	}
	if req.Amount == nil || req.Amount.Validate() != nil || req.Amount.Sign() <= 0 {
		return nil, fmt.Errorf("invalid RGB11 funding amount")
	}
	// Selection is not peer authorization. The first pass offers only
	// locally verified candidates; the real funding verification remains
	// bound to its normal per-request evidence view.
	selectionOnly := req.Operation == STPOpSpliceIn && protocol.view == nil
	var local *indexer.AssetName
	var err error
	if selectionOnly {
		local, err = p.rgb11WalletAsset(req.Asset)
	} else {
		local, err = p.RGB11LocalAsset(req.Asset)
	}
	if err != nil {
		return nil, err
	}
	var manager *rgb11Manager
	if req.AssetAddress == "" {
		manager, err = p.stpRGB11Scope(nil)
	} else if scope, ok := p.localRGB11ScopeForAddress(req.AssetAddress); ok {
		if account, current := p.materializeLocalRGB11Scope(scope); current {
			manager, err = p.newScopedRGB11Manager(account)
		}
	}
	if err != nil {
		return nil, err
	}
	if manager == nil {
		return nil, fmt.Errorf("RGB11 private funding must use its captured wallet")
	}
	inputs, err := manager.spliceInputs(local, nil, req.Amount, req.ExcludedUtxos)
	if err != nil {
		return nil, err
	}
	if !selectionOnly {
		evidence := manager.evidence
		if protocol.view != nil {
			evidence = protocol.view
		}
		for _, input := range inputs {
			source, err := manager.stpRGB11Funding(input, local)
			if err != nil {
				return nil, err
			}
			validated, err := rgb11wallet.ValidateChannelFunding(context.Background(), source, evidence, nativeproof.Current, GetChainParam().Name)
			if err != nil {
				return nil, err
			}
			if err := completeSTPAssetView(protocol.view); err != nil {
				return nil, err
			}
			amount := input.GetAsset(local)
			if validated.Value != source.Value || validated.Asset.Name != *local || validated.Asset.Amount.Precision != amount.Precision || validated.Asset.Amount.Cmp(amount) != 0 {
				return nil, fmt.Errorf("RGB11 funding carrier changed")
			}
			input.Assets = indexer.TxAssets{validated.Asset}
		}
	}
	return &STPAssetInputs{Inputs: inputs}, nil
}

func (p *rgb11Manager) ownedSpliceOutputs(asset *indexer.AssetName, points []string) ([]*TxOutput, error) {
	return p.spliceInputs(asset, points, nil, nil)
}

// Automatic and explicit funding share one projection and one lock observation.
// Only the selected inputs reach receipt validation and proof export.
func (p *rgb11Manager) spliceInputs(asset *indexer.AssetName, points []string, amount *Decimal, excluded map[string]bool) ([]*TxOutput, error) {
	locker := p.Manager.utxoLockerL1
	if asset == nil || locker == nil || p.coldCarrierCheckPending() {
		return nil, fmt.Errorf("%w: local RGB carrier check is incomplete", errSTPRGBEvidenceMissing)
	}
	if err := p.requireRGB11CurrentL1Branch(); err != nil {
		return nil, err
	}
	release := p.beginRGB11ReservationRead()
	defer release()
	view, err := p.publishedView()
	if err != nil {
		return nil, err
	}
	locker.mutex.RLock()
	defer locker.mutex.RUnlock()
	if locker.loadErr != nil {
		return nil, locker.loadErr
	}
	take := func(point string) (*TxOutput, error) {
		if locker.confirmedL1InputSpent(point) || locker.protectedInputActive(point) {
			return nil, fmt.Errorf("%w: local splice input %s is consumed or reserved", ErrUtxoReserved, point)
		}
		lock := locker.lockmap[point]
		if !isRGB11ExactCarrierMarker(lock) || !rgb11CarrierLockAllowsSpend(lock) || !view.index.IsAvailable(point) {
			return nil, fmt.Errorf("%w: local allocation or carrier protection is unavailable at %s", errSTPRGBEvidenceMissing, point)
		}
		out := view.index.Output(point)
		if out == nil || !view.splice[point] || view.index.IsMixed(point) || out.GetAsset(asset) == nil || HasMultiAsset(out, asset) {
			return nil, fmt.Errorf("%w: local RGB splice carrier %s", ErrRGB11AssetPreservation, point)
		}
		result := rgb11wallet.CloneOutput(out)
		result.SatBindingMap = nil
		return result, nil
	}
	outputs := make([]*TxOutput, 0, len(points))
	if amount == nil {
		seen := make(map[string]bool, len(points))
		for _, point := range points {
			if seen[point] {
				return nil, errSTPRGBEvidenceMissing
			}
			seen[point] = true
			output, err := take(point)
			if err != nil {
				return nil, err
			}
			outputs = append(outputs, output)
		}
		return outputs, nil
	}
	total := indexer.NewDecimal(0, amount.Precision)
	for _, candidate := range view.forScript(nil).Candidates(*asset) {
		point := candidate.OutPointStr
		if excluded[point] {
			continue
		}
		output, err := take(point)
		if err != nil {
			continue
		}
		value := output.GetAsset(asset)
		if value.Precision != amount.Precision {
			return nil, fmt.Errorf("RGB11 funding precision changed")
		}
		outputs = append(outputs, output)
		total = total.Add(value)
		if total.Cmp(amount) >= 0 {
			return outputs, nil
		}
	}
	return nil, ErrRGB11InsufficientBalance
}

// Export only actual validated projection objects. The peer independently
// verifies these material claims against its own Bitcoin facts before signing.
func (p *rgb11Manager) stpRGB11Funding(output *TxOutput, asset *indexer.AssetName) (rgb11wallet.ChannelFunding, error) {
	if output == nil || asset == nil || HasMultiAsset(output, asset) {
		return rgb11wallet.ChannelFunding{}, ErrRGB11AssetPreservation
	}
	release := p.beginRGB11ReservationRead()
	defer release()
	view, err := p.publishedView()
	if err != nil {
		return rgb11wallet.ChannelFunding{}, err
	}
	point := output.OutPointStr
	current, err := view.verifiedOutput(point)
	if err != nil || current == nil || view.index.IsMixed(point) || current.Value() != output.Value() || !bytes.Equal(current.OutValue.PkScript, output.OutValue.PkScript) {
		return rgb11wallet.ChannelFunding{}, ErrRGB11AssetPreservation
	}
	proof := view.index.Allocation(point, *asset)
	value := current.GetAsset(asset)
	requested := output.GetAsset(asset)
	if proof == nil || value == nil || requested == nil || requested.Precision != value.Precision || requested.Cmp(value) != 0 {
		return rgb11wallet.ChannelFunding{}, ErrRGB11Inconsistent
	}
	raw, err := p.projectionStore.LoadObject(proof.ConsignmentHash)
	if err != nil {
		return rgb11wallet.ChannelFunding{}, err
	}
	receipt, err := p.projectionStore.LoadValidationReceipt(proof.ConsignmentHash)
	if err != nil {
		return rgb11wallet.ChannelFunding{}, err
	}
	digest, err := receipt.Hash()
	if err != nil || digest != proof.ValidationHash || receipt.ConsignmentHash != proof.ConsignmentHash {
		return rgb11wallet.ChannelFunding{}, ErrRGB11Inconsistent
	}
	var reveals [][]byte
	for _, allocation := range receipt.Allocations {
		if len(allocation.SealDisclosure) != 0 {
			reveals = append(reveals, allocation.SealDisclosure)
		}
	}
	// BuildRGB11 normalizes and deduplicates disclosures; its canonical
	// representation is shared by both peers and by the SatoshiNet verifier.
	encoded, err := nativeproof.BuildRGB11(raw, reveals)
	if err != nil {
		return rgb11wallet.ChannelFunding{}, err
	}
	canonical, err := nativeproof.Decode(encoded)
	if err != nil {
		return rgb11wallet.ChannelFunding{}, err
	}
	amount := output.GetAsset(asset)
	if amount == nil || amount.Sign() <= 0 {
		return rgb11wallet.ChannelFunding{}, rgb11wallet.ErrInvalidProof
	}
	return rgb11wallet.ChannelFunding{OutPoint: output.OutPointStr, Value: output.Value(),
		PkScript: append([]byte(nil), output.OutValue.PkScript...), AssetName: *asset, Amount: *amount.Clone(),
		Consignment: canonical.Consignment, Reveals: canonical.Reveals}, nil
}

func (protocol rgb11STPProtocol) PrepareChannelFunding(p *Manager, channel *Channel, asset *AssetName, inputs []*TxOutput) ([]byte, error) {
	if asset == nil {
		return nil, fmt.Errorf("missing RGB11 funding asset")
	}
	if err := protocol.ValidateAsset(&asset.AssetName, STPOpSpliceIn); err != nil {
		return nil, err
	}
	local, err := protocol.view.localFundingAsset(p, &asset.AssetName)
	if err != nil {
		return nil, err
	}
	inventory, err := stpRGB11Inventory(channel)
	if err != nil {
		return nil, err
	}
	for _, source := range inventory.Sources {
		if source.AssetName != *local {
			return nil, fmt.Errorf("this channel already carries another RGB11 contract")
		}
	}
	manager, err := p.stpRGB11Scope(channel.LocalWallet())
	if err != nil {
		return nil, err
	}
	byPoint := make(map[string]rgb11wallet.ChannelFunding)
	for _, source := range inventory.Sources {
		byPoint[source.OutPoint] = source
	}
	for _, input := range inputs {
		if input == nil {
			return nil, fmt.Errorf("nil RGB11 funding input")
		}
		if _, exists := byPoint[input.OutPointStr]; exists {
			continue
		}
		source, captured, err := protocol.closedChannelFunding(input, local)
		if err != nil {
			return nil, err
		}
		if !captured {
			source, err = manager.stpRGB11Funding(input, local)
			if err != nil {
				return nil, err
			}
			if txscript.IsPayToTaproot(input.OutValue.PkScript) {
				proof, err := manager.projectionStore.LoadProof(input.OutPointStr, *local)
				if err != nil {
					return nil, err
				}
				if _, standard := manager.rgb11StandardSpliceKey(proof, input); !standard {
					return nil, fmt.Errorf("RGB11 splice funding must be a verified standard wallet carrier")
				}
			}
		}
		byPoint[source.OutPoint] = source
	}
	var sources []rgb11wallet.ChannelFunding
	for _, source := range byPoint {
		sources = append(sources, source)
	}
	return rgb11wallet.EncodeChannelInventoryWithLast(sources, inventory.LastPackage)
}

func (protocol rgb11STPProtocol) ValidateChannelFunding(p *Manager, channel *Channel, asset *AssetName, inputs []*TxOutput, raw []byte) ([]byte, error) {
	if asset == nil {
		return nil, fmt.Errorf("missing RGB11 funding asset")
	}
	if protocol.view != nil && protocol.view.facts != nil && protocol.view.facts.spliceAdmission != nil {
		return protocol.view.facts.useRGBSpliceAdmission(p, channel, asset, inputs, raw)
	}
	if err := protocol.ValidateAsset(&asset.AssetName, STPOpSpliceIn); err != nil {
		return nil, err
	}
	local, err := protocol.view.localFundingAsset(p, &asset.AssetName)
	if err != nil {
		return nil, err
	}
	old, err := stpRGB11Inventory(channel)
	if err != nil {
		return nil, err
	}
	incoming, err := rgb11wallet.DecodeChannelInventory(raw)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(old.LastPackage, incoming.LastPackage) {
		return nil, fmt.Errorf("RGB11 funding changed the previous lifecycle obligation")
	}
	own := protocol.ownSplice()
	if p.IsServerMode() {
		own = nil
	}
	var evidence rgb11wallet.BitcoinEvidenceProvider
	if own != nil {
		facts := protocol.view.facts
		owner := channel.LocalWallet()
		if facts.manager != p || facts.channelID != channel.ChannelId || facts.peerFundingHash != ([32]byte{}) ||
			owner == nil || facts.walletID != owner.GetId() || facts.account != owner.GetSubAccount() ||
			!bytes.Equal(facts.paymentKey, owner.GetPaymentPubKey().SerializeCompressed()) ||
			len(inputs) != len(facts.selectedInputs) || len(inputs) != len(own.roots) {
			return nil, ErrRGB11AssetPreservation
		}
	} else {
		evidence, err = protocol.evidence(p)
		if err != nil {
			return nil, err
		}
	}
	oldSources := make(map[string]rgb11wallet.ChannelFunding)
	for _, source := range old.Sources {
		if source.AssetName != *local {
			return nil, fmt.Errorf("this channel already carries another RGB11 contract")
		}
		oldSources[source.OutPoint] = source
	}
	requested := make(map[string]*TxOutput)
	for i, input := range inputs {
		if input == nil || requested[input.OutPointStr] != nil {
			return nil, fmt.Errorf("duplicate or nil RGB11 funding input")
		}
		if HasMultiAsset(input, local) || (own != nil && input.OutPointStr != protocol.view.facts.selectedInputs[i]) {
			return nil, ErrRGB11AssetPreservation
		}
		requested[input.OutPointStr] = input
	}
	knownSources := make(map[string]indexer.AssetName, len(incoming.Sources))
	for _, source := range incoming.Sources {
		knownSources[source.OutPoint] = source.AssetName
	}
	if err := verifySTPRGB11KnownCoassets(p, knownSources); err != nil {
		return nil, err
	}
	for _, source := range incoming.Sources {
		if source.AssetName != *local {
			return nil, fmt.Errorf("RGB11 funding changed the requested contract")
		}
		input := requested[source.OutPoint]
		previous, known := oldSources[source.OutPoint]
		if known && !sameSTPRGB11Funding(previous, source) {
			return nil, fmt.Errorf("RGB11 funding replaced existing RGB11 material")
		}
		if input == nil && !known {
			return nil, fmt.Errorf("unsolicited RGB11 funding source")
		}
		if input != nil {
			if source.Value != input.Value() || !bytes.Equal(source.PkScript, input.OutValue.PkScript) {
				return nil, fmt.Errorf("RGB11 funding changed its Bitcoin carrier")
			}
			var funding indexer.AssetInfo
			if own != nil {
				allocation, err := input.Assets.Find(local)
				if err != nil || allocation.BindingSat != 0 || allocation.Amount.Validate() != nil ||
					allocation.Amount.Precision != source.Amount.Precision || allocation.Amount.Cmp(&source.Amount) != 0 {
					return nil, ErrRGB11AssetPreservation
				}
				if err := rgb11wallet.LocalChannelFunding(own.funding).CheckSource(source); err != nil {
					return nil, err
				}
				funding = *allocation
			} else {
				validated, err := rgb11wallet.ValidateChannelFunding(context.Background(), source, evidence, nativeproof.Current, GetChainParam().Name)
				if err != nil {
					return nil, err
				}
				if validated.Value != source.Value || validated.Asset.Amount.Precision != source.Amount.Precision {
					return nil, fmt.Errorf("RGB11 funding value or precision mismatch")
				}
				funding = validated.Asset
			}
			if err := completeSTPAssetView(protocol.view); err != nil {
				return nil, err
			}
			funding.Name = asset.AssetName
			input.Assets = indexer.TxAssets{funding}
			input.SatBindingMap = nil
			delete(requested, source.OutPoint)
		}
		delete(oldSources, source.OutPoint)
	}
	if len(requested) != 0 || len(oldSources) != 0 {
		return nil, fmt.Errorf("RGB11 funding omitted an input or existing source")
	}
	return rgb11wallet.EncodeChannelInventoryWithLast(incoming.Sources, incoming.LastPackage)
}

// A valid proof for one contract cannot authorize burning another known
// contract carried by the same Bitcoin output. Check every local account;
// peers' public indexers cannot establish the absence of RGB11 allocations.
func verifySTPRGB11KnownCoassets(p *Manager, sources map[string]indexer.AssetName) error {
	return checkRGB11Coassets(p, sources, nil)
}

func checkRGB11Coassets(p *Manager, sources, observed map[string]indexer.AssetName) error {
	if len(sources) == 0 {
		return nil
	}
	p.rgbReservationMu.RLock()
	defer p.rgbReservationMu.RUnlock()
	scopes := p.assetScopes()
	if len(scopes) == 0 {
		return nil
	}
	if p.rgbManager == nil || p.rgbManager.scopeStates == nil {
		return errL1ViewUnpublished
	}
	r := p.rgbManager.scopeStates
	// A partially built catalog cannot prove the absence of co-assets.
	var retry map[string]localRGB11AddressScope
	err := func() error {
		r.mu.RLock()
		defer r.mu.RUnlock()
		for key := range scopes {
			if r.assetViews[key] == nil {
				return errL1ViewUnpublished
			}
		}
		for point, name := range sources {
			for key := range r.byPoint[point] {
				scope, ok := scopes[key]
				if !ok {
					continue
				}
				view := r.assetViews[key]
				if view.faults[point] != nil {
					if len(observed) == 0 {
						return ErrRGB11AssetPreservation
					}
					if retry == nil {
						retry = make(map[string]localRGB11AddressScope)
					}
					retry[key] = scope
					continue
				}
				for _, proof := range view.index.Allocations(point) {
					if proof.AssetName != name {
						return ErrRGB11AssetPreservation
					}
				}
			}
		}
		return nil
	}()
	if err != nil {
		return err
	}
	// Only authenticated observed spends may revisit an unknown spender.
	// Keep all other quarantines, including their shared-witness siblings.
	for _, scope := range retry {
		account, ok := p.materializeLocalRGB11Scope(scope)
		if !ok {
			return ErrRGB11OperationScopeChanged
		}
		manager, err := p.newScopedRGB11Manager(account)
		if err != nil {
			return err
		}
		if err := manager.checkObservedCoassets(sources, observed); err != nil {
			return err
		}
	}
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	for _, scope := range scopes {
		if scope.generation != p.accountGeneration {
			return ErrRGB11OperationScopeChanged
		}
		break
	}
	return nil
}

func (p *rgb11Manager) checkObservedCoassets(sources, observed map[string]indexer.AssetName) error {
	var seed rgbSelection
	for point := range sources {
		seed.points = append(seed.points, point)
	}
	id, err := p.RGB11WalletID()
	if err != nil {
		return err
	}
	local, err := p.readRGBWindow(id, seed)
	if err != nil {
		return err
	}
	faults := slices.DeleteFunc(slices.Clone(p.rgb11ScopeState().ProofFaults), func(f rgb11wallet.ProofFault) bool {
		name, ok := observed[f.OutPoint]
		return ok && name == f.AssetName && errors.Is(f.Cause, errRGB11SpenderUnknown)
	})
	view, err := rgb11wallet.SplitLocalProjection(local.ProjectionRecords, faults...)
	if err != nil {
		return err
	}
	if _, err := p.protectedRGB11DamagedOutputs(view); err != nil {
		return err
	}
	for point := range sources {
		if view.Points[point] {
			return ErrRGB11AssetPreservation
		}
	}
	for _, proof := range view.Proofs {
		if expected, ok := sources[proof.OutPoint]; ok && expected != proof.AssetName {
			return ErrRGB11AssetPreservation
		}
	}
	return nil
}

func (protocol rgb11STPProtocol) TickerFromFunding(p *Manager, name *indexer.AssetName, raw []byte) (*indexer.TickerInfo, error) {
	if protocol.view != nil && protocol.view.facts != nil && protocol.view.facts.spliceAdmission != nil {
		return protocol.view.facts.spliceAdmission.readTicker(name, raw)
	}
	local, err := protocol.view.localFundingAsset(p, name)
	if err != nil {
		return nil, err
	}
	inventory, err := rgb11wallet.DecodeChannelInventory(raw)
	if err != nil {
		return nil, err
	}
	evidence, err := protocol.evidence(p)
	if err != nil {
		return nil, err
	}
	for _, source := range inventory.Sources {
		if source.AssetName != *local {
			continue
		}
		validated, err := rgb11wallet.ValidateChannelFunding(context.Background(), source, evidence, nativeproof.Prepared, GetChainParam().Name)
		if err != nil {
			return nil, err
		}
		container, err := coreconsignment.Decode(source.Consignment)
		if err != nil {
			return nil, err
		}
		var reveals []seals.GraphBlindSeal
		for _, raw := range source.Reveals {
			seal, err := seals.DecodeGraphBlindSeal(raw)
			if err != nil {
				return nil, err
			}
			reveals = append(reveals, seal)
		}
		history, err := rgb11wallet.NewRGB11ValidatorWithReveals(reveals...).ValidateHistoricalConsignmentReport(context.Background(), source.Consignment, evidence)
		if err != nil {
			return nil, err
		}
		if err := completeSTPAssetView(protocol.view); err != nil {
			return nil, err
		}
		info, err := rgb11TickerInfoFromValidatedContract(container, history.MaterialReceipt)
		if err != nil {
			return nil, err
		}
		if info.AssetName != validated.Asset.Name || info.Divisibility != validated.Asset.Amount.Precision {
			return nil, rgb11wallet.ErrValidationReceipt
		}
		if protocol.view != nil && info.ContractID != protocol.view.facts.fundingName.contractID {
			return nil, ErrRGB11PublicIdentityMismatch
		}
		info.AssetName = *name
		return info, nil
	}
	return nil, fmt.Errorf("RGB11 funding has no authenticated metadata for the requested asset")
}

func sameSTPRGB11Funding(a, b rgb11wallet.ChannelFunding) bool {
	left, le := rgb11wallet.EncodeChannelInventory([]rgb11wallet.ChannelFunding{a})
	right, re := rgb11wallet.EncodeChannelInventory([]rgb11wallet.ChannelFunding{b})
	return le == nil && re == nil && bytes.Equal(left, right)
}

func (rgb11STPProtocol) VerifyInput(asset *AssetName, input *TxOutput) error {
	if err := verifySTPInput(asset, input); err != nil {
		return err
	}
	if asset == nil || input.GetAsset(&asset.AssetName).Sign() <= 0 {
		return fmt.Errorf("RGB11 input has no proven positive allocation")
	}
	for _, allocation := range input.Assets {
		if allocation.Name != asset.AssetName || allocation.BindingSat != 0 || allocation.Amount.Validate() != nil ||
			allocation.Amount.Sign() <= 0 {
			return fmt.Errorf("invalid RGB11 input asset view")
		}
	}
	return nil
}

func (rgb11STPProtocol) SplitOutputs(inputs []*TxOutput, asset *AssetName, value int64, amount *Decimal) (*TxOutput, *TxOutput, error) {
	if asset == nil || amount == nil || amount.Validate() != nil || amount.Sign() <= 0 {
		return nil, nil, fmt.Errorf("invalid RGB11 split amount")
	}
	total := indexer.NewDecimal(0, amount.Precision)
	var sats int64
	for _, input := range inputs {
		if input == nil || HasMultiAsset(input, &asset.AssetName) {
			return nil, nil, ErrRGB11AssetPreservation
		}
		// Plain BTC contributes sats only; metadata does not prove RGB absence.
		// Existing SDK input composition and locker protections remain required.
		if len(input.Assets) == 0 {
			if len(input.Invalids) != 0 || len(input.Offsets) != 0 || len(input.SatBindingMap) != 0 {
				return nil, nil, ErrRGB11AssetPreservation
			}
			sats += input.Value()
			continue
		}
		allocation, err := input.Assets.Find(&asset.AssetName)
		inputAmount := input.GetAsset(&asset.AssetName)
		if err != nil || allocation.BindingSat != 0 || inputAmount.Validate() != nil ||
			inputAmount.Sign() <= 0 || inputAmount.Precision != amount.Precision {
			return nil, nil, fmt.Errorf("RGB11 split input has a different quantity precision or binding")
		}
		sats += input.Value()
		total = total.Add(inputAmount)
	}
	if total.Cmp(amount) < 0 || value < 330 || sats < value {
		return nil, nil, fmt.Errorf("insufficient RGB11 split inputs")
	}
	output := indexer.NewTxOutput(value)
	output.Assets = indexer.TxAssets{{Name: asset.AssetName, Amount: *amount.Clone(), BindingSat: 0}}
	changeAmount := total.Sub(amount)
	var change *TxOutput
	if sats > value || changeAmount.Sign() > 0 {
		change = indexer.NewTxOutput(sats - value)
		if changeAmount.Sign() > 0 {
			change.Assets = indexer.TxAssets{{Name: asset.AssetName, Amount: *changeAmount, BindingSat: 0}}
		}
	}
	return output, change, nil
}

func (rgb11STPProtocol) checkCrossLayerOperation(p *Manager, name *indexer.AssetName, operation, destination string) error {
	if _, err := p.rgb11WalletAsset(name); err != nil {
		return err
	}
	if name.Type != indexer.ASSET_TYPE_FT {
		return fmt.Errorf("only fungible assets can use this cross-layer market")
	}
	if operation != "withdraw" {
		return nil
	}
	root, err := p.accountManagementRootWallet()
	if err != nil || root == nil || root.GetAddress() != destination {
		return ErrRGBWithdrawRoot
	}
	return nil
}

func (rgb11STPProtocol) resolveWalletL1Asset(p *Manager, name *indexer.AssetName) (*indexer.AssetName, error) {
	return p.rgb11WalletAsset(name)
}

func (rgb11STPProtocol) selectWalletL1Asset(p *Manager, address string, name *indexer.AssetName, amount *Decimal, excluded map[string]bool) ([]string, error) {
	return p.selectLocalL1Asset(address, name, amount, excluded)
}

func (rgb11STPProtocol) walletL1AssetAmounts(p *Manager, address string, name *indexer.AssetName, excluded map[string]bool, withLocks bool) (*Decimal, *Decimal, error) {
	view, script, err := p.l1AddressQuery(address)
	if err != nil {
		return nil, nil, err
	}
	if view == nil {
		return nil, nil, fmt.Errorf("no wallet-local asset projection for the requested address")
	}
	holdings := view.forScript(script)
	var available, locked *Decimal
	read := func(locks map[string]*LockedUtxo) {
		available, locked = holdings.Balance(*name, assetLockFilter(excluded, locks))
	}
	if withLocks && len(holdings.Candidates(*name)) > 0 {
		if err := p.utxoLockerL1.readAssetLocks(read); err != nil {
			return nil, nil, err
		}
	} else {
		read(nil)
	}
	return available, locked, nil
}
