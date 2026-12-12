package wallet

import (
	"bytes"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Observe only the original successful settlement reads. This wrapper does
// not serve cached facts back to the validator or issue a new request.
type ownedSpliceHistory struct {
	rgb11wallet.BitcoinEvidenceProvider
	facts *stpRGBReservationEvidence
	ids   map[string]bool
	bad   map[string]bool
}

func (p *Manager) spliceHistoryCapture(own *SplicingReservation, channel *Channel, owner common.Wallet,
	pkg *rgb11wallet.ChannelPackage) *ownedSpliceHistory {
	if own == nil || owner == nil || channel == nil || own.ChannelId != channel.ChannelId || !own.IsInitiator ||
		!own.NeedSendSplicingTx || own.SplicingTx == nil || own.AssetName == nil || len(pkg.Steps) != 1 {
		return nil
	}
	step := pkg.Steps[0]
	candidate, err := decodeRGB11BroadcastTx(step.Tx)
	if err != nil || step.Context.Operation != string(STPOpSpliceIn) || !sameRGB11UnsignedTx(candidate, own.SplicingTx) {
		return nil
	}
	scope, err := p.stpRGB11Scope(owner)
	if err != nil {
		return nil
	}
	ids := make(map[string]bool)
	for _, source := range step.Sources {
		if !txscript.IsPayToTaproot(source.PkScript) {
			continue // channel and peer roots are not the wallet's own inputs
		}
		if _, err := scope.ownSpliceRoot(source); err != nil {
			continue
		}
		if point, err := wire.NewOutPointFromString(source.OutPoint); err == nil && point.String() == source.OutPoint {
			ids[point.Hash.String()] = true // the existing initial-admission producer key
		}
	}
	if len(ids) == 0 {
		return nil
	}
	facts := newSTPRGBReservationEvidence()
	facts.channel, facts.channelID, facts.manager = channel, channel.ChannelId, p
	facts.archiveGeneration, facts.archiveBound = p.stpArchive.generation.Load(), true
	return &ownedSpliceHistory{facts: facts, ids: ids, bad: make(map[string]bool)}
}

func (h *ownedSpliceHistory) GetRawTx(id string) ([]byte, error) {
	raw, err := h.BitcoinEvidenceProvider.GetRawTx(id)
	if h.ids[id] && err == nil && len(raw) != 0 {
		if known := h.facts.rawTxs[id].raw; len(known) != 0 && !bytes.Equal(known, raw) {
			h.bad[id] = true
		}
		h.facts.rawTxs[id] = stpRGBRawFact{raw: bytes.Clone(raw)}
	}
	return raw, err
}

func (h *ownedSpliceHistory) GetTxStatus(id string) (*rgb11wallet.BitcoinTxStatus, error) {
	status, err := h.BitcoinEvidenceProvider.GetTxStatus(id)
	if h.ids[id] && err == nil && status != nil {
		if old := h.facts.statuses[id].value; old != nil &&
			(old.BlockHash != status.BlockHash || old.BlockHeight != status.BlockHeight || old.Confirmed != status.Confirmed) {
			h.bad[id] = true
		}
		captured := *status
		h.facts.statuses[id] = stpRGBStatusFact{value: &captured}
	}
	return status, err
}

func (h *ownedSpliceHistory) archive(p *Manager) {
	for id := range h.ids {
		status := h.facts.statuses[id].value
		if h.bad[id] || status == nil {
			continue // a successful candidate is never proof of mining
		}
		record := &stpRGBPaymentWitness{Tx: h.facts.rawTxs[id].raw, Mined: *status}
		if record.valid(id) {
			if err := p.rememberSTPRGBPaymentWitness(h.facts, id, record); err != nil {
				// The independently confirmed splice stays confirmed. Missing
				// immutable history still fails the later local proof gate.
				Log.Warningf("save confirmed splice history %s: %v", id, err)
			}
		}
	}
}
