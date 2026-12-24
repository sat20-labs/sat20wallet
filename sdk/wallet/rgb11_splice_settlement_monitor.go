package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	db "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgbSpliceReadyAt struct {
	Point    RGB11L1ChainPoint
	Epoch    uint64
	Scope    string
	Revision uint64
}

type rgbSpliceMonitorReceipt struct {
	Ref      [32]byte
	Mined    RGB11L1ChainPoint
	Tip      RGB11L1ChainPoint
	Scope    string
	Revision uint64
}

func rgbSpliceScopeKey(scope string) []byte {
	return []byte(GetDBKeyPrefix() + "rgb11-splice-scope-" + scope)
}

// This key advances only in the owner-local projection swap/undo batch.
func stageRGBSpliceScopeSwap(batch db.WriteBatch, scope string) error {
	var revision [8]byte
	binary.BigEndian.PutUint64(revision[:], uint64(newUTXOLockRevision()))
	return batch.Put(rgbSpliceScopeKey(scope), revision[:])
}

func (p *Manager) spliceScopeRevision(scope string) (uint64, error) {
	raw, err := p.db.Read(rgbSpliceScopeKey(scope))
	if errors.Is(err, db.ErrKeyNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(raw) != 8 {
		return 0, errSTPRGBEvidenceMissing
	}
	return binary.BigEndian.Uint64(raw), nil
}

func rgbSpliceMonitorKey(ref [32]byte) []byte {
	return []byte(fmt.Sprintf("%srgb11-splice-monitor-%x", GetDBKeyPrefix(), ref))
}

func rgbSpliceMonitorRef(c *Channel, data *SplicingDataInDB) ([32]byte, error) {
	if c == nil || c.ChannelId != data.ChannelId || data.SplicingTx == nil ||
		!data.SplicingTx.HasWitness() || data.AnchorTx == nil || len(data.AssetProofs[rgb11wallet.Protocol]) == 0 ||
		data.AssetName == nil || data.AssetName.Protocol != rgb11wallet.Protocol {
		return [32]byte{}, errSTPRGBEvidenceMissing
	}
	owner := c.LocalWallet()
	if owner == nil || owner.GetWalletId() != data.WalletId {
		return [32]byte{}, errSTPRGBEvidenceMissing
	}
	var signed bytes.Buffer
	if err := data.SplicingTx.Serialize(&signed); err != nil {
		return [32]byte{}, err
	}
	key := sha256.Sum256(owner.GetPaymentPubKey().SerializeCompressed())
	hash := sha256.New()
	fmt.Fprintf(hash, "%s:%s:%d:%d:%x:%s:%s:", GetChainParam().Name, c.ChannelId, c.FundingTime,
		data.Id, key, data.AssetName.String(), data.AnchorTx.TxID())
	fmt.Fprintf(hash, "%s:%s:", data.DestAddr, data.OldChanPoint)
	proof := sha256.Sum256(data.AssetProofs[rgb11wallet.Protocol])
	signedHash := sha256.Sum256(signed.Bytes())
	hash.Write(signedHash[:])
	hash.Write(proof[:])
	var ref [32]byte
	hash.Sum(ref[:0])
	return ref, nil
}

// MarkSpliceSettlement binds the complete signed splice and Anchor once,
// before releasing the local old commitment secret.
func (p *Manager) MarkSpliceSettlement(resv *SplicingReservation) error {
	if resv == nil || resv.Channel == nil || !resv.NeedSendSplicingTx || resv.InReq == nil ||
		resv.InReq.Reason == SPLICING_REASON_REMOTE || len(resv.InReq.PreTxInputs) != 0 || resv.AssetName == nil ||
		len(resv.AssetProofs[rgb11wallet.Protocol]) == 0 || !useRGBSpliceSnapshot(resv.Channel, resv.AssetName) {
		return nil
	}
	ref, err := rgbSpliceMonitorRef(resv.Channel, &resv.SplicingDataInDB)
	if err != nil {
		return err
	}
	resv.SettlementRef = ref
	return nil
}

// Core may broadcast before returning the final ACK. Protect only the
// signed RGB change until settlement promotes its marker to a confirmed one.
func (p *Manager) sendSpliceInAck(peer NodeRPCClient, resv *SplicingReservation) error {
	change := resv.SplicingChangeOutput
	if !p.clientRGB11SpliceIn(resv) || change == nil || change.GetAsset(&resv.AssetName.AssetName).Sign() <= 0 {
		return peer.SendSplicingInRevokeAndAckReq(resv)
	}
	point := change.OutPointStr
	if point == "" {
		return ErrRGB11AssetPreservation
	}
	protect := func() error {
		if p.utxoLockerL1.IsLocked(point) {
			return ErrUtxoReserved
		}
		return p.utxoLockerL1.LockUtxo(point, common.UtxoLockRGBPending)
	}
	if native, ok := peer.(*NodeClient); ok {
		resp, err := native.sendSpliceInAck(resv, protect)
		if resp != nil && resp.Code != 0 {
			return errors.Join(err, p.utxoLockerL1.UnlockUtxo(point))
		}
		return err
	}
	// Other transports don't expose a parsed rejection. A lost response
	// cannot prove that the peer didn't broadcast.
	if err := protect(); err != nil {
		return err
	}
	return peer.SendSplicingInRevokeAndAckReq(resv)
}

func ordinaryPrivateSpliceOut(resv *SplicingReservation) bool {
	return resv != nil && resv.Channel != nil && resv.Channel.IsPrivateChannel() && resv.OutReq != nil &&
		resv.OutReq.Reason == SPLICING_REASON_LOCAL && len(resv.OutReq.PreTxInputs) == 0
}

func scopedRGBSpliceOut(resv *SplicingReservation) bool {
	return ordinaryPrivateSpliceOut(resv) && resv.AssetName != nil && useRGBSpliceSnapshot(resv.Channel, resv.AssetName)
}

func ordinaryBTCExit(resv *SplicingReservation) bool {
	return ordinaryPrivateSpliceOut(resv) && resv.AssetName != nil && IsPlainAsset(resv.AssetName) &&
		len(resv.PreTxs) == 0 && !resv.StubIsSet && len(resv.OutReq.Utxos) == 0
}

// BTC input selection draws from the plain funding group and channel
// point. Neither those nor the supplied fee inputs may use an RGB carrier.
func (root *rgbSTPIndexRoot) checkBTCExit(c *Channel, fees []string) error {
	if c.ChanPoint == nil || len(root.facts[c.ChanPoint.OutPointStr]) != 0 {
		return errSTPRGBEvidenceMissing
	}
	for _, output := range c.FundingUtxos[PLAIN_ASSET] {
		if output == nil || len(root.facts[output.OutPointStr]) != 0 {
			return errSTPRGBEvidenceMissing
		}
	}
	for _, point := range fees {
		if len(root.facts[point]) != 0 {
			return errSTPRGBEvidenceMissing
		}
	}
	return nil
}

// MarkSpliceOutSettlement binds the signed BTC withdrawal to its exact
// DeAnchor; the shared monitor only acts after the existing broadcast state.
func (p *Manager) MarkSpliceOutSettlement(resv *SplicingReservation) error {
	if !scopedRGBSpliceOut(resv) || len(resv.AssetProofs) != 1 {
		return nil // other proof-backed operations keep their existing settlement
	}
	ref, err := rgbSpliceMonitorRef(resv.Channel, &resv.SplicingDataInDB)
	if err != nil {
		return err
	}
	resv.SettlementRef = ref
	return nil
}

func (p *Manager) SaveSpliceOutSnapshot(resv *SplicingReservation) error {
	if resv == nil || resv.Channel == nil {
		return fmt.Errorf("splicing channel is missing")
	}
	c := resv.Channel
	// A plain/non-RGB withdrawal may still renew commitments containing
	// existing RGB allocations. Do not downgrade already owned custody.
	if !ordinaryPrivateSpliceOut(resv) || !scopedRGBSpliceOut(resv) && c.rgbOwnerRef.Load() == nil {
		return p.SaveChannelToDB(c)
	}
	if err := p.saveRuntimeChannel(c, true); err != nil {
		return err
	}
	if ordinaryBTCExit(resv) {
		p.publishRGBCommit(&resv.RevocationInfo)
	}
	p.backupChannel(c)
	return nil
}

func (p *Manager) spliceSettlementReady(ref [32]byte) bool {
	if p.rgbManager == nil || ref == ([32]byte{}) {
		return false
	}
	r := p.rgbManager.scopeStates
	r.mu.RLock()
	defer r.mu.RUnlock()
	at, ok := p.stpAssets.spliceSettleReady[ref]
	if !ok || r.stopping || at.Epoch != p.l1CarrierReorgEpoch.Load() || at.Point != p.stpAssets.stpObservedTip.point {
		return false
	}
	revision, err := p.spliceScopeRevision(at.Scope)
	return err == nil && revision == at.Revision
}

func (rgb11STPProtocol) spliceSettlementState(p *Manager, resv *SplicingReservation) stpSpliceSettlementState {
	if resv.SettlementRef == ([32]byte{}) {
		return stpSpliceUnmanaged
	}
	if !p.spliceSettlementReady(resv.SettlementRef) {
		return stpSpliceWaiting
	}
	return stpSpliceReady
}

func (rgb11STPProtocol) spliceInChecksJointConfirmation(p *Manager, resv *SplicingReservation) bool {
	return p.clientRGB11SpliceIn(resv)
}

func (owner rgb11STPProtocol) finishMonitoredSplice(p *Manager, resv *SplicingReservation,
	remaining func(map[string][]byte) error) (bool, error) {
	switch owner.spliceSettlementState(p, resv) {
	case stpSpliceUnmanaged:
		return false, nil
	case stpSpliceWaiting:
		return true, errRGB11SpliceInPending
	}
	// The owner has already imported RGB. Do not replay its proof when
	// the channel imports the remaining protocols for this splice.
	if proofs := hideRGBProof(resv.AssetProofs); len(proofs) != 0 {
		return true, remaining(proofs)
	}
	return true, nil
}

// Use the same L1 action monitor wake. The detached reservation is loaded
// from the exact existing signed record, not mutable negotiation state.
func (p *Manager) processRGBSplices(ctx context.Context, tip *bitcoinMonitorTip) {
	if p.rgbManager == nil || tip == nil || tip.source == nil {
		return
	}
	fresh := make(map[[32]byte]rgbSpliceReadyAt)
	epoch := p.l1CarrierReorgEpoch.Load()
	for id, resv := range p.assetSpliceWork() {
		if ctx.Err() != nil {
			return
		}
		if resv == nil || resv.Channel == nil {
			continue
		}
		resv.Channel.Mutex.RLock()
		ref := resv.SettlementRef
		resv.Channel.Mutex.RUnlock()
		if ref == ([32]byte{}) {
			continue
		}
		raw, err := p.db.Read([]byte(GetResvKey(RESV_TYPE_SPLICING, id)))
		var data SplicingDataInDB
		if err != nil || DecodeFromBytes(raw, &data) != nil || data.SettlementRef != ref {
			continue
		}
		switch data.Status {
		case RS_SPLICINGIN_BROADCASTED, RS_SPLICINGIN_CONFIRMED, RS_SPLICINGOUT_BROADCASTED:
		case RS_CLOSED:
			// The recipient batch already durably closed this reservation.
			// Allow the still-live channel loop to consume its notification.
			if !data.AssetRecipientBound || data.DestAddr == "" {
				continue
			}
		default:
			continue
		}
		scope := rgb11StorageScope(data.WalletId.Id, data.WalletId.SubAccountId)
		revision, revErr := p.spliceScopeRevision(scope)
		if revErr != nil {
			Log.Warningf("read RGB splice scope revision: %v", revErr)
			continue
		}
		at := rgbSpliceReadyAt{Point: tip.point, Epoch: epoch, Scope: scope, Revision: revision}
		if p.spliceSettlementReady(data.SettlementRef) {
			fresh[data.SettlementRef] = at
			continue
		}
		if err := p.settleRGBSpliceAtTip(ctx, &data, tip, at); err != nil {
			if !errors.Is(err, errRGB11SpliceInPending) {
				Log.Warningf("RGB splice settlement %d deferred: %v", id, err)
			}
			continue
		}
		fresh[data.SettlementRef] = at
	}
	r := p.rgbManager.scopeStates
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.stopping && p.l1CarrierReorgEpoch.Load() == epoch {
		p.stpAssets.spliceSettleReady = fresh
	}
}

func (p *Manager) settleRGBSpliceAtTip(ctx context.Context, data *SplicingDataInDB, tip *bitcoinMonitorTip, at rgbSpliceReadyAt) error {
	c := p.GetChannel(data.ChannelId)
	if c == nil {
		return errRGB11SpliceInPending
	}
	c.Mutex.RLock()
	ref, err := rgbSpliceMonitorRef(c, data)
	owner := c.LocalWallet()
	c.Mutex.RUnlock()
	if err != nil || ref != data.SettlementRef {
		return errSTPRGBEvidenceMissing
	}
	key := rgbSpliceMonitorKey(ref)
	old, err := p.db.Read(key)
	needsReplay := false
	if err == nil {
		var saved rgbSpliceMonitorReceipt
		if DecodeFromBytes(old, &saved) != nil || saved.Ref != ref || saved.Mined.Height <= 0 ||
			saved.Tip.Height < saved.Mined.Height || !canonicalSettlementTxID(saved.Tip.Hash) {
			return errSTPRGBEvidenceMissing
		}
		if saved.Mined.Height > tip.point.Height {
			return errRGB11SpliceInPending
		}
		canonical, err := readL1CarrierPoint(tip, saved.Mined.Height)
		if err != nil {
			return err
		}
		if canonical == l1CarrierPoint(saved.Mined) && saved.Scope == at.Scope && saved.Revision == at.Revision {
			return nil
		}
		// The witnessed block or the local account projection changed.
		// The owner may reapply only its same exact signed transaction.
		needsReplay = true
	} else if !errors.Is(err, db.ErrKeyNotFound) {
		return err
	} else if data.Status == RS_CLOSED {
		return errSTPRGBEvidenceMissing // closed and receipt are one batch
	}
	rawProof := data.AssetProofs[rgb11wallet.Protocol]
	pkg, err := rgb11wallet.DecodeChannelPackage(rawProof)
	if err != nil {
		return err
	}
	op := STPOpSpliceIn
	if data.Status == RS_SPLICINGOUT_BROADCASTED || data.Status == RS_CLOSED {
		op = STPOpSpliceOut
	}
	own := &SplicingReservation{SplicingDataInDB: *data}
	var facts *rgb11CandidateEvidence
	if op == STPOpSpliceOut && data.AssetRecipientBound {
		facts, err = p.boundSpliceFacts(ctx, own, tip, needsReplay)
	} else {
		facts, err = p.confirmRGBSpliceTx(data.SplicingTx, pkg, op, tip)
	}
	if err != nil {
		if errors.Is(err, errRGB11SpliceInPending) && data.Status == RS_SPLICINGIN_BROADCASTED &&
			p.clientRGB11SpliceIn(own) && p.readSTPRGBIndex(c) == nil {
			if history := p.spliceHistoryCapture(own, c, owner, pkg); history != nil {
				history.archiveParents(p, tip, pkg)
			}
		}
		return err
	}
	writeReceipt := func(batch db.WriteBatch) error {
		revision, revErr := p.spliceScopeRevision(at.Scope)
		if revErr != nil || revision != at.Revision || p.l1CarrierReorgEpoch.Load() != at.Epoch {
			return errRGB11SpliceInPending
		}
		status := facts.statuses[data.SplicingTx.TxID()]
		record := rgbSpliceMonitorReceipt{Ref: ref,
			Mined: RGB11L1ChainPoint{Height: status.BlockHeight, Hash: status.BlockHash}, Tip: tip.point,
			Scope: at.Scope, Revision: at.Revision}
		encoded, err := EncodeToBytes(&record)
		if err != nil {
			return err
		}
		if batch != nil {
			return batch.Put(key, encoded)
		}
		return p.db.Write(key, encoded)
	}
	importSettlement := func() error {
		return (rgb11STPProtocol{}).importChannelSettlement(p, data.SplicingTx, rawProof, own, facts)
	}
	if op == STPOpSpliceOut && data.AssetRecipientBound {
		return (rgb11STPProtocol{}).settleSpliceRecipient(p, own, importSettlement, func(batch db.WriteBatch) error {
			closed := *data
			closed.Status = RS_CLOSED
			encoded, err := EncodeToBytes(&closed)
			if err != nil {
				return err
			}
			if err := batch.Put([]byte(GetResvKey(RESV_TYPE_SPLICING, closed.Id)), encoded); err != nil {
				return err
			}
			return writeReceipt(batch)
		})
	}
	if err := importSettlement(); err != nil {
		return err
	}
	return writeReceipt(nil)
}

// The shared recipient consumer already authenticated the full witness in
// its canonical block. Reuse that exact observation instead of another
// raw-transaction/status pair. Do not manufacture a block or a local credit.
func (p *Manager) boundSpliceFacts(ctx context.Context, resv *SplicingReservation,
	tip *bitcoinMonitorTip, reapply bool) (*rgb11CandidateEvidence, error) {
	point, err := rgbSpliceRecipientPoint(resv)
	if err != nil {
		return nil, err
	}
	raw, err := p.db.Read(rgb11SpliceRecipientCompleteKey(point))
	if errors.Is(err, db.ErrKeyNotFound) {
		return nil, errRGB11SpliceInPending
	}
	if err != nil {
		return nil, err
	}
	complete, err := readRGB11SpliceCompletion(raw)
	if err != nil {
		return nil, err
	}
	record, err := readRGB11SpliceRecipient(rgb11SpliceRecipientKey(point), complete.Receipt)
	if err != nil || record.Channel != resv.ChannelId ||
		!bytes.Equal(record.Package, resv.AssetProofs[rgb11wallet.Protocol]) {
		return nil, ErrRGB11AssetPreservation
	}
	witness, err := decodeRGB11BroadcastTx(complete.Witness)
	if err != nil || !equalSTPBitcoinTx(witness, resv.SplicingTx) {
		return nil, ErrRGB11AssetPreservation
	}
	if complete.Mined.Height > tip.point.Height {
		return nil, errRGB11SpliceInPending
	}
	canonical, err := readL1CarrierPoint(tip, complete.Mined.Height)
	if err != nil {
		return nil, err
	}
	if canonical != complete.Mined {
		return nil, errRGB11SpliceInPending
	}
	if reapply {
		if _, err := p.refreshOneConsumedSplice(ctx, tip, point, l1SpliceWitness{mined: canonical, wtxid: witness.WitnessHash().String()}); err != nil {
			return nil, err
		}
	}
	id := witness.TxID()
	provider := &indexerBitcoinEvidenceProvider{client: tip.source, genesis: GetChainParam().GenesisHash.String()}
	facts := newRGB11CandidateEvidence(provider)
	facts.rawTxs[id] = complete.Witness
	facts.statuses[id] = &rgb11wallet.BitcoinTxStatus{TxID: id, Confirmed: true, BlockHeight: canonical.Height,
		BlockHash: canonical.Hash, Confirmations: tip.point.Height - canonical.Height + 1}
	facts.observedTip = &rgb11wallet.BitcoinTip{Height: tip.point.Height, BlockHash: tip.point.Hash}
	// Enforce the exact observed branch on subsequent proof use. There are
	// no synthetic input outspends here; an empty source map only pins txid.
	facts.spliceIn = &rgb11SpliceInEvidence{txid: id}
	return facts, nil
}
