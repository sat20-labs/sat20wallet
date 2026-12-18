package wallet

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

// LoadClosedChannelForReopen reads the last closed state without installing a
// runtime, applying recovery, or replacing an unresolved signing obligation.
// Only a missing channel is a first opening; other read errors must fail closed.
func (p *Manager) LoadClosedChannelForReopen(channelID string) (*ChannelInDB, error) {
	if err := p.rejectUnfinishedChannelLifecycle(channelID); err != nil {
		return nil, err
	}
	stored, err := p.LoadChannelInDB(channelID)
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load previous channel %s: %w", channelID, err)
	}
	if stored.ChannelId != channelID || stored.CommitHeight < 0 || stored.CommitHeight == int(^uint(0)>>1) {
		return nil, fmt.Errorf("previous channel %s has invalid identity or commit height", channelID)
	}
	if stored.Status > CS_CLOSED {
		return nil, fmt.Errorf("channel %s is not closed; resume its pending lifecycle", channelID)
	}
	if recovered, err := p.loadSTPRevocationRecovery(stored); err != nil {
		return nil, err
	} else if recovered != nil {
		return nil, fmt.Errorf("channel %s has an unresolved revoked commitment; recover it before reopening", channelID)
	}
	// The normal prepared-recovery loader skips closed channels. Reopening must
	// still check the verified next-height obligation before replacing that state.
	if prepared, err := p.readSTPPreparedRecovery(&Channel{ChannelInDB: *stored}); err != nil {
		return nil, err
	} else if prepared != nil {
		return nil, fmt.Errorf("channel %s has an unresolved prepared commitment; recover it before reopening", channelID)
	}
	return stored, nil
}

var errPeerReviewUnavailable = errors.New("peer channel review unavailable")

// reviewPeerChannel distinguishes a normal open from force-close recovery.
// A normal pong, a failed read or a different peer cannot authorize opening.
func (p *Manager) reviewPeerChannel(w common.Wallet, id string) (*wwire.ReopenInfo, error) {
	c, err := p.captureClosedSingleUTXOTopup()
	if err != nil {
		return nil, err
	}
	if c.wallet.GetWalletId() != w.GetWalletId() || !c.wallet.GetPaymentPubKey().IsEqual(w.GetPaymentPubKey()) {
		return nil, fmt.Errorf("channel account changed")
	}
	req := &wwire.PingReq{PingRequest: wwire.PingRequest{MsgHeader: wwire.NewMsgHeader(), ReviewChannel: true, Mode: c.mode,
		PubKey: w.GetPaymentPubKey().SerializeCompressed(), NodeId: w.GetNodePubKey().SerializeCompressed()}}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	req.MsgId = hex.EncodeToString(nonce[:])
	raw, err := json.Marshal(req.PingRequest)
	if err != nil {
		return nil, err
	}
	req.Sig, err = w.SignMessageWithIndex(raw, 0)
	if err != nil {
		return nil, err
	}
	resp, err := c.client.SendPingReq(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errPeerReviewUnavailable, err)
	}
	if resp == nil || resp.Code != 0 || resp.PingResponse == nil || resp.ActionParam != id {
		return nil, fmt.Errorf("channel review unavailable for this account")
	}
	if resp.NextAction == wwire.STP_ACTION_SYNC {
		return nil, fmt.Errorf("active peer channel requires sync")
	}
	raw, err = resp.ReviewMessage(req.Sig)
	if err != nil {
		return nil, err
	}
	if err := VerifySignOfMessage(raw, resp.Sig, c.peer); err != nil {
		return nil, err
	}
	if resp.NextAction == "open" && resp.Reopen == nil {
		return nil, nil
	}
	info := resp.Reopen
	if resp.NextAction != wwire.STP_ACTION_REOPEN || info == nil || info.Fee == nil || info.ParentID == "" ||
		resp.CommitHeight < 0 || info.CloseID == "" || c.l1 == nil || !c.l1.IsTxConfirmed(info.CloseID) {
		return nil, fmt.Errorf("unverified channel close")
	}
	return info, nil
}

func (p *Manager) peerReopen(w common.Wallet, id, expected string) (*wwire.ReopenInfo, error) {
	info, err := p.reviewPeerChannel(w, id)
	if err != nil {
		return nil, err
	}
	if info == nil || expected != "" && info.ParentID != expected {
		return nil, fmt.Errorf("closed peer channel missing or changed")
	}
	return info, nil
}

// Only a dispatched top-up can be pending before the ordinary Open monitor.
type reopenFunding struct {
	ParentID string
	Topup    *closedSingleUTXOTopupRecord
}

func (p *Manager) pendingReopen(w common.Wallet, id string) *FundingReservation {
	for _, r := range p.GetFundingReservations() {
		if r != nil && r.Reopen != nil && r.Reopen.Topup != nil && r.WalletId == w.GetWalletId() && r.ChannelId == id {
			return r
		}
	}
	return nil
}

func (p *Manager) checkReopen(w common.Wallet, id string, saved *FundingReservation) error {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	return p.rejectUnfinishedChannelLifecycleLocked(id, w.GetWalletId(), w.GetPaymentPubKey().SerializeCompressed(), saved)
}
