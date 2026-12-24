package wallet

import (
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/wire"
	db "github.com/sat20-labs/indexer/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgbForceCloseReady struct {
	rgbSpliceReadyAt
	Mined RGB11L1ChainPoint
}

type rgbForceCloseReceipt struct {
	Ref           [32]byte
	Mined, Tip    RGB11L1ChainPoint
	Scope         string
	Revision      uint64
	Children      []RGB11L1ChainPoint
	ChildrenBound bool
}

func forceCloseBlocksCurrent(tip *bitcoinMonitorTip, receipt rgbForceCloseReceipt) (bool, error) {
	if !receipt.ChildrenBound {
		return false, nil
	}
	points := append([]RGB11L1ChainPoint{receipt.Mined}, receipt.Children...)
	checked := make(map[RGB11L1ChainPoint]bool, len(points))
	for _, wanted := range points {
		if wanted.Height <= 0 || wanted.Height > tip.point.Height || !canonicalSettlementTxID(wanted.Hash) {
			return false, nil
		}
		if checked[wanted] {
			continue
		}
		canonical, err := readL1CarrierPoint(tip, wanted.Height)
		if err != nil || canonical != l1CarrierPoint(wanted) {
			return false, err
		}
		checked[wanted] = true
	}
	return true, nil
}

func rgbForceReceiptKey(ref [32]byte) []byte {
	return []byte(fmt.Sprintf("%srgb11-force-receipt-%x", GetDBKeyPrefix(), ref))
}

func (p *Manager) forceCloseReady(ref [32]byte) (rgbForceCloseReady, bool) {
	if p.rgbManager == nil {
		return rgbForceCloseReady{}, false
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	at, ok := p.stpAssets.forceSettleReady[ref]
	if !ok || r.stopping || at.Epoch != p.l1CarrierReorgEpoch.Load() || at.Point != p.stpAssets.stpObservedTip.point {
		return rgbForceCloseReady{}, false
	}
	revision, err := p.spliceScopeRevision(at.Scope)
	return at, err == nil && revision == at.Revision
}

func (p *Manager) hasRGBForceWork() bool {
	for _, resv := range p.assetCloseWork() {
		if resv == nil || resv.Channel == nil {
			continue
		}
		resv.Channel.Mutex.RLock()
		needed := resv.RGBProofRef != ([32]byte{}) && resv.Channel.Status != CS_CLOSED_FORCELY && resv.Channel.Status != CS_CLOSED
		resv.Channel.Mutex.RUnlock()
		if needed {
			return true
		}
	}
	return false
}

// Only the existing shared Bitcoin monitor invokes this worker. The
// Channel phase consumes a height/readiness fact, never proof material.
func (p *Manager) processRGBForceCloses(ctx context.Context, tip *bitcoinMonitorTip) {
	if p.rgbManager == nil || tip == nil || tip.source == nil {
		return
	}
	fresh := make(map[[32]byte]rgbForceCloseReady)
	epoch := p.l1CarrierReorgEpoch.Load()
	for id, resv := range p.assetCloseWork() {
		if ctx.Err() != nil {
			return
		}
		if resv == nil || resv.Channel == nil {
			continue
		}
		resv.Channel.Mutex.RLock()
		ref := resv.RGBProofRef
		owner := resv.Channel.LocalWallet()
		resv.Channel.Mutex.RUnlock()
		if ref == ([32]byte{}) {
			continue
		}
		raw, err := p.db.Read([]byte(GetResvKey(RESV_TYPE_CLOSE, id)))
		var data ClosingDataInDB
		if err != nil || DecodeFromBytes(raw, &data) != nil || data.RGBProofRef != ref {
			continue
		}
		coop := ChannelStatus(data.Status) == CS_CLOSING_STARTED
		switch ChannelStatus(data.Status) {
		case CS_CLOSING_STARTED, CS_CLOSE_FORCELY_BROADCASTED, CS_CLOSE_FORCELY_CONFIRMED, CS_CLOSE_FORCELY_SWEEP_BROADCASTED, CS_CLOSE_FORCELY_SWEEP_CONFIRMED:
		default:
			continue
		}
		if ready, ok := p.forceCloseReady(ref); ok {
			fresh[ref] = ready
			continue
		}
		snapshot, err := p.LoadChannelInDB(data.ChannelId)
		if err != nil || snapshot.UpdateTime != data.Id {
			continue
		}
		if coop && snapshot.Status != CS_CLOSING_BROADCASTED && snapshot.Status != CS_CLOSING_CONFIRMED {
			continue // the original confirmed DeAnchor phase owns Bitcoin broadcast
		}
		scope := rgb11StorageScope(data.WalletId.Id, data.WalletId.SubAccountId)
		revision, err := p.spliceScopeRevision(scope)
		if err != nil {
			continue
		}
		at := rgbSpliceReadyAt{Point: tip.point, Epoch: epoch, Scope: scope, Revision: revision}
		channel := &Channel{ChannelInDB: *snapshot, manager: p, localWallet: owner}
		detached := &ClosingReservation{ClosingDataInDB: data, Channel: channel}
		detached.SetLocalWallet(owner)
		mined, err := p.settleRGBForceClose(detached, tip, at)
		if err != nil {
			if !errors.Is(err, errRGB11SpliceInPending) {
				Log.Warningf("RGB force-close settlement %d deferred: %v", id, err)
			}
			continue
		}
		fresh[ref] = rgbForceCloseReady{rgbSpliceReadyAt: at, Mined: mined}
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.stopping && p.l1CarrierReorgEpoch.Load() == epoch {
		p.stpAssets.forceSettleReady = fresh
	}
}

func confirmedRGBForceFacts(tx *wire.MsgTx, tip *bitcoinMonitorTip) (*rgb11CandidateEvidence, RGB11L1ChainPoint, error) {
	if tx == nil || !tx.HasWitness() {
		return nil, RGB11L1ChainPoint{}, errSTPRGBEvidenceMissing
	}
	provider := &indexerBitcoinEvidenceProvider{client: tip.source, genesis: GetChainParam().GenesisHash.String()}
	facts := newRGB11CandidateEvidence(provider)
	id := tx.TxID()
	facts.loadTxPair(id)
	state := facts.statuses[id]
	if state == nil || !state.Confirmed || state.BlockHeight <= 0 || state.BlockHeight > tip.point.Height {
		return nil, RGB11L1ChainPoint{}, errRGB11SpliceInPending
	}
	mined, err := readL1CarrierPoint(tip, state.BlockHeight)
	if err != nil || mined.Hash != state.BlockHash {
		return nil, RGB11L1ChainPoint{}, errRGB11SpliceInPending
	}
	witness, err := decodeRGB11BroadcastTx(facts.rawTxs[id])
	if err != nil || !equalSTPBitcoinTx(witness, tx) {
		return nil, RGB11L1ChainPoint{}, ErrRGB11AssetPreservation
	}
	facts.observedTip = &rgb11wallet.BitcoinTip{Height: tip.point.Height, BlockHash: tip.point.Hash}
	facts.spliceIn = &rgb11SpliceInEvidence{txid: id} // pin branch, no synthetic input observations
	return facts, RGB11L1ChainPoint(mined), nil
}

func (p *Manager) settleRGBForceClose(resv *ClosingReservation, tip *bitcoinMonitorTip,
	at rgbSpliceReadyAt) (RGB11L1ChainPoint, error) {
	none := RGB11L1ChainPoint{}
	ref := resv.RGBProofRef
	key := rgbForceReceiptKey(ref)
	if raw, err := p.db.Read(key); err == nil {
		var saved rgbForceCloseReceipt
		if DecodeFromBytes(raw, &saved) != nil || saved.Ref != ref || saved.Mined.Height <= 0 ||
			saved.Tip.Height < saved.Mined.Height || !canonicalSettlementTxID(saved.Tip.Hash) {
			return none, errSTPRGBEvidenceMissing
		}
		if saved.Scope == at.Scope && saved.Revision == at.Revision {
			current, err := forceCloseBlocksCurrent(tip, saved)
			if err != nil {
				return none, err
			}
			if current {
				return saved.Mined, nil
			}
		}
	} else if !errors.Is(err, db.ErrKeyNotFound) {
		return none, err
	}
	proof, err := p.readRGBCloseProof(&resv.Channel.ChannelInDB, &resv.ClosingDataInDB)
	if err != nil {
		return none, err
	}
	facts, mined, err := confirmedRGBForceFacts(resv.CloseTx, tip)
	if err != nil {
		return none, err
	}
	var children []RGB11L1ChainPoint
	coop := ChannelStatus(resv.Status) == CS_CLOSING_STARTED
	if !coop && !resv.IsInitiator {
		remote := resv.Channel.RemoteCommitment
		if remote == nil || remote.CommitTx == nil || remote.CommitTx.TxID() != resv.CloseTx.TxID() {
			return none, errSTPRGBEvidenceMissing
		}
		if remote.DeAnchorTx != nil {
			if _, err := p.readConfirmedPeerBurn(remote.DeAnchorTx.TxID()); err != nil {
				return none, errRGB11SpliceInPending
			}
		}
		needsOthers := !resv.Channel.IsInitiator
		if !needsOthers {
			proofs, err := p.forceCloseProofMap(&resv.Channel.ChannelInDB, &resv.ClosingDataInDB)
			if err != nil {
				return none, err
			}
			if _, needsOthers, err = peerObservationPackageLocked(resv, proofs); err != nil {
				return none, err
			}
		}
		if needsOthers {
			for _, other := range remote.Others {
				if other == nil || other.CommitTx == nil || len(other.AssetProofs[rgb11wallet.Protocol]) == 0 {
					continue
				}
				exact, childMined, err := confirmedRGBForceFacts(other.CommitTx, tip)
				if err != nil {
					return none, err
				}
				if err := (rgb11STPProtocol{}).importChannelSettlement(p, other.CommitTx,
					other.AssetProofs[rgb11wallet.Protocol], nil, exact); err != nil {
					return none, err
				}
				children = append(children, childMined)
			}
		}
	}
	if !coop {
		if err := p.importPreparedFundingBy(resv.Channel, rgb11wallet.Protocol, false); err != nil {
			return none, err
		}
	}
	if err := (rgb11STPProtocol{}).importChannelSettlement(p, resv.CloseTx, proof, nil, facts); err != nil {
		return none, err
	}
	revision, err := p.spliceScopeRevision(at.Scope)
	if err != nil || revision != at.Revision || p.l1CarrierReorgEpoch.Load() != at.Epoch {
		return none, errRGB11SpliceInPending
	}
	receipt := rgbForceCloseReceipt{Ref: ref, Mined: mined, Tip: tip.point, Scope: at.Scope,
		Revision: at.Revision, Children: children, ChildrenBound: true}
	raw, err := EncodeToBytes(&receipt)
	if err != nil {
		return none, err
	}
	return mined, p.db.Write(key, raw)
}
