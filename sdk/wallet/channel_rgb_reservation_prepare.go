package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/rgb11/seals"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
)

// A single-carrier expansion adopts authenticated private funding. A fresh
// reopen can recover its exact confirmed server-main carrier from the existing
// closed backup without projecting it or counting it in the new channel yet.
func (p *Manager) prepareRGBExpansionEvidence(channel *Channel, asset *indexer.AssetName,
	point string, request []byte, reads *expandReads, fresh bool) (*stpRGBReservationEvidence, error) {
	if channel == nil {
		return nil, fmt.Errorf("missing RGB evidence channel")
	}
	frame, err := p.readRGBReadyFrame(channel)
	if err != nil {
		return nil, err
	}
	channel.Mutex.RLock()
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, asset, []string{point}, nil, request, nil, nil, frame)
	owner := channel.LocalWallet()
	if facts != nil {
		facts.manager = p
		if err == nil && fresh && asset != nil && asset.Protocol != rgb11wallet.Protocol {
			p.bindUnchangedRGBRoot(channel, facts, nil)
		}
		if err == nil && asset != nil && asset.Protocol == rgb11wallet.Protocol {
			accepted, loadErr := p.acceptedFunding(point)
			if loadErr != nil {
				err = loadErr
			} else if accepted != nil {
				if !accepted.matches(channel, asset) {
					err = fmt.Errorf("accepted private funding belongs to another channel obligation")
				} else {
					facts.acceptedSource = accepted
					facts.entropy = accepted.Entropy
					inventories = append(inventories, accepted.Inventory)
				}
			}
		}
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if asset == nil || asset.Protocol != rgb11wallet.Protocol {
		if facts.payIndex != nil {
			return facts, facts.useView().complete()
		}
		return facts, p.prepareAcceptedSTPMaterial(facts, inventories, packages, nil)
	}
	if err := p.captureSTPRGBFundingName(facts, asset); err != nil {
		return nil, err
	}
	if facts.acceptedSource == nil {
		closedFunding, err := p.prepareSTPRGBClosedChannelSource(facts, owner, asset, point)
		if err != nil {
			return nil, err
		}
		if len(closedFunding) != 0 {
			inventories = append(inventories, closedFunding)
		}
	}
	if reads == nil {
		if err := p.querySTPRGBFunding(facts, inventories, packages); err != nil {
			return nil, err
		}
		return facts, nil
	}
	if reads.provider == nil {
		provider, err := stpRGB11Evidence(p)
		if err != nil {
			return nil, err
		}
		reads.provider = rgb11wallet.ScopedBitcoinEvidence(provider)
	}
	if err := p.querySTPRGBFundingOnSource(facts, inventories, packages, reads.provider); err != nil {
		return nil, err
	}
	return facts, nil
}

// PrepareChannelPaymentEvidence is for an L2 payment or lock, never a new
// Bitcoin funding source. Even when the L2 asset is RGB, only the balance and
// the already admitted commitment change; no BTC L1 ownership is established.
func (p *Manager) prepareRGBChannelPaymentEvidence(channel *Channel,
	request []byte) (*stpRGBReservationEvidence, error) {
	if channel == nil {
		return nil, fmt.Errorf("missing payment channel")
	}
	channel.Mutex.RLock()
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, nil, nil, nil, request, nil, nil)
	if facts != nil {
		facts.manager = p
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if err := p.prepareAcceptedSTPMaterial(facts, inventories, packages, nil); err != nil {
		return nil, err
	}
	return facts, nil
}

// Captures contain accepted channel data only, never a new counterparty proof.
// No resolver is supplied on the entire lock/unlock/ordinary-splice path.
func (p *Manager) prepareAcceptedSTPMaterial(f *stpRGBReservationEvidence, inventories, packages [][]byte,
	recoverMissing func(*stpRGBReservationEvidence, []string) error) error {
	if !f.archiveBound {
		f.manager, f.archiveGeneration, f.archiveBound = p, p.stpArchive.generation.Load(), true
	}
	f.genesisHash = GetChainParam().GenesisHash.String()
	key := acceptedSTPHistoryKey(f, inventories, packages)
	if p.reuseAcceptedSTPHistory(f, key) {
		return f.useView().complete()
	}
	materials, sources, err := stpRGBEvidenceMaterials(inventories, packages)
	if err != nil {
		return err
	}
	load := func(ids map[string]bool) error {
		missing := p.loadSTPChannelWitnesses(f, ids)
		if len(missing) != 0 {
			missing = p.useLocallySettledSTPWitness(f, sources, missing)
		}
		if len(missing) == 0 {
			return nil
		}
		if recoverMissing == nil {
			return fmt.Errorf("%w: channel recovery required for historical transaction %s", errSTPRGBEvidenceMissing, missing[0])
		}
		if err := recoverMissing(f, missing); err != nil {
			return fmt.Errorf("%w: %w", errSTPChannelRestoreUnavailable, err)
		}
		return nil
	}
	refs, err := referencedSTPChannelWitnesses(materials)
	if err != nil {
		return err
	}
	if err := load(refs); err != nil {
		return err
	}
	planner := &stpRGBPlanningEvidence{genesis: f.genesisHash, witness: make(map[string]bool), material: f}
	if _, err := stpRGBDiscoverEvidence(materials, sources, planner, nil); err != nil {
		return fmt.Errorf("stored RGB channel proof cannot be validated locally: %w", err)
	}
	// A genesis carrier outside the graph cannot use an embedded Prepared
	// fallback. Require its independently archived, previously mined bytes.
	external, err := sourceSTPChannelWitnesses(f, sources, planner.witness)
	if err != nil {
		return err
	}
	if err := load(external); err != nil {
		return err
	}
	f.localHistory = planner.witness
	view := f.useView()
	if _, err := stpRGBDiscoverEvidence(materials, sources, view, view.complete); err != nil {
		return err
	}
	if err := view.complete(); err != nil {
		return err
	}
	maps.Copy(refs, external)
	f.rememberAcceptedSTPHistory(key, refs)
	return nil
}

// PrepareChannelSplicingEvidence queries only RGB facts before the caller takes
// its original business lock. The short read lock copies query dependencies;
// no business mutation, signing, import, or peer request occurs here.
func (p *Manager) prepareRGBSpliceEvidence(channel *Channel, asset *indexer.AssetName,
	inputs []string, funding map[string][]byte, request []byte, prior *stpRGBReservationEvidence) (*stpRGBReservationEvidence, error) {
	return p.prepareSTPRGBSplicingEvidence(channel, asset, inputs, funding, request, prior, false, false)
}

// An exit spends the channel's existing RGB inventory. Do not ask the
// Bitcoin indexer or the registry to reconfirm an already admitted proof.
func (p *Manager) spliceOutEvidence(channel *Channel, asset *indexer.AssetName,
	inputs []string, request []byte) (*stpRGBReservationEvidence, error) {
	if channel == nil {
		return nil, fmt.Errorf("missing RGB splice-out channel")
	}
	frame, err := p.readRGBReadyFrame(channel)
	if err != nil {
		return nil, err
	}
	channel.Mutex.RLock()
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, asset, inputs, nil, request, nil, nil, frame)
	if err == nil && facts != nil && asset != nil && indexer.IsPlainAsset(asset) && len(inputs) == 0 &&
		channel.Status == CS_READY && channel.ResvId == 0 && channel.IsPrivateChannel() {
		// Both request shapes bind the complete request hash above. Only
		// locally initiated BTC exits without a pre-transaction qualify.
		var req struct {
			Channel, Reason, Stub              string
			Previous, PreTxInputs, Utxos, Fees []string
		}
		if json.Unmarshal(request, &req) == nil && req.Channel == channel.ChannelId &&
			req.Reason == SPLICING_REASON_LOCAL && req.Stub == "" &&
			len(req.Previous) == 0 && len(req.PreTxInputs) == 0 && len(req.Utxos) == 0 {
			facts.manager = p
			if p.bindUnchangedRGBRoot(channel, facts, nil) {
				err = facts.payIndex.checkBTCExit(channel, req.Fees)
			}
		}
	}
	if err == nil && facts != nil && asset != nil && asset.Protocol == rgb11wallet.Protocol && len(inputs) != 0 {
		var inventory *rgb11wallet.ChannelInventory
		inventory, err = rgb11wallet.DecodeChannelInventory(facts.capturedInventory)
		if err == nil {
			known := make(map[string]bool, len(inventory.Sources))
			for _, source := range inventory.Sources {
				known[source.OutPoint] = source.AssetName == *asset
			}
			for _, point := range inputs {
				if !known[point] {
					err = fmt.Errorf("%w: splice-out input %s is not an admitted channel carrier", errSTPRGBEvidenceMissing, point)
					break
				}
			}
		}
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return nil, err
	}
	if facts.payIndex != nil {
		return facts, facts.useView().complete()
	}
	return facts, p.prepareAcceptedSTPMaterial(facts, inventories, packages, nil)
}

// PreparePeerChannelSplicingIn delegates private funding to its proof adapter
// and passes the same authenticated name binding into Bitcoin proof collection.
func (p *Manager) prepareRGBPeerChannelSplicingIn(channel *Channel, asset *indexer.AssetName,
	inputs []string, funding map[string][]byte, request []byte, fresh bool) (*stpRGBReservationEvidence, *indexer.TickerInfo, error) {
	privateFunding := asset != nil && asset.Protocol == rgb11wallet.Protocol
	if privateFunding && (p == nil || p.cfg == nil || p.cfg.IndexerL2 == nil) {
		return nil, nil, fmt.Errorf("RGB11 public registration service is unavailable")
	}
	f, err := p.prepareSTPRGBSplicingEvidence(channel, asset, inputs, funding, request, nil, true, fresh)
	if err != nil || !privateFunding {
		return f, nil, err // preserve the existing indexer-backed ticker path
	}
	info, err := p.peerChannelFundingTicker(channel, asset, funding, request, f)
	return f, info, err
}

func (p *Manager) prepareSTPRGBSplicingEvidence(channel *Channel, asset *indexer.AssetName,
	inputs []string, funding map[string][]byte, request []byte, prior *stpRGBReservationEvidence,
	requirePublic, fresh bool) (*stpRGBReservationEvidence, error) {
	if channel == nil {
		return nil, fmt.Errorf("missing RGB evidence channel")
	}
	frame, err := p.readRGBReadyFrame(channel)
	if err != nil {
		return nil, err
	}
	channel.Mutex.RLock()
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, asset, inputs, funding, request, prior, nil, frame)
	owner := channel.LocalWallet()
	if facts != nil {
		facts.manager = p
		// Core's existing request bytes contain the real expansion shape.
		// Do not route true Splice In, remote or new RGB custody here.
		if err == nil && requirePublic && fresh && prior == nil && asset != nil && asset.Protocol != rgb11wallet.Protocol &&
			len(funding) == 0 && len(inputs) == 1 {
			var req wwire.SplicingInRequest
			if json.Unmarshal(request, &req) == nil && req.ChannelId == channel.ChannelId &&
				req.AssetName == asset.String() && !req.NeedSendSplicingTx &&
				req.Reason != SPLICING_REASON_REMOTE && len(req.PreTxInputs) == 0 &&
				len(req.Utxos) == 1 && req.Utxos[0] == inputs[0] {
				p.bindUnchangedRGBRoot(channel, facts, nil)
			}
		}
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if asset == nil || asset.Protocol != rgb11wallet.Protocol {
		if facts.payIndex != nil {
			return facts, facts.useView().complete()
		}
		return facts, p.prepareAcceptedSTPMaterial(facts, inventories, packages, nil)
	}
	if requirePublic {
		if asset.Type != indexer.ASSET_TYPE_FT {
			return nil, ErrRGB11PublicIdentityMismatch
		}
		if _, err := p.rgb11WalletAsset(asset); err != nil {
			return nil, err
		}
	}
	if err := p.captureSTPRGBFundingName(facts, asset); err != nil {
		if requirePublic {
			return nil, stpRGBPublicFundingNameError(asset, err)
		}
		return nil, err
	}
	if requirePublic && facts.fundingName != nil {
		facts.peerFundingHash = sha256.Sum256(funding[rgb11wallet.Protocol])
		if err := p.requireRGB11PublicRegistrationForID(asset, facts.fundingName.contractID); err != nil {
			return nil, err
		}
	}
	// Client-owned sources are the actual scoped projection and receipt.
	// Only the Core's separate path verifies foreign live funding remotely.
	if !requirePublic && len(inputs) != 0 && len(funding[rgb11wallet.Protocol]) == 0 {
		local, err := facts.useView().localFundingAsset(p, asset)
		if err != nil {
			return nil, err
		}
		manager, scopeErr := p.stpRGB11Scope(owner)
		if scopeErr != nil {
			Log.Debugf("RGB STP evidence rejected: manager=%d phase=scope", p.debugID)
			return nil, scopeErr
		}
		outputs, err := manager.ownedSpliceOutputs(local, inputs)
		if err != nil {
			return nil, err
		}
		facts.ownSplice = &ownSpliceMaterial{roots: make(map[string]ownSpliceRoot, len(outputs)), candidates: make(map[[32]byte]struct{})}
		var sources []rgb11wallet.ChannelFunding
		for _, output := range outputs {
			source, sourceErr := manager.stpRGB11Funding(output, local)
			if sourceErr != nil {
				return nil, sourceErr
			}
			root, err := manager.ownSpliceRoot(source)
			if err != nil {
				return nil, err
			}
			facts.ownSplice.roots[source.OutPoint] = root
			sources = append(sources, source)
		}
		if len(sources) != 0 {
			raw, encodeErr := rgb11wallet.EncodeChannelInventory(sources)
			if encodeErr != nil {
				return nil, encodeErr
			}
			inventories = append(inventories, raw)
		}
		if err := p.prepareAcceptedSTPMaterial(facts, inventories, packages, nil); err != nil {
			return nil, err
		}
		return facts, nil
	}
	if err := p.querySTPRGBFunding(facts, inventories, packages); err != nil {
		return nil, err
	}
	return facts, nil
}

// Each incoming message gets its own binding to the exact reservation.
// A splice-out reuses the accepted local history; it introduces no new
// RGB funding source. Other requests cannot inherit mutable observations.
func (p *Manager) prepRGBSpliceReserveEvidence(resv *SplicingReservation, request []byte) (*stpRGBReservationEvidence, error) {
	if resv == nil || resv.Channel == nil {
		return nil, fmt.Errorf("missing RGB reservation evidence context")
	}
	channel := resv.Channel
	channel.Mutex.RLock()
	prior, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence)
	if err != nil {
		channel.Mutex.RUnlock()
		return nil, err
	}
	var asset *indexer.AssetName
	if resv.AssetName != nil {
		value := resv.AssetName.AssetName
		asset = &value
	}
	var points []string
	for _, input := range resv.SplicingInputs {
		if input != nil {
			points = append(points, input.OutPointStr)
		}
	}
	exit := resv.OutReq != nil
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, asset, points, resv.AssetFunding, request, prior, resv.OldChannel)
	if facts != nil {
		facts.manager = p
		facts.reservation = resv
		if prior != nil {
			facts.expandFacts = maps.Clone(prior.expandFacts)
		}
		facts.reservationID = resv.Id
		facts.reservationStatus = resv.Status
		facts.reservationFunding = append([]byte(nil), resv.AssetFunding[rgb11wallet.Protocol]...)
		// Only an RGB splice constructs a new RGB inventory package. A plain
		// splice retains the prior RGB package, captured and queried above;
		// it must not grant that old package provenance for its new plain tx.
		if asset != nil && asset.Protocol == rgb11wallet.Protocol && resv.SplicingTx != nil {
			if err == nil {
				err = facts.captureConstructedProof(resv.SplicingTx, resv.Channel.AssetFunding[rgb11wallet.Protocol], true)
			}
		}
	}
	if err == nil && facts != nil && prior != nil && prior.payIndex != nil && (exit || ordinaryRGBExpand(resv)) {
		if (exit && !ordinaryBTCExit(resv)) || !p.bindUnchangedRGBRoot(channel, facts, prior) {
			err = errSTPRGBEvidenceMissing
		}
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if facts.payIndex != nil {
		return facts, facts.useView().complete()
	}
	if exit && scopedRGBSpliceOut(resv) && prior != nil {
		// An exit introduces no external carrier. The previous phase took
		// custody of these roots; bind exact candidate/witness dependencies
		// here without planning the admitted proof graph a second time.
		if err := p.reuseSpliceWitnesses(facts, prior); err != nil {
			return nil, err
		}
		return facts, p.reuseRGBSplicePhase(facts, prior, inventories, packages)
	}
	if !exit && prior != nil && prior.archiveBound && resv.InReq != nil &&
		!resv.NeedSendSplicingTx && resv.InReq.Reason != SPLICING_REASON_REMOTE &&
		len(resv.InReq.PreTxInputs) == 0 && channel.IsPrivateChannel() &&
		asset != nil && asset.Protocol != rgb11wallet.Protocol &&
		len(facts.capturedInventory) != 0 && len(facts.reservationFunding) == 0 &&
		bytes.Equal(facts.capturedInventory, prior.capturedInventory) {
		// A non-RGB expansion does not replace any RGB carrier. Reuse only
		// the accepted old witness set from this exact reservation; the new
		// signed mixed commitment is still constructed and checked normally.
		if err := p.reuseSpliceWitnesses(facts, prior); err != nil {
			return nil, err
		}
		if err := p.reuseRGBSplicePhase(facts, prior, inventories, packages); err != nil {
			return nil, err
		}
		if ENABLE_TESTING {
			Log.Infof("STP expansion reuses unchanged RGB funding history")
		}
		return facts, nil
	}
	if exit || asset == nil || asset.Protocol != rgb11wallet.Protocol {
		return facts, p.prepareAcceptedSTPMaterial(facts, inventories, packages, nil)
	}
	if resv.NeedSendSplicingTx && resv.InReq != nil && prior != nil &&
		(resv.IsInitiator || prior.peerFundingHash != ([32]byte{})) {
		if prior.fundingName == nil || prior.fundingName.chain != *asset {
			return nil, ErrRGB11PublicIdentityMismatch
		}
		// The first Core admission independently verified its foreign
		// inputs. Later messages rebuild Prepared proof and verify their
		// own signatures; this is not another Current authorization.
		// A local initiator's existing signer rechecks its scoped Locker.
		facts.fundingName, facts.peerFundingHash = prior.fundingName, prior.peerFundingHash
		facts.ownSplice = prior.ownSplice.clone()
		if err := p.reuseSpliceWitnesses(facts, prior); err != nil {
			return nil, err
		}
		facts.peerSpliceAdmitted = prior.peerSpliceAdmitted || prior.spliceAdmission != nil
		if resv.Channel.IsPrivateChannel() && (facts.peerSpliceAdmitted ||
			(resv.IsInitiator && prior.ownSplice != nil && len(resv.InReq.PreTxInputs) == 0 && resv.InReq.Reason != SPLICING_REASON_REMOTE)) {
			return facts, p.reuseRGBSplicePhase(facts, prior, inventories, packages)
		}
		return facts, p.prepareAcceptedSTPMaterial(facts, inventories, packages, nil)
	}
	if err := p.captureSTPRGBFundingName(facts, asset); err != nil {
		return nil, err
	}
	if err := p.querySTPRGBFunding(facts, inventories, packages); err != nil {
		return nil, err
	}
	return facts, nil
}

// PrepChannelPaymentEvidence refreshes only the RGB query
// dependencies of one unlock reservation. Mutable chain facts never survive
// a separate request; locally constructed provenance remains phase-local.
func (p *Manager) prepRGBPaymentReserveEvidence(resv *PaymentReservation, request []byte) (*stpRGBReservationEvidence, error) {
	if resv == nil || resv.Channel == nil {
		return nil, fmt.Errorf("missing RGB payment evidence context")
	}
	channel := resv.Channel
	channel.Mutex.RLock()
	prior, err := stpRGBPriorReservationEvidence(resv.ChannelEvidence)
	if err != nil {
		channel.Mutex.RUnlock()
		return nil, err
	}
	facts, inventories, packages, err := captureSTPRGBEvidence(channel, nil, nil, nil, request, prior, resv.OldChannel)
	if facts != nil {
		facts.manager = p
		if prior != nil {
			facts.builtRGBMain = maps.Clone(prior.builtRGBMain)
		}
		facts.paymentReservation = resv
		facts.paymentOldChannel = resv.OldChannel
		facts.reservationID = resv.Id
		facts.reservationStatus = resv.Status
	}
	channel.Mutex.RUnlock()
	if err != nil || facts == nil {
		return facts, err
	}
	if err := p.prepareAcceptedSTPMaterial(facts, inventories, packages, nil); err != nil {
		return nil, err
	}
	return facts, nil
}

// Consume published exact facts without replaying or prequerying their proof
// graph on the wallet/Core request stack.
func (p *Manager) prepPublishedRGBPay(c *Channel, resv *PaymentReservation, request []byte,
	root *rgbSTPIndexRoot) (*stpRGBReservationEvidence, error) {
	c.Mutex.RLock()
	defer c.Mutex.RUnlock()
	return p.publishedFactsLocked(c, resv, request, root)
}

func (p *Manager) publishedFactsLocked(c *Channel, resv *PaymentReservation, request []byte, root *rgbSTPIndexRoot) (*stpRGBReservationEvidence, error) {
	var prior *stpRGBReservationEvidence
	var old *Channel
	var err error
	scope, _ := rgbSTPIndexScope(c)
	if scope != root.scope || c.CommitHeight != root.commitHeight {
		return nil, errSTPRGBEvidenceMissing
	}
	if resv != nil {
		prior, err = stpRGBPriorReservationEvidence(resv.ChannelEvidence)
		if err != nil {
			return nil, err
		}
		old = resv.OldChannel
	}
	owner := c.LocalWallet()
	if owner == nil || c.LocalCommitment == nil || c.RemoteCommitment == nil {
		return nil, errSTPRGBEvidenceMissing
	}
	facts := newSTPRGBReservationEvidence()
	facts.channel, facts.channelID, facts.network = c, c.ChannelId, GetChainParam().Name
	facts.height, facts.entropy = uint64(c.CommitHeight)+1, c.AssetEntropy
	facts.capturedStatus, facts.capturedHeight, facts.capturedResvID = c.Status, c.CommitHeight, c.ResvId
	facts.payCommitDigests = payRGBCommitDigests(c)
	if facts.payCommitDigests[0] != root.inventory {
		return nil, errSTPRGBEvidenceMissing
	}
	facts.walletID, facts.account = owner.GetId(), owner.GetSubAccount()
	facts.paymentKey = append([]byte(nil), owner.GetPaymentPubKey().SerializeCompressed()...)
	facts.requestHash = sha256.Sum256(request)
	facts.prepared = make(map[string][]byte)
	if prior != nil {
		if prior.channel != c || prior.channelID != c.ChannelId ||
			prior.capturedResvID != c.ResvId && prior.capturedResvID != 0 {
			return nil, errSTPRGBEvidenceMissing
		}
		// These are exact Bitcoin transaction bytes, not RGB proofs.
		for id, tx := range prior.prepared {
			facts.prepared[id] = append([]byte(nil), tx...)
		}
	}
	obligation := c.RemoteCommitment
	if old != nil {
		obligation = old.RemoteCommitment
	}
	if obligation != nil && obligation.CommitTx != nil {
		facts.oldRemoteTxID = obligation.CommitTx.TxID()
		proof := obligation.AssetProofs[rgb11wallet.Protocol]
		source := c
		if old != nil {
			source = old
		}
		facts.oldRemoteDigest = rgbLiveProofDigest(source, 2, proof)
		facts.oldRemoteExists = facts.oldRemoteDigest != sha256.Sum256(nil)
	}
	facts.manager = p
	facts.payIndex = root
	facts.archiveBound = true
	facts.archiveGeneration = p.stpArchive.generation.Load()
	facts.genesisHash = GetChainParam().GenesisHash.String()
	if resv != nil {
		if prior != nil {
			facts.archiveGeneration = prior.archiveGeneration
			facts.builtRGBMain = maps.Clone(prior.builtRGBMain)
		}
		facts.paymentReservation = resv
		facts.paymentOldChannel = resv.OldChannel
		facts.reservationID = resv.Id
		facts.reservationStatus = resv.Status
	}
	return facts, facts.useView().complete()
}

func stpRGBPublicFundingNameError(asset *indexer.AssetName, err error) error {
	switch {
	case errors.Is(err, ErrRGB11PublicIdentityMismatch):
		return err
	case errors.Is(err, dkvs.ErrRecordNotFound):
		return fmt.Errorf("%w: %s", ErrRGB11PublicRegistrationRequired, asset.String())
	default:
		return fmt.Errorf("%w: %v", ErrRGB11PublicDataUnavailable, err)
	}
}

// Resolve and copy the authenticated record outside the channel lock. Local
// signing phases cannot fall back to DKVS if the captured name is absent.
func (p *Manager) captureSTPRGBFundingName(f *stpRGBReservationEvidence, asset *indexer.AssetName) error {
	if asset == nil || asset.Protocol != rgb11wallet.Protocol {
		return nil
	}
	if _, err := dkvs.RGB11NameKey(asset.Ticker); err != nil {
		return ErrRGB11PublicIdentityMismatch
	}
	record, id, err := p.readRGB11Name(asset.Ticker)
	if err != nil {
		return err
	}
	copy := *record
	copy.Value = bytes.Clone(record.Value)
	copy.PubKey = bytes.Clone(record.PubKey)
	copy.Signature = bytes.Clone(record.Signature)
	copy.FeeProof = bytes.Clone(record.FeeProof)
	f.fundingName = &stpRGBFundingName{chain: *asset, contractID: id, record: &copy}
	return nil
}

func captureSTPRGBEvidence(channel *Channel, asset *indexer.AssetName, inputs []string,
	funding map[string][]byte, request []byte, prior *stpRGBReservationEvidence, old *Channel,
	ownerFrames ...*rgbReadyOwnerFrame) (*stpRGBReservationEvidence, [][]byte, [][]byte, error) {
	material := &channel.ChannelInDB
	var ownerFrame *rgbReadyOwnerFrame
	if len(ownerFrames) != 0 && ownerFrames[0] != nil {
		ownerFrame = ownerFrames[0]
		if channel.rgbOwnerRef.Load() != ownerFrame.ref || !ownerFrame.ref.matches(&channel.ChannelInDB) || channel.ResvId != 0 {
			return nil, nil, nil, errSTPRGBEvidenceMissing
		}
		material = ownerFrame.channel
		if ENABLE_TESTING {
			Log.Infof("RGB11 operation captures existing custody from exact owner frame")
		}
	}
	if ownerFrame == nil && channel.rgbOwnerRef.Load() != nil && len(material.AssetFunding[rgb11wallet.Protocol]) == 0 {
		var view stpAssetEvidenceView
		if prior != nil {
			view = prior.useView()
		}
		frame, err := channel.manager.channelFundingFrame(channel, view)
		if err != nil {
			return nil, nil, nil, err
		}
		material = frame
	}
	hasRGB := asset != nil && asset.Protocol == rgb11wallet.Protocol
	if !hasRGB {
		// An ordinary operation can carry forward the accepted inventory, but
		// cannot introduce RGB proof bytes or relabel an existing RGB carrier.
		accepted := material.AssetFunding[rgb11wallet.Protocol]
		if proposed := funding[rgb11wallet.Protocol]; len(proposed) != 0 && !bytes.Equal(proposed, accepted) &&
			(old == nil || !bytes.Equal(proposed, old.AssetFunding[rgb11wallet.Protocol])) {
			return nil, nil, nil, fmt.Errorf("non-RGB operation proposed replacement RGB channel funding")
		}
		if len(inputs) != 0 && len(accepted) != 0 {
			held, err := expansionRGBSources(accepted)
			if err != nil {
				return nil, nil, nil, err
			}
			for _, input := range inputs {
				if _, exists := held[input]; exists {
					return nil, nil, nil, ErrRGB11AssetPreservation
				}
			}
		}
	}
	hasRGB = hasRGB || len(material.AssetFunding[rgb11wallet.Protocol]) != 0 || len(funding[rgb11wallet.Protocol]) != 0
	if !hasRGB {
		for _, commit := range []*ChannelCommitment{material.LocalCommitment, material.RemoteCommitment} {
			if commit != nil && len(commit.AssetProofs[rgb11wallet.Protocol]) != 0 {
				hasRGB = true
			}
		}
	}
	if !hasRGB {
		return nil, nil, nil, nil
	}
	owner := channel.LocalWallet()
	if owner == nil || material.LocalCommitment == nil || material.RemoteCommitment == nil {
		return nil, nil, nil, fmt.Errorf("missing RGB capture owner or commitments")
	}
	f := newSTPRGBReservationEvidence()
	f.channel, f.channelID, f.network = channel, channel.ChannelId, GetChainParam().Name
	f.manager = channel.manager
	f.height, f.entropy = uint64(channel.CommitHeight)+1, channel.AssetEntropy
	f.capturedStatus, f.capturedHeight, f.capturedResvID = channel.Status, channel.CommitHeight, channel.ResvId
	f.capturedInventory = append([]byte(nil), material.AssetFunding[rgb11wallet.Protocol]...)
	f.capturedLocalProof = append([]byte(nil), material.LocalCommitment.AssetProofs[rgb11wallet.Protocol]...)
	f.capturedRemoteProof = append([]byte(nil), material.RemoteCommitment.AssetProofs[rgb11wallet.Protocol]...)
	if material != &channel.ChannelInDB || channel.rgbOwnerRef.Load() != nil {
		f.ownerFrame = true
		f.ownerScope, _ = rgbSTPIndexScope(channel)
		f.payCommitDigests = payRGBCommitDigests(channel)
	}
	f.walletID, f.account = owner.GetId(), owner.GetSubAccount()
	f.paymentKey = append([]byte(nil), owner.GetPaymentPubKey().SerializeCompressed()...)
	f.requestHash, f.selectedInputs = sha256.Sum256(request), append([]string(nil), inputs...)
	f.prepared = make(map[string][]byte)
	// Provenance belongs to this exact reservation, never a different channel.
	if prior != nil {
		if prior.channel != channel || prior.channelID != channel.ChannelId || prior.capturedResvID != channel.ResvId && prior.capturedResvID != 0 {
			return nil, nil, nil, fmt.Errorf("RGB evidence belongs to a different reservation")
		}
		for id, raw := range prior.prepared {
			f.prepared[id] = append([]byte(nil), raw...)
		}
	}
	var inventories, packages [][]byte
	for _, raw := range [][]byte{material.AssetFunding[rgb11wallet.Protocol], funding[rgb11wallet.Protocol]} {
		if len(raw) != 0 {
			inventories = append(inventories, append([]byte(nil), raw...))
		}
	}
	captureCommit := func(commit *ChannelCommitment) error {
		if commit == nil {
			return nil
		}
		if raw := commit.AssetProofs[rgb11wallet.Protocol]; len(raw) != 0 {
			packages = append(packages, append([]byte(nil), raw...))
			if err := f.captureConstructedProof(commit.CommitTx, raw, false); err != nil {
				return err
			}
		}
		if raw := commit.RecoveryProofs[rgb11wallet.Protocol]; len(raw) != 0 {
			packages = append(packages, append([]byte(nil), raw...))
		}
		if child := commit.AuxiliaryRecovery[rgb11wallet.Protocol]; child != nil {
			if raw := child.AssetProofs[rgb11wallet.Protocol]; len(raw) != 0 {
				packages = append(packages, append([]byte(nil), raw...))
				if err := f.captureConstructedProof(child.CommitTx, raw, false); err != nil {
					return err
				}
			}
		}
		var err error
		packages, err = f.captureRGBCommitSweeps(commit, packages)
		return err
	}
	for _, commit := range []*ChannelCommitment{material.LocalCommitment, material.RemoteCommitment} {
		if err := captureCommit(commit); err != nil {
			return nil, nil, nil, err
		}
	}
	remote := material.RemoteCommitment
	if old != nil {
		remote = old.RemoteCommitment
		if err := captureCommit(old.LocalCommitment); err != nil {
			return nil, nil, nil, err
		}
		if err := captureCommit(old.RemoteCommitment); err != nil {
			return nil, nil, nil, err
		}
		if raw := old.AssetFunding[rgb11wallet.Protocol]; len(raw) != 0 {
			inventories = append(inventories, append([]byte(nil), raw...))
		}
	}
	if remote != nil && remote.CommitTx != nil {
		f.oldRemoteTxID = remote.CommitTx.TxID()
		f.oldRemoteProof = append([]byte(nil), remote.AssetProofs[rgb11wallet.Protocol]...)
	}
	return f, inventories, packages, nil
}

// The shared sweep carries an RGB proof only for the exact server parent
// and its channel outputs. Locally captured bytes confer no mined status.
func (f *stpRGBReservationEvidence) captureRGBCommitSweeps(commit *ChannelCommitment, packages [][]byte) ([][]byte, error) {
	if len(commit.Others) == 0 {
		return packages, nil
	}
	var parent *rgb11wallet.ChannelPackage
	points := make(map[wire.OutPoint]bool)
	if raw := commit.AssetProofs[rgb11wallet.Protocol]; len(raw) != 0 && commit.CommitTx != nil {
		var err error
		parent, err = rgb11wallet.DecodeChannelPackage(raw)
		if err != nil {
			return nil, err
		}
		hash := commit.CommitTx.TxHash()
		for _, allocation := range parent.Steps[len(parent.Steps)-1].Assignments {
			points[wire.OutPoint{Hash: hash, Index: allocation.OutputIndex}] = true
		}
	}
	for _, sweep := range commit.Others {
		if sweep == nil {
			continue
		}
		raw := sweep.AssetProofs[rgb11wallet.Protocol]
		if len(raw) == 0 {
			// A group without RGB remains ordinary unless it spends an exact
			// allocation of this commitment.
			group := append(append([]*wire.MsgTx{sweep.CommitTx}, sweep.PrevTxs...), sweep.NextTxs...)
			for _, tx := range group {
				if tx == nil {
					continue
				}
				for _, input := range tx.TxIn {
					if input != nil && points[input.PreviousOutPoint] {
						return nil, fmt.Errorf("stored channel sweep omitted its RGB proof")
					}
				}
			}
			continue
		}
		if parent == nil || sweep.CommitTx == nil {
			return nil, fmt.Errorf("stored RGB sweep is missing its commitment or transaction")
		}
		child, err := rgb11wallet.DecodeChannelPackage(raw)
		if err != nil {
			return nil, err
		}
		context := parent.Steps[len(parent.Steps)-1].Context
		if context.Branch != "server" || context.Operation != string(STPOpCommit) {
			return nil, fmt.Errorf("stored RGB sweep requires its server commitment")
		}
		context.Branch, context.Operation = "other-sweep", string(STPOpForceClose)
		last := child.Steps[len(child.Steps)-1]
		if len(child.Steps) != len(parent.Steps)+1 || child.Version != parent.Version ||
			!reflect.DeepEqual(child.Funding, parent.Funding) || !reflect.DeepEqual(child.Steps[:len(parent.Steps)], parent.Steps) ||
			last.Context != context {
			return nil, fmt.Errorf("stored RGB sweep changed its exact commitment or branch")
		}
		if err := f.captureConstructedPackage(sweep.CommitTx, child); err != nil {
			return nil, err
		}
		packages = append(packages, bytes.Clone(raw))
	}
	return packages, nil
}

// Persisted commitment bytes are previously constructed, signed obligations,
// not arbitrary absent chain transactions. Match their canonical final tx and
// exact channel context before preserving their local Prepared provenance.
func (f *stpRGBReservationEvidence) captureConstructedProof(tx *wire.MsgTx, raw []byte, inventory bool) error {
	if len(raw) == 0 || tx == nil {
		return nil
	}
	if inventory {
		inv, err := rgb11wallet.DecodeChannelInventory(raw)
		if err != nil {
			return err
		}
		raw = inv.LastPackage
		if len(raw) == 0 {
			return nil
		}
	}
	pkg, err := rgb11wallet.DecodeChannelPackage(raw)
	if err != nil {
		return err
	}
	return f.captureConstructedPackage(tx, pkg)
}

func (f *stpRGBReservationEvidence) captureConstructedPackage(tx *wire.MsgTx, pkg *rgb11wallet.ChannelPackage) error {
	unsigned := tx.Copy()
	for _, input := range unsigned.TxIn {
		input.Witness = nil
	}
	var encoded bytes.Buffer
	if err := unsigned.Serialize(&encoded); err != nil {
		return err
	}
	if !bytes.Equal(encoded.Bytes(), pkg.Steps[len(pkg.Steps)-1].Tx) {
		return fmt.Errorf("stored RGB obligation changed its canonical parent")
	}
	for _, step := range pkg.Steps {
		if step.Context.ChannelID != f.channelID || step.Context.BitcoinNetwork != f.network || step.Context.Entropy != f.entropy {
			return fmt.Errorf("stored RGB obligation changed its captured channel context")
		}
	}
	// Matching the final transaction does not establish local provenance
	// for its entire history. Each ancestor needs independent capture or
	// positive chain facts, even when its RGB history is valid.
	f.prepared[unsigned.TxID()] = append([]byte(nil), encoded.Bytes()...)
	return nil
}

// A splice phase can reuse transaction bytes observed during discovery.
// Expansion also shares chain observations between discovery and collection.
type stpRGBSpliceReads struct {
	rgb11wallet.BitcoinEvidenceProvider
	genesis string
	raw     map[string][]byte
	facts   *stpRGBReservationEvidence
}

func (r *stpRGBSpliceReads) GetGenesisHash() (string, error) {
	return r.genesis, nil
}

func (r *stpRGBSpliceReads) GetRawTx(txid string) ([]byte, error) {
	if raw, ok := r.raw[txid]; ok {
		return bytes.Clone(raw), nil
	}
	raw, err := r.BitcoinEvidenceProvider.GetRawTx(txid)
	if err == nil && len(raw) != 0 {
		reader := bytes.NewReader(raw)
		tx := wire.NewMsgTx(wire.TxVersion)
		if tx.Deserialize(reader) == nil && reader.Len() == 0 && tx.TxID() == txid {
			r.raw[txid] = bytes.Clone(raw)
		}
	}
	return raw, err
}

func (r *stpRGBSpliceReads) GetTxStatus(id string) (*rgb11wallet.BitcoinTxStatus, error) {
	if r.facts == nil {
		return r.BitcoinEvidenceProvider.GetTxStatus(id)
	}
	fact, ok := r.facts.statuses[id]
	if !ok {
		fact.value, fact.err = r.BitcoinEvidenceProvider.GetTxStatus(id)
		r.facts.statuses[id] = fact
	}
	return fact.value, fact.err
}

func (r *stpRGBSpliceReads) GetOutspend(point string) (*rgb11wallet.BitcoinOutspend, error) {
	if r.facts == nil {
		return r.BitcoinEvidenceProvider.GetOutspend(point)
	}
	fact, ok := r.facts.outspends[point]
	if !ok {
		fact.value, fact.err = r.BitcoinEvidenceProvider.GetOutspend(point)
		r.facts.outspends[point] = fact
	}
	return fact.value, fact.err
}

func (r *stpRGBSpliceReads) GetUTXO(point string) (*rgb11wallet.BitcoinUTXO, error) {
	if r.facts == nil {
		return r.BitcoinEvidenceProvider.GetUTXO(point)
	}
	fact, ok := r.facts.utxos[point]
	if !ok {
		fact.value, fact.err = r.BitcoinEvidenceProvider.GetUTXO(point)
		r.facts.utxos[point] = fact
	}
	return fact.value, fact.err
}

type stpRGBMaterial struct {
	raw       []byte
	validator *rgb11wallet.RGB11ConsensusValidator
}

func stpRGBEvidenceMaterials(inventories, packages [][]byte) ([]stpRGBMaterial, []string, error) {
	var materials []stpRGBMaterial
	var points []string
	seen := make(map[[32]byte]bool)
	addMaterial := func(raw []byte, encodedReveals [][]byte) error {
		digest := sha256.New()
		var length [8]byte
		writeField := func(field []byte) {
			binary.BigEndian.PutUint64(length[:], uint64(len(field)))
			digest.Write(length[:])
			digest.Write(field)
		}
		writeField(raw)
		var reveals []seals.GraphBlindSeal
		for _, encoded := range encodedReveals {
			seal, err := seals.DecodeGraphBlindSeal(encoded)
			if err != nil {
				return err
			}
			reveals = append(reveals, seal)
			writeField(encoded)
		}
		var key [32]byte
		digest.Sum(key[:0])
		if !seen[key] {
			seen[key] = true
			materials = append(materials, stpRGBMaterial{raw, rgb11wallet.NewRGB11ValidatorWithReveals(reveals...)})
		}
		return nil
	}
	addSource := func(source rgb11wallet.ChannelFunding) error {
		points = append(points, source.OutPoint)
		return addMaterial(source.Consignment, source.Reveals)
	}
	for _, raw := range inventories {
		inv, err := rgb11wallet.DecodeChannelInventory(raw)
		if err != nil {
			return nil, nil, err
		}
		for _, source := range inv.Sources {
			if err := addSource(source); err != nil {
				return nil, nil, err
			}
		}
		if len(inv.LastPackage) != 0 {
			packages = append(packages, inv.LastPackage)
		}
	}
	for _, raw := range packages {
		pkg, err := rgb11wallet.DecodeChannelPackage(raw)
		if err != nil {
			return nil, nil, err
		}
		for _, source := range pkg.Funding {
			if err := addSource(source); err != nil {
				return nil, nil, err
			}
		}
		for _, step := range pkg.Steps {
			for _, source := range step.Sources {
				if err := addSource(source); err != nil {
					return nil, nil, err
				}
			}
			if err := addMaterial(step.Consignment, step.Reveals); err != nil {
				return nil, nil, err
			}
		}
	}
	return materials, points, nil
}

type stpRGBEvidenceKeys struct {
	txids, points map[string]bool
}

func stpRGBDiscoverEvidence(materials []stpRGBMaterial, sources []string,
	evidence rgb11wallet.BitcoinEvidenceProvider, afterEach func() error) (stpRGBEvidenceKeys, error) {
	keys := stpRGBEvidenceKeys{txids: make(map[string]bool), points: make(map[string]bool)}
	for _, point := range sources {
		keys.points[point] = true
	}
	for _, m := range materials {
		report, err := m.validator.ValidatePreparedHistoryConsignmentReport(context.Background(), m.raw, evidence)
		if err != nil {
			return keys, err
		}
		if afterEach != nil {
			if err := afterEach(); err != nil {
				return keys, err
			}
		}
		addAllocation := func(allocation rgb11wallet.ValidatedAllocation) {
			keys.points[allocation.OutPoint] = true
			if allocation.WitnessTxID != "" {
				keys.txids[allocation.WitnessTxID] = true
			}
		}
		for _, allocation := range report.HistoricalAllocations {
			addAllocation(allocation.Allocation)
		}
		for _, allocation := range report.Allocations {
			addAllocation(allocation)
		}
		for _, edge := range report.Consumers {
			if edge.WitnessTxID != "" {
				keys.txids[edge.WitnessTxID] = true
			}
		}
		for _, id := range report.WitnessTxIDs {
			keys.txids[id] = true
		}
	}
	for point := range keys.points {
		parsed, err := wire.NewOutPointFromString(point)
		if err != nil {
			return keys, err
		}
		keys.txids[parsed.Hash.String()] = true
	}
	return keys, nil
}

// stpRGBConfirmedHistory caches confirmed witnesses and outpoints whose
// spender is itself in a locally observed block. Unspent and mempool facts
// remain phase-local. An observed tip change drops the entire cache.
type stpRGBConfirmedHistory struct {
	generation uint64
	tip        RGB11L1ChainPoint
	raw        map[string]stpRGBRawFact
	status     map[string]stpRGBStatusFact
	spent      map[string]stpRGBOutspendFact
}

func (p *Manager) stpRGBObservedTip() RGB11L1ChainPoint {
	if p.status == nil {
		return RGB11L1ChainPoint{}
	}
	p.status.RLock()
	defer p.status.RUnlock()
	height := p.status.SyncHeightL1
	return RGB11L1ChainPoint{Height: int64(height), Hash: p.status.BlockHashMapL1[height]}
}

func (p *Manager) reuseRGBConfirmedHistory(f *stpRGBReservationEvidence, tip RGB11L1ChainPoint) bool {
	c := f.channel
	if c == nil || tip.Hash == "" {
		return false
	}
	state, release := p.lockRGBSTPRuntime(c)
	defer release()
	if state.history.tip == tip && state.history.generation == f.archiveGeneration {
		maps.Copy(f.rawTxs, state.history.raw)
		maps.Copy(f.statuses, state.history.status)
		for point, spend := range state.history.spent {
			f.outspends[point] = spend
			f.utxos[point] = stpRGBUTXOFact{} // authenticated spender, not an unknown/missing UTXO
		}
		return len(state.history.raw) != 0
	}
	return false
}

func (p *Manager) saveRGBConfirmedHistory(f *stpRGBReservationEvidence, tip RGB11L1ChainPoint) {
	c := f.channel
	if c == nil || tip.Hash == "" || p.status == nil {
		return
	}
	next := stpRGBConfirmedHistory{generation: f.archiveGeneration, tip: tip, raw: make(map[string]stpRGBRawFact),
		status: make(map[string]stpRGBStatusFact), spent: make(map[string]stpRGBOutspendFact)}
	p.status.RLock()
	defer p.status.RUnlock()
	if int64(p.status.SyncHeightL1) != tip.Height || p.status.BlockHashMapL1[int(tip.Height)] != tip.Hash {
		return
	}
	for id, status := range f.statuses {
		raw := f.rawTxs[id]
		if status.err != nil || status.value == nil || !status.value.Confirmed ||
			status.value.BlockHash == "" || status.value.BlockHeight < 0 || status.value.BlockHeight > tip.Height ||
			p.status.BlockHashMapL1[int(status.value.BlockHeight)] != status.value.BlockHash ||
			raw.err != nil || len(raw.raw) == 0 {
			continue
		}
		next.raw[id], next.status[id] = raw, status
	}
	verifiedSpenders := make(map[string]*wire.MsgTx)
	for point, spend := range f.outspends {
		if spend.err != nil || spend.value == nil || !spend.value.Spent || spend.value.SpendingTx == "" ||
			f.utxos[point].value != nil || f.utxos[point].err != nil {
			continue
		}
		id := spend.value.SpendingTx
		raw, confirmed := next.raw[id]
		if !confirmed {
			continue
		}
		tx, checked := verifiedSpenders[id]
		if !checked {
			tx = wire.NewMsgTx(wire.TxVersion)
			reader := bytes.NewReader(raw.raw)
			if tx.Deserialize(reader) != nil || reader.Len() != 0 || tx.TxID() != id {
				tx = nil
			}
			verifiedSpenders[id] = tx
		}
		if tx == nil {
			continue
		}
		for _, input := range tx.TxIn {
			if input.PreviousOutPoint.String() == point {
				next.spent[point] = spend
				break
			}
		}
	}
	state, release := p.lockRGBSTPRuntime(c)
	state.history = next
	release()
}

func (p *Manager) querySTPRGBFunding(f *stpRGBReservationEvidence, inventories, packages [][]byte) error {
	evidence, err := stpRGB11Evidence(p)
	if err != nil {
		return err
	}
	return p.querySTPRGBFundingOnSource(f, inventories, packages, rgb11wallet.ScopedBitcoinEvidence(evidence))
}

func (p *Manager) querySTPRGBFundingOnSource(f *stpRGBReservationEvidence, inventories, packages [][]byte,
	provider rgb11wallet.BitcoinEvidenceProvider) error {
	f.manager, f.archiveGeneration, f.archiveBound = p, p.stpArchive.generation.Load(), true
	tip := p.stpRGBObservedTip()
	reused := p.reuseRGBConfirmedHistory(f, tip)
	if err := queryRGBEvidence(f, inventories, packages, provider); err != nil {
		return err
	}
	if reused && p.stpRGBObservedTip() != tip {
		return fmt.Errorf("%w: Bitcoin tip changed while preparing channel proofs", errSTPRGBEvidenceMissing)
	}
	p.saveRGBConfirmedHistory(f, tip)
	return nil
}

func queryRGBEvidence(f *stpRGBReservationEvidence, inventories, packages [][]byte,
	evidence rgb11wallet.BitcoinEvidenceProvider) error {
	materials, sources, err := stpRGBEvidenceMaterials(inventories, packages)
	if err != nil {
		return err
	}
	if f.channel != nil {
		// Collect potential archive keys only. Nothing from an unaccepted peer
		// request is persisted here; checked funding/journal admission owns it.
		ids, err := referencedSTPChannelWitnesses(materials)
		if err != nil {
			return err
		}
		carriers, err := sourceSTPChannelWitnesses(f, sources, nil)
		if err != nil {
			return err
		}
		maps.Copy(ids, carriers)
		f.admissionWitnesses = ids
	}
	genesisHash := GetChainParam().GenesisHash.String()
	if provider, ok := evidence.(*indexerBitcoinEvidenceProvider); ok {
		if batch, supported := provider.bitcoinBatchRPC(); supported {
			used, err := querySTPRGBEvidenceBatch(f, materials, sources, batch, genesisHash)
			if used || err != nil {
				return err
			}
		}
	}

	f.genesisHash = genesisHash
	raw := make(map[string][]byte, len(f.rawTxs))
	for id, fact := range f.rawTxs {
		if fact.err == nil && len(fact.raw) != 0 {
			raw[id] = fact.raw
		}
	}
	evidence = &stpRGBSpliceReads{BitcoinEvidenceProvider: evidence, genesis: genesisHash, raw: raw, facts: f}
	keys, err := stpRGBDiscoverEvidence(materials, sources, evidence, nil)
	if err != nil {
		return err
	}
	for point := range keys.points {
		if _, ok := f.outspends[point]; !ok {
			value, queryErr := evidence.GetOutspend(point)
			if value != nil {
				copy := *value
				value = &copy
			}
			f.outspends[point] = stpRGBOutspendFact{value: value, err: queryErr}
		}
		if _, ok := f.utxos[point]; !ok {
			utxo, utxoErr := evidence.GetUTXO(point)
			if utxo != nil {
				copy := *utxo
				copy.PkScript = append([]byte(nil), copy.PkScript...)
				utxo = &copy
			}
			f.utxos[point] = stpRGBUTXOFact{value: utxo, err: utxoErr}
		}
	}
	for id := range keys.txids {
		if _, ok := f.rawTxs[id]; !ok {
			raw, queryErr := evidence.GetRawTx(id)
			f.rawTxs[id] = stpRGBRawFact{raw: bytes.Clone(raw), err: queryErr}
		}
		if _, ok := f.statuses[id]; !ok {
			status, statusErr := evidence.GetTxStatus(id)
			if status != nil {
				copy := *status
				status = &copy
			}
			f.statuses[id] = stpRGBStatusFact{value: status, err: statusErr}
		}
	}
	return verifySTPRGBEvidence(f, materials, sources, false)
}

func verifySTPRGBEvidence(f *stpRGBReservationEvidence, materials []stpRGBMaterial, sources []string, batched bool) error {
	// Core can tolerate an embedded Prepared witness after a resolver error;
	// sticky missing must reject any such network absence before the business
	// phase may sign, except for the exact locally constructed obligations.
	view := f.useView()
	keys, err := stpRGBDiscoverEvidence(materials, sources, view, view.complete)
	if err != nil {
		return err
	}
	if !batched {
		return view.complete()
	}
	for id := range keys.txids {
		if _, ok := f.rawTxs[id]; !ok {
			return fmt.Errorf("%w: transaction %s not covered by collection", errSTPRGBEvidenceMissing, id)
		}
	}
	for point := range keys.points {
		if _, ok := f.utxos[point]; !ok {
			return fmt.Errorf("%w: output %s not covered by collection", errSTPRGBEvidenceMissing, point)
		}
	}
	return view.complete()
}

func stpRGBPriorReservationEvidence(evidence *ChannelReservationEvidence) (*stpRGBReservationEvidence, error) {
	return evidence.stateForProtocol(rgb11wallet.Protocol)
}

// Only admitted funding, a new request or a prior proof can require
// private material. Never load the RGB index for a plain channel.
func needsChannelEvidence(c *Channel, name *indexer.AssetName, funding map[string][]byte) (bool, error) {
	if c == nil {
		return false, fmt.Errorf("missing channel evidence context")
	}
	c.Mutex.RLock()
	defer c.Mutex.RUnlock()
	if name != nil && name.Protocol == rgb11wallet.Protocol || hasRGBOwnerMaterial(c) ||
		len(c.AssetFunding[rgb11wallet.Protocol]) != 0 || len(funding[rgb11wallet.Protocol]) != 0 {
		return true, nil
	}
	for _, commit := range []*ChannelCommitment{c.LocalCommitment, c.RemoteCommitment} {
		if commit != nil && (len(commit.AssetProofs[rgb11wallet.Protocol]) != 0 || commit.AuxiliaryRecovery[rgb11wallet.Protocol] != nil) {
			return true, nil
		}
	}
	return false, nil
}

func ownsChannelMaterial(c *Channel, protocol string) bool {
	return protocol == rgb11wallet.Protocol && hasRGBOwnerMaterial(c)
}

func channelHasOwnedAssetMaterial(c *Channel) bool { return hasRGBOwnerMaterial(c) }

func detachChannelAssetOwners(c *Channel) func() {
	ref := c.rgbOwnerRef.Swap(nil)
	return func() { c.rgbOwnerRef.Store(ref) }
}

func (p *Manager) PrepareChannelSplicingEvidence(channel *Channel, asset *indexer.AssetName, inputs []string,
	funding map[string][]byte, request []byte, prior *ChannelReservationEvidence) (*ChannelReservationEvidence, error) {
	needed, err := needsChannelEvidence(channel, asset, funding)
	if err != nil || !needed {
		return nil, err
	}
	previous, err := stpRGBPriorReservationEvidence(prior)
	if err != nil {
		return nil, err
	}
	state, err := p.prepareRGBSpliceEvidence(channel, asset, inputs, funding, request, previous)
	return wrapChannelReservationEvidence(rgb11wallet.Protocol, state, err)
}

func (p *Manager) PreparePeerChannelSplicingIn(channel *Channel, asset *indexer.AssetName,
	inputs []string, funding map[string][]byte, request []byte, ordinary ...bool) (*ChannelReservationEvidence, *indexer.TickerInfo, error) {
	epoch := p.l1CarrierReorgEpoch.Load()
	material, err := decodeSTPSpliceFunding(asset, funding)
	if err != nil {
		return nil, nil, err
	}
	if material != nil {
		funding = material.inventory
	}
	needed, err := needsChannelEvidence(channel, asset, funding)
	if err != nil {
		return nil, nil, err
	}
	if !needed {
		if material != nil {
			return nil, nil, fmt.Errorf("missing peer splice funding adapter")
		}
		return nil, nil, nil
	}
	// The second flag is set only by the caller that observed a fresh Anchor input.
	state, ticker, err := p.prepareRGBPeerChannelSplicingIn(channel, asset, inputs, funding, request, len(ordinary) > 1 && ordinary[1])
	evidence, err := wrapChannelReservationEvidence(rgb11wallet.Protocol, state, err)
	if err == nil && material != nil {
		if evidence == nil || ticker == nil {
			return nil, nil, fmt.Errorf("missing peer splice funding evidence or metadata")
		}
		evidence.peerFunding = material
		if len(ordinary) != 0 && ordinary[0] && channel.IsPrivateChannel() {
			facts, err := stpRGBPriorReservationEvidence(evidence)
			if err != nil || facts == nil {
				return nil, nil, errSTPRGBEvidenceMissing
			}
			if err := p.admitRGBPeerSplice(channel, asset, inputs, material, facts, ticker, epoch); err != nil {
				return nil, nil, err
			}
		}
	}
	return evidence, ticker, err
}

func (p *Manager) PrepChannelSpliceEvidence(resv *SplicingReservation, request []byte) (*ChannelReservationEvidence, error) {
	if resv == nil {
		return nil, fmt.Errorf("missing splicing reservation")
	}
	if resv.Channel == nil {
		return nil, fmt.Errorf("missing splicing channel")
	}
	resv.Channel.Mutex.RLock()
	var name *indexer.AssetName
	if resv.AssetName != nil {
		copied := resv.AssetName.AssetName
		name = &copied
	}
	funding := cloneSTPAssetProofs(resv.AssetFunding)
	resv.Channel.Mutex.RUnlock()
	needed, err := needsChannelEvidence(resv.Channel, name, funding)
	if err != nil || !needed {
		return nil, err
	}
	state, err := p.prepRGBSpliceReserveEvidence(resv, request)
	return wrapChannelReservationEvidence(rgb11wallet.Protocol, state, err)
}

func (p *Manager) prepareChannelExpansionEvidence(channel *Channel, asset *indexer.AssetName,
	point string, request []byte, fresh bool) (*ChannelReservationEvidence, error) {
	return p.prepareExpandEvidence(channel, asset, point, request, nil, fresh)
}

func (p *Manager) prepareExpandEvidence(channel *Channel, asset *indexer.AssetName,
	point string, request []byte, reads *expandReads, fresh ...bool) (*ChannelReservationEvidence, error) {
	needed, err := needsChannelEvidence(channel, asset, nil)
	if err != nil || !needed {
		return nil, err
	}
	state, err := p.prepareRGBExpansionEvidence(channel, asset, point, request, reads, len(fresh) != 0 && fresh[0])
	return wrapChannelReservationEvidence(rgb11wallet.Protocol, state, err)
}

func (p *Manager) prepareSTPSpliceOutEvidence(channel *Channel, asset *indexer.AssetName, inputs []string,
	request []byte) (*ChannelReservationEvidence, error) {
	needed, err := needsChannelEvidence(channel, asset, nil)
	if err != nil || !needed {
		return nil, err
	}
	state, err := p.spliceOutEvidence(channel, asset, inputs, request)
	return wrapChannelReservationEvidence(rgb11wallet.Protocol, state, err)
}

func (p *Manager) PreparePeerChannelSplicingOut(channel *Channel, asset *indexer.AssetName, inputs []string,
	request []byte) (*ChannelReservationEvidence, *indexer.TickerInfo, error) {
	if err := ValidateSTPAsset(asset, STPOpSpliceOut); err != nil {
		return nil, nil, err
	}
	evidence, err := p.prepareSTPSpliceOutEvidence(channel, asset, inputs, request)
	if err != nil {
		return nil, nil, err
	}
	// Keep the generic ticker normalization for ordinary assets. A selected
	// protocol can choose a different authoritative ticker without changing
	// peer validation or adding work for unrelated cases.
	var ticker *indexer.TickerInfo
	if asset.Protocol == rgb11wallet.Protocol {
		ticker = (rgb11STPProtocol{}).peerSpliceOutTicker(p, channel, asset)
	} else {
		ticker = p.GetTickerInfo(asset)
	}
	if ticker == nil {
		return nil, nil, fmt.Errorf("ticker information not available for %s", asset.String())
	}
	return evidence, ticker, nil
}

// peerChannelFundingTicker reuses the proof evidence collected for the
// exact incoming message. The regular funding metadata entry remains unchanged.
func (p *Manager) peerChannelFundingTicker(channel *Channel, asset *indexer.AssetName,
	funding map[string][]byte, request []byte, evidence *stpRGBReservationEvidence) (*indexer.TickerInfo, error) {
	if evidence == nil || evidence.fundingName == nil || evidence.manager != p || evidence.channel != channel ||
		asset == nil || evidence.fundingName.chain != *asset || evidence.requestHash != sha256.Sum256(request) ||
		evidence.peerFundingHash != sha256.Sum256(funding[rgb11wallet.Protocol]) {
		return nil, fmt.Errorf("RGB funding metadata evidence does not match the request")
	}
	return p.getSTPFundingTickerInfo(asset, funding, evidence.newView())
}
