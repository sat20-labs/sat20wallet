package wallet

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// This quote is a reviewable unsigned ordinary wallet transfer, not a funding
// reservation, a promise about the old balance, or permission to spend it.
type closedSingleUTXOTopupQuote struct {
	QuoteID       string            `json:"quoteId"`
	WalletID      int64             `json:"walletId"`
	AccountIndex  uint32            `json:"accountIndex"`
	Network       string            `json:"network"`
	PaymentKey    string            `json:"paymentKey"`
	PeerKey       string            `json:"peerKey"`
	ChannelID     string            `json:"channelId"`
	OldParentID   string            `json:"oldParentId"`
	Amount        int64             `json:"amount"`
	WalletFee     int64             `json:"walletFee"`
	RequiredInput int64             `json:"requiredInput"`
	FeeRate       int64             `json:"feeRate"`
	FeeConfig     *ChannelFeeConfig `json:"feeConfig"`
	UnsignedTx    string            `json:"unsignedTx"`
}

// Track only a transfer already sent or awaiting a definitive broadcast result.
type closedSingleUTXOTopupRecord struct {
	Quote     string `json:"quote"`
	SignedRaw string `json:"signedRaw"`
	TxID      string `json:"txId"`
	Vout      uint32 `json:"vout"`
}

type closedSingleUTXOTopupContext struct {
	wallet  common.Wallet
	client  NodeRPCClient
	l1      IndexerRPCClient
	l2      IndexerRPCClient
	locker  *UtxoLocker
	peer    []byte
	network string
	mode    string
}

func (p *Manager) captureClosedSingleUTXOTopup() (*closedSingleUTXOTopupContext, error) {
	if p == nil {
		return nil, fmt.Errorf("wallet manager is unavailable")
	}
	p.channelIdentityMu.RLock()
	defer p.channelIdentityMu.RUnlock()
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	if p.wallet == nil || p.serverNode == nil || p.serverNode.client == nil || p.serverNode.Pubkey == nil {
		return nil, fmt.Errorf("wallet or server is unavailable; no funds were moved")
	}
	c := &closedSingleUTXOTopupContext{wallet: p.wallet.Clone(), client: p.serverNode.client, locker: p.utxoLockerL1, peer: append([]byte(nil), p.serverNode.Pubkey.SerializeCompressed()...)}
	if p.cfg != nil {
		c.network = p.cfg.Chain
		c.mode = p.cfg.Mode
	}
	if manager := p.l1IndexerClient; manager != nil {
		manager.mutex.RLock()
		c.l1 = manager.active
		if c.l1 == nil && len(manager.indexers) != 0 {
			c.l1 = manager.indexers[0]
		}
		manager.mutex.RUnlock()
	}
	if manager := p.l2IndexerClient; manager != nil {
		manager.mutex.RLock()
		c.l2 = manager.active
		if c.l2 == nil && len(manager.indexers) != 0 {
			c.l2 = manager.indexers[0]
		}
		manager.mutex.RUnlock()
	}
	if c.wallet == nil || c.wallet.GetPaymentPubKey() == nil || c.wallet.GetNodePubKey() == nil {
		return nil, fmt.Errorf("wallet signer is unavailable")
	}
	return c, nil
}

// Caller holds channelIdentityMu while checking and using the captured signer.
func (p *Manager) closedSingleUTXOIdentityMatches(c *closedSingleUTXOTopupContext) bool {
	p.mutex.RLock()
	defer p.mutex.RUnlock()
	network := ""
	if p.cfg != nil {
		network = p.cfg.Chain
	}
	return p.wallet != nil && p.serverNode != nil && p.serverNode.Pubkey != nil &&
		p.wallet.GetWalletId() == c.wallet.GetWalletId() && p.wallet.GetPaymentPubKey() != nil &&
		p.wallet.GetPaymentPubKey().IsEqual(c.wallet.GetPaymentPubKey()) &&
		bytes.Equal(p.serverNode.Pubkey.SerializeCompressed(), c.peer) && network == c.network && p.utxoLockerL1 == c.locker
}

func (p *Manager) closedSingleUTXOQuoteChannel(c *closedSingleUTXOTopupContext, channelID string) (*ChannelInDB, error) {
	if p.db == nil {
		return nil, fmt.Errorf("local closed-channel state is unavailable; a seed cannot recreate it")
	}
	if active := p.GetActiveChannelWithId(channelID); active != nil {
		return nil, fmt.Errorf("this channel is still active; peer unavailability is not a confirmed close")
	}
	stored, err := p.LoadChannelInDB(channelID)
	if err != nil {
		return nil, err
	}
	if stored.ChannelId != channelID || stored.Status != CS_CLOSED_FORCELY || stored.CommitHeight < 0 || len(stored.Contract) != 0 || !stored.IsInitiator ||
		stored.LocalWalletId != c.wallet.GetId() || stored.LocalChanCfg.WalletId != c.wallet.GetSubAccount() || stored.LocalChanCfg.PaymentKey == nil ||
		!stored.LocalChanCfg.PaymentKey.IsEqual(c.wallet.GetPaymentPubKey()) || stored.RemoteChanCfg.PaymentKey == nil ||
		!bytes.Equal(stored.RemoteChanCfg.PaymentKey.SerializeCompressed(), c.peer) || stored.RemoteCommitment == nil || stored.RemoteCommitment.CommitTx == nil {
		return nil, fmt.Errorf("exact local closed channel and old parent are required; a seed cannot recreate them")
	}
	if withdrawal, err := p.storedWithdrawal(stored); err != nil {
		return nil, err
	} else if withdrawal != nil && withdrawal.Status != RS_CLOSED {
		return nil, fmt.Errorf("closed channel withdrawal is pending")
	}
	return stored, p.checkClosedCommitments(stored)
}

func (p *Manager) checkClosedCommitments(stored *ChannelInDB) error {
	if record, err := p.loadSTPRevocationRecovery(stored); err != nil {
		return err
	} else if record != nil {
		return fmt.Errorf("revoked commitment recovery is pending")
	}
	if record, err := p.readSTPPreparedRecovery(&Channel{ChannelInDB: *stored}); err != nil {
		return err
	} else if record != nil {
		return fmt.Errorf("prepared commitment recovery is pending")
	}
	return nil
}

func closedSingleUTXOQuoteID(q closedSingleUTXOTopupQuote) string {
	q.QuoteID = ""
	raw, _ := json.Marshal(q)
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func parseClosedSingleUTXOQuote(raw string) (*closedSingleUTXOTopupQuote, error) {
	var q closedSingleUTXOTopupQuote
	if json.Unmarshal([]byte(raw), &q) != nil || q.ChannelID == "" || q.OldParentID == "" || q.PaymentKey == "" || q.PeerKey == "" ||
		q.FeeConfig == nil || q.Amount <= 0 || q.WalletFee < 0 || q.FeeRate <= 0 || q.Amount > math.MaxInt64-q.WalletFee ||
		q.RequiredInput != q.Amount+q.WalletFee || q.UnsignedTx == "" || q.QuoteID != closedSingleUTXOQuoteID(q) {
		return nil, fmt.Errorf("invalid or incomplete single-UTXO funding quote")
	}
	return &q, nil
}

func (p *Manager) quoteClosedSingleUTXOTopup(c *closedSingleUTXOTopupContext, feeRate int64) (*closedSingleUTXOTopupQuote, *wire.MsgTx, *txscript.MultiPrevOutFetcher, error) {
	channelID, err := GetP2WSHaddress(c.peer, c.wallet.GetPaymentPubKey().SerializeCompressed())
	if err != nil {
		return nil, nil, nil, err
	}
	stored, err := p.closedSingleUTXOQuoteChannel(c, channelID)
	if err != nil && !errors.Is(err, indexer.ErrKeyNotFound) {
		return nil, nil, nil, err
	}
	saved := p.pendingReopen(c.wallet, channelID)
	if err := p.checkReopen(c.wallet, channelID, saved); err != nil {
		return nil, nil, nil, err
	}
	var expected string
	if stored != nil {
		expected = stored.RemoteCommitment.CommitTx.TxID()
	}
	// Online approval verifies the actual closing transaction. The server's
	// commitment is only required for an offline withdrawal suggestion.
	info, err := p.peerReopen(c.wallet, channelID, expected)
	if err != nil {
		if errors.Is(err, errPeerReviewUnavailable) {
			if saved != nil {
				return nil, nil, nil, fmt.Errorf("server is offline; the original top-up remains pending; no alternative withdrawal was chosen")
			}
			if stored != nil {
				hint, hintErr := p.closedSingleUTXOOfflineHint(c, stored)
				if hintErr != nil {
					return nil, nil, nil, hintErr
				}
				return nil, nil, nil, errors.New(hint)
			}
		}
		return nil, nil, nil, err
	}
	p.channelIdentityMu.RLock()
	current := p.closedSingleUTXOIdentityMatches(c)
	p.channelIdentityMu.RUnlock()
	if !current {
		return nil, nil, nil, fmt.Errorf("wallet, account, peer or network changed; request a new quote")
	}
	parentID := info.ParentID
	var savedQuote *closedSingleUTXOTopupQuote
	var savedRecord *closedSingleUTXOTopupRecord
	if saved != nil {
		savedRecord = saved.Reopen.Topup
		original, err := parseClosedSingleUTXOQuote(savedRecord.Quote)
		if err != nil || original.ChannelID != channelID || original.OldParentID != parentID || original.WalletID != c.wallet.GetId() || original.AccountIndex != c.wallet.GetSubAccount() || original.Network != c.network ||
			original.PaymentKey != hex.EncodeToString(c.wallet.GetPaymentPubKey().SerializeCompressed()) || original.PeerKey != hex.EncodeToString(c.peer) || original.FeeRate != feeRate {
			return nil, nil, nil, fmt.Errorf("prepared top-up identity or approved fee rate changed; retain its original transaction")
		}
		savedQuote = original
	} else {
		_, _, err := p.prepareClosedReopenFunding(channelID, NewFromOpenChannelFee(info.Fee), closedReopenExistingFundingOnly)
		if err == nil {
			return nil, nil, nil, fmt.Errorf("existing channel funding is available; reopen without adding Bitcoin")
		}
		if !errors.Is(err, errClosedChannelFundingApprovalRequired) {
			return nil, nil, nil, err
		}
	}

	if feeRate <= 0 {
		return nil, nil, nil, fmt.Errorf("a positive explicit fee rate is required")
	}
	feeClient, ok := c.client.(ChannelOpenFeeRPCClient)
	if !ok {
		return nil, nil, nil, fmt.Errorf("server does not provide a channel fee quote")
	}
	fees, err := feeClient.GetChannelOpenFeeReq()
	if err != nil {
		return nil, nil, nil, err
	}
	if fees == nil || !fees.Valid || fees.OpenFee == nil {
		return nil, nil, nil, fmt.Errorf("server returned invalid channel fees")
	}
	feeCfg := NewFromOpenChannelFee(fees.OpenFee)
	if feeCfg.ManageFee < 0 || feeCfg.MortgageFee < 0 || feeCfg.CommitmentFee < 0 || feeCfg.MinReserveSats < 0 ||
		feeCfg.ManageFee > math.MaxInt64-feeCfg.MortgageFee || feeCfg.ManageFee+feeCfg.MortgageFee > math.MaxInt64-feeCfg.CommitmentFee-MIN_AVAILABLE_VALUE || feeCfg.FeeToDAO() < 0 {
		return nil, nil, nil, fmt.Errorf("server returned invalid channel fee amounts")
	}
	amount := feeCfg.MinCapacity()
	if fees.MinCapacity > amount {
		amount = fees.MinCapacity
	}
	if c.l1 == nil || c.locker == nil {
		return nil, nil, nil, fmt.Errorf("Bitcoin account is unavailable")
	}
	if savedQuote != nil {
		if savedQuote.Amount < amount {
			return nil, nil, nil, fmt.Errorf("server now requires a larger output; retain the original prepared transaction pending review")
		}
		tx, err := DecodeMsgTx(savedRecord.SignedRaw)
		if err != nil {
			return nil, nil, nil, err
		}
		if err = validateClosedSingleUTXOTopupRaw(savedQuote, savedRecord, tx); err != nil {
			return nil, nil, nil, err
		}
		fetcher := txscript.NewMultiPrevOutFetcher(nil)
		for _, input := range tx.TxIn {
			output, readErr := c.l1.GetTxOutput(input.PreviousOutPoint.String())
			if readErr != nil || output == nil {
				return nil, nil, nil, fmt.Errorf("prepared top-up input is unavailable")
			}
			fetcher.AddPrevOut(input.PreviousOutPoint, &output.OutValue)
		}
		if err = p.revalidateClosedSingleUTXOInputs(c, tx, fetcher); err != nil {
			return nil, nil, nil, err
		}
		if err = VerifySignedTx(tx, fetcher); err != nil {
			return nil, nil, nil, err
		}
		p.channelIdentityMu.RLock()
		matches := p.closedSingleUTXOIdentityMatches(c)
		for _, input := range tx.TxIn {
			if p.isL1ManagedInputProtected(input.PreviousOutPoint.String()) {
				matches = false
			}
		}
		p.channelIdentityMu.RUnlock()
		if !matches {
			return nil, nil, nil, fmt.Errorf("prepared top-up account or asset protection changed")
		}
		unsigned, err := DecodeMsgTx(savedQuote.UnsignedTx)
		return savedQuote, unsigned, fetcher, err
	}
	dest := []*SendAssetInfo{{Address: channelID, AssetName: &indexer.ASSET_PLAIN_SAT, AssetAmt: indexer.NewDefaultDecimal(0), Value: amount}}
	tx, fetcher, fee, err := p.BuildBatchSendTxV3_btc(c.wallet.GetAddress(), nil, dest, feeRate, nil, true, false, false)
	if err != nil {
		return nil, nil, nil, err
	}
	if fee < 0 || amount > math.MaxInt64-fee {
		return nil, nil, nil, fmt.Errorf("invalid ordinary wallet transfer fee")
	}
	unsigned, err := EncodeMsgTx(tx)
	if err != nil {
		return nil, nil, nil, err
	}
	id := c.wallet.GetWalletId()
	q := &closedSingleUTXOTopupQuote{WalletID: id.Id, AccountIndex: id.SubAccountId, Network: c.network, PaymentKey: hex.EncodeToString(c.wallet.GetPaymentPubKey().SerializeCompressed()), PeerKey: hex.EncodeToString(c.peer), ChannelID: channelID, OldParentID: parentID, Amount: amount, WalletFee: fee, RequiredInput: amount + fee, FeeRate: feeRate, FeeConfig: feeCfg, UnsignedTx: unsigned}
	q.QuoteID = closedSingleUTXOQuoteID(*q)
	p.channelIdentityMu.RLock()
	matches := p.closedSingleUTXOIdentityMatches(c)
	p.channelIdentityMu.RUnlock()
	if !matches {
		return nil, nil, nil, fmt.Errorf("wallet, account, peer or network changed; request a new quote")
	}
	return q, tx, fetcher, nil
}

func (p *Manager) QuoteClosedChannelSingleUTXOTopup(feeRate int64) (string, error) {
	c, err := p.captureClosedSingleUTXOTopup()
	if err != nil {
		return "", err
	}
	q, _, _, err := p.quoteClosedSingleUTXOTopup(c, feeRate)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(q)
	return string(raw), err
}

func closedSingleUTXOTopupResult(record *closedSingleUTXOTopupRecord, phase string) string {
	raw, _ := json.Marshal(struct {
		TxID  string `json:"txId"`
		Phase string `json:"phase"`
	}{record.TxID, phase})
	return string(raw)
}

func (p *Manager) ConfirmClosedChannelSingleUTXOTopup(rawQuote string) (string, error) {
	release, gateErr := p.beginChannelAssetWrite("")
	if gateErr != nil {
		return "", gateErr
	}
	defer release()

	if p == nil {
		return "", fmt.Errorf("wallet manager is unavailable")
	}
	approved, err := parseClosedSingleUTXOQuote(rawQuote)
	if err != nil {
		return "", err
	}
	if !p.closedSpendMu.TryLock() {
		return "", fmt.Errorf("closed channel operation in progress")
	}
	defer p.closedSpendMu.Unlock()
	p.l1SendMu.Lock()
	defer p.l1SendMu.Unlock()
	c, err := p.captureClosedSingleUTXOTopup()
	if err != nil {
		return "", err
	}
	id := c.wallet.GetWalletId()
	if approved.WalletID != id.Id || approved.AccountIndex != id.SubAccountId || approved.Network != c.network ||
		approved.PaymentKey != hex.EncodeToString(c.wallet.GetPaymentPubKey().SerializeCompressed()) || approved.PeerKey != hex.EncodeToString(c.peer) {
		return "", fmt.Errorf("funding approval belongs to a different wallet, account, peer or network")
	}
	// Repeated confirmation resumes only the exact already-approved signed raw.
	if saved := p.pendingReopen(c.wallet, approved.ChannelID); saved != nil {
		record := saved.Reopen.Topup
		if saved.Reopen.ParentID != approved.OldParentID || record == nil || record.Quote != rawQuote {
			return "", fmt.Errorf("another exact top-up is already pending; do not add BTC again")
		}
		signed, decodeErr := DecodeMsgTx(record.SignedRaw)
		if decodeErr != nil {
			return "", decodeErr
		}
		if err := validateClosedSingleUTXOTopupRaw(approved, record, signed); err != nil {
			return "", err
		}
		if c.l1 == nil {
			return "", fmt.Errorf("Bitcoin evidence is unavailable")
		}
		if observed, lookupErr := c.l1.GetRawTx(record.TxID); lookupErr == nil {
			if observed != record.SignedRaw {
				return "", fmt.Errorf("observed transaction differs from the approved signed bytes")
			}
			return closedSingleUTXOTopupResult(record, "broadcast"), nil
		}
		// Missing/uncertain delivery may be retried only by explicit confirmation
		// of these same bytes, after fresh account, chain and online revalidation.
		revalidated, _, _, recheckErr := p.quoteClosedSingleUTXOTopup(c, approved.FeeRate)
		if recheckErr != nil {
			return "", recheckErr
		}
		current, _ := json.Marshal(revalidated)
		if string(current) != rawQuote {
			return "", fmt.Errorf("original prepared quote changed; no transaction was sent")
		}
		return p.broadcastClosedSingleUTXOTopup(c, saved, record)
	}
	q, tx, fetcher, err := p.quoteClosedSingleUTXOTopup(c, approved.FeeRate)
	if err != nil {
		return "", err
	}
	current, _ := json.Marshal(q)
	if string(current) != rawQuote {
		return "", fmt.Errorf("quote, selected inputs, amount or fees changed; review and confirm a new quote")
	}
	// The channel can change while refreshing the quote and input evidence.
	if current, readErr := p.LoadChannelInDB(q.ChannelID); readErr == nil {
		if current.Status != CS_CLOSED_FORCELY || current.RemoteCommitment == nil || current.RemoteCommitment.CommitTx == nil || current.RemoteCommitment.CommitTx.TxID() != q.OldParentID {
			return "", fmt.Errorf("reviewed closing parent changed before signing")
		}
	} else if !errors.Is(readErr, indexer.ErrKeyNotFound) {
		return "", readErr
	}
	if err = p.revalidateClosedSingleUTXOInputs(c, tx, fetcher); err != nil {
		return "", err
	}
	p.channelIdentityMu.RLock()
	if !p.closedSingleUTXOIdentityMatches(c) {
		p.channelIdentityMu.RUnlock()
		return "", fmt.Errorf("account changed before signing; approval cancelled")
	}
	for _, input := range tx.TxIn {
		if p.isL1SendInputProtected(input.PreviousOutPoint.String()) {
			p.channelIdentityMu.RUnlock()
			return "", fmt.Errorf("quoted wallet input is now protected; request a new quote")
		}
	}
	signed, err := SignTxWithWallet(c.wallet, tx, fetcher)
	p.channelIdentityMu.RUnlock()
	if err != nil {
		return "", err
	}
	if err = VerifySignedTx(signed, fetcher); err != nil {
		return "", err
	}
	signedRaw, err := EncodeMsgTx(signed)
	if err != nil {
		return "", err
	}
	record := &closedSingleUTXOTopupRecord{Quote: rawQuote, SignedRaw: signedRaw, TxID: signed.TxID(), Vout: 0}
	return p.broadcastClosedSingleUTXOTopup(c, nil, record)
}

func (p *Manager) revalidateClosedSingleUTXOInputs(c *closedSingleUTXOTopupContext, tx *wire.MsgTx, fetcher *txscript.MultiPrevOutFetcher) error {
	sourceScript, err := GetPkScriptFromAddress(c.wallet.GetAddress())
	if err != nil {
		return err
	}
	if !txscript.IsPayToTaproot(sourceScript) {
		return fmt.Errorf("top-up source must be the ordinary P2TR account wallet")
	}
	seen := make(map[string]bool, len(tx.TxIn))
	inputs := make([]string, 0, len(tx.TxIn))
	for _, input := range tx.TxIn {
		outpoint := input.PreviousOutPoint.String()
		if seen[outpoint] {
			return fmt.Errorf("duplicate quoted wallet input")
		}
		seen[outpoint] = true
		actual, readErr := c.l1.GetTxOutput(outpoint)
		expected := fetcher.FetchPrevOutput(input.PreviousOutPoint)
		if readErr != nil || actual == nil || expected == nil || actual.HasAsset() || actual.Value() != expected.Value ||
			!bytes.Equal(actual.OutValue.PkScript, sourceScript) || !bytes.Equal(actual.OutValue.PkScript, expected.PkScript) {
			return fmt.Errorf("quoted wallet input %s changed or is not plain account BTC", outpoint)
		}
		inputs = append(inputs, outpoint)
	}
	existing, err := c.l1.GetExistingUtxos(inputs)
	if err != nil {
		return err
	}
	found := make(map[string]bool, len(existing))
	for _, outpoint := range existing {
		found[outpoint] = true
	}
	for _, outpoint := range inputs {
		if !found[outpoint] {
			return fmt.Errorf("quoted wallet input %s is no longer unspent", outpoint)
		}
	}
	return nil
}

func (p *Manager) broadcastClosedSingleUTXOTopup(c *closedSingleUTXOTopupContext, saved *FundingReservation, record *closedSingleUTXOTopupRecord) (string, error) {
	tx, err := DecodeMsgTx(record.SignedRaw)
	if err != nil || tx == nil || tx.TxID() != record.TxID {
		return "", fmt.Errorf("persisted top-up transaction is invalid")
	}
	q, err := parseClosedSingleUTXOQuote(record.Quote)
	if err != nil {
		return "", err
	}
	if err = validateClosedSingleUTXOTopupRaw(q, record, tx); err != nil {
		return "", err
	}
	if err = c.l1.TestRawTx_Bitcoin([]string{record.SignedRaw}); err != nil {
		return "", err
	}
	p.channelIdentityMu.RLock()
	matches := p.closedSingleUTXOIdentityMatches(c) && !p.hasPendingLockWithExpand(q.ChannelID)
	if matches {
		for _, input := range tx.TxIn {
			if p.isL1ManagedInputProtected(input.PreviousOutPoint.String()) {
				matches = false
			}
		}
	}
	p.channelIdentityMu.RUnlock()
	if !matches {
		return "", fmt.Errorf("account, pending lifecycle or asset protection changed")
	}
	if err := p.checkReopen(c.wallet, q.ChannelID, saved); err != nil {
		return "", err
	}
	txid, broadcastErr := c.l1.BroadCastTx(tx)
	if broadcastErr != nil && !isBroadcastResultUnknown(broadcastErr) {
		return "", broadcastErr
	}
	phase := "broadcast_inflight"
	if broadcastErr == nil && txid == record.TxID {
		phase = "broadcast"
		err = c.locker.recordAcceptedBitcoinBroadcast(tx)
	} else {
		err = c.locker.LockUtxosWithTx(tx)
	}
	if saved == nil {
		r := &FundingReservation{FundingDataInDB: FundingDataInDB{
			ReservationBase: NewReservationBase(p.GenerateNewResvId(), true, RS_INIT, c.wallet),
			ChannelId:       q.ChannelID, Reopen: &reopenFunding{ParentID: q.OldParentID, Topup: record},
		}}
		err = errors.Join(err, p.SaveWalletReservation(r))
		p.AddResv(r)
	}
	if phase == "broadcast" {
		p.wakeChannelHeartbeat()
	}
	return closedSingleUTXOTopupResult(record, phase), err
}

func validateClosedSingleUTXOTopupRaw(q *closedSingleUTXOTopupQuote, record *closedSingleUTXOTopupRecord, tx *wire.MsgTx) error {
	if tx == nil || record.Vout != 0 || len(tx.TxOut) == 0 || tx.TxOut[0].Value != q.Amount || tx.TxID() != record.TxID {
		return fmt.Errorf("persisted top-up output does not match its approved quote")
	}
	script, err := GetPkScriptFromAddress(q.ChannelID)
	if err != nil {
		return err
	}
	if !bytes.Equal(tx.TxOut[0].PkScript, script) {
		return fmt.Errorf("persisted top-up does not pay the exact channel")
	}
	unsigned := tx.Copy()
	for _, input := range unsigned.TxIn {
		input.Witness = nil
	}
	raw, err := EncodeMsgTx(unsigned)
	if err != nil || raw != q.UnsignedTx {
		return fmt.Errorf("persisted top-up changed its approved unsigned transaction")
	}
	return nil
}

func (p *Manager) checkClosedTopup(w common.Wallet, saved *FundingReservation) (*TxOutput, error) {
	record := saved.Reopen.Topup
	if record == nil || saved.WalletId != w.GetWalletId() {
		return nil, fmt.Errorf("missing top-up or incorrect wallet")
	}
	q, err := parseClosedSingleUTXOQuote(record.Quote)
	if err != nil {
		return nil, err
	}
	id := w.GetWalletId()
	if q.WalletID != id.Id || q.AccountIndex != id.SubAccountId || q.ChannelID != saved.ChannelId || q.OldParentID != saved.Reopen.ParentID || q.PaymentKey != hex.EncodeToString(w.GetPaymentPubKey().SerializeCompressed()) {
		return nil, fmt.Errorf("persisted top-up identity does not match its original owner")
	}
	tx, err := DecodeMsgTx(record.SignedRaw)
	if err != nil {
		return nil, err
	}
	if err = validateClosedSingleUTXOTopupRaw(q, record, tx); err != nil {
		return nil, err
	}
	c, err := p.captureClosedSingleUTXOTopup()
	if err != nil {
		return nil, err
	}
	if c.wallet.GetWalletId() != w.GetWalletId() || !c.wallet.GetPaymentPubKey().IsEqual(w.GetPaymentPubKey()) ||
		q.PeerKey != hex.EncodeToString(c.peer) || q.Network != c.network || c.l1 == nil || c.l2 == nil {
		return nil, fmt.Errorf("captured account, peer or network changed")
	}
	height, err := c.l1.GetTxHeight(record.TxID)
	if err != nil || height <= 0 {
		return nil, fmt.Errorf("top-up confirmation pending: %v", err)
	}
	raw, err := c.l1.GetRawTx(record.TxID)
	if err != nil || raw != record.SignedRaw {
		return nil, fmt.Errorf("top-up exact raw pending: %v", err)
	}
	outpoint := fmt.Sprintf("%s:%d", record.TxID, record.Vout)
	existing, err := c.l1.GetExistingUtxos([]string{outpoint})
	if err != nil || len(existing) != 1 || existing[0] != outpoint {
		return nil, fmt.Errorf("top-up unspent pending: %v", err)
	}
	output, err := c.l1.GetTxOutput(outpoint)
	if err != nil || output == nil || output.OutPointStr != outpoint || output.HasAsset() || output.Value() != q.Amount || !bytes.Equal(output.OutValue.PkScript, tx.TxOut[0].PkScript) {
		return nil, fmt.Errorf("top-up exact output pending: %v", err)
	}
	if _, err = c.l2.GetAscendData(outpoint); err == nil {
		return nil, fmt.Errorf("approved top-up output is already ascended")
	} else if !errors.Is(err, indexer.ErrKeyNotFound) && err.Error() != "not found" && err.Error() != fmt.Sprintf("GetAscendData %s not found", outpoint) {
		return nil, fmt.Errorf("top-up ascend state pending: %v", err)
	}
	p.channelIdentityMu.RLock()
	matches := p.closedSingleUTXOIdentityMatches(c) && !p.isL1ManagedInputProtected(outpoint)
	p.channelIdentityMu.RUnlock()
	if !matches {
		return nil, fmt.Errorf("top-up account or asset state pending")
	}
	return output, nil
}

// Canonical confirmed close and C2's strict package/signature checker only
// determine the offline hint. This never creates a withdrawal choice or signs.
func (p *Manager) closedSingleUTXOOfflineHint(c *closedSingleUTXOTopupContext, stored *ChannelInDB) (string, error) {
	parentID := stored.RemoteCommitment.CommitTx.TxID()
	if c.l1 == nil || !c.l1.IsTxConfirmed(parentID) {
		return "", fmt.Errorf("exact server closing parent is not confirmed; no BTC may be added")
	}
	height, err := c.l1.GetTxHeight(parentID)
	if err != nil || height <= 0 {
		return "", fmt.Errorf("confirmed server closing height is unavailable")
	}
	raw, err := c.l1.GetRawTx(parentID)
	if err != nil {
		return "", err
	}
	parent, err := DecodeMsgTx(raw)
	if err != nil || parent.TxID() != parentID {
		return "", fmt.Errorf("canonical server closing parent does not match local state")
	}
	if needsWithdrawalFacts(&Channel{ChannelInDB: *stored}) {
		return "server is offline; local RGB/channel recovery is not supported through this withdrawal entry; no BTC was moved", nil
	}
	unavailable := "server is offline; no complete verified local exit package is available; no BTC was moved"
	txs, err := closedWithdrawalPackage(parent, stored.RemoteCommitment)
	if err != nil {
		return unavailable, nil
	}
	fetcher := txscript.NewMultiPrevOutFetcher(nil)
	AddTxOutputsToPrevFetcher(fetcher, parent)
	for i, tx := range txs {
		if i != 0 {
			for _, input := range tx.TxIn {
				if input == nil || fetcher.FetchPrevOutput(input.PreviousOutPoint) == nil {
					return unavailable, nil
				}
			}
			if err := VerifySignedTx(tx, fetcher); err != nil {
				return unavailable, nil
			}
		}
		AddTxOutputsToPrevFetcher(fetcher, tx)
	}
	return "server is offline; do not add BTC; you may explicitly broadcast your local Others to retrieve the previously closed channel funds", nil
}
