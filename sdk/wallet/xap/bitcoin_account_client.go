package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"reflect"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// Only the regtest history prover can attach this private check to a
// request. Public transfers and snapshot conversions use the existing path.
type btcHistoryCheck interface {
	account.MVerifier
	checkBTCPlan(context.Context, *IndexClient, indexapi.AccountStatus, account.MIntent, *indexapi.View) (*account.MView, indexapi.FeeRangeRequest, error)
}

// Public facts from the verified original. Never retain a wallet, secret,
// proof opening or a caller-owned mutable funding buffer for submission.
type btcHistoryRelease struct {
	guard    btcHistoryCheck
	pin      indexapi.FeeRangeRequest
	tx       account.Transaction
	batches  []indexapi.FeeRequest
	points   []wire.OutPoint
	maturity uint64
}

// SignBTCAccount checks real previous outputs against the host and commits to
// a single current account view. The signed transaction's business outcome
// is observable through AccountRead once it has been included and indexed.
func (c *IndexClient) SignBTCAccount(ctx context.Context, w *HostWallet, network *chaincfg.Params,
	xctx envelope.Context, req BTCAccountRequest) (*SignedBTCAccount, error) {
	if w == nil || nilWallet(w.backend) {
		return nil, indexapi.ErrRequest
	}
	if err := checkBTCAccountNetwork(network, xctx); err != nil {
		return nil, err
	}
	genesis := network.GenesisHash.String()
	view, err := c.btcAccountView(ctx, xctx, genesis)
	if err != nil {
		return nil, err
	}
	req.Instruction.Operation = req.Instruction.Operation.OrTransfer()
	if terms := req.Instruction.Terms; terms != nil && req.Instruction.Operation == envelope.Deploy {
		if err := view.Rules.CheckIssuance(*terms, uint64(view.Head.Height)+1); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrBTCAccountPreflight, err)
		}
	}
	batches, err := btcAccountFeeBatches(view.HostQuery, req)
	if err != nil {
		return nil, err
	}
	req.MaxCarrierBytes = min(req.MaxCarrierBytes, view.MaxActionBytes)
	draft, err := buildBTCAccount(w, network, xctx, req)
	if err != nil {
		return nil, err
	}
	maturity := uint64(network.CoinbaseMaturity)
	if err := c.checkBTCFunding(ctx, view.Head, batches, draft.fund.points, maturity); err != nil {
		return nil, err
	}
	if err := c.checkPlainCoins(ctx, view, draft.fund.points); err != nil {
		return nil, err
	}
	last := draft.fund.outs[len(draft.fund.outs)-1]
	var history *account.MView
	var release *btcHistoryRelease
	if guard, ok := req.verifier.(btcHistoryCheck); ok {
		intent := req.Instruction.Private
		if intent == nil || intent.From != hex.EncodeToString(draft.fund.outs[0].PkScript) {
			return nil, indexapi.ErrRequest
		}
		mv, q, err := guard.checkBTCPlan(ctx, c, view, *intent, nil)
		if err != nil {
			return nil, err
		}
		history = mv
		release = &btcHistoryRelease{guard: guard, pin: q, batches: batches, points: draft.fund.points, maturity: maturity}
		for _, batch := range batches {
			for j := range batch.Inputs {
				in := &batch.Inputs[j]
				in.PreviousTransaction = bytes.Clone(in.PreviousTransaction)
			}
		}
		preview := account.Transaction{Context: xctx, Height: uint64(view.Head.Height) + 1,
			TxID: draft.tx.TxHash().String(), FeePayer: hex.EncodeToString(last.PkScript),
			Operation: req.Instruction.Operation, GasFee: req.Instruction.GasFee, Private: intent}
		if err := c.preflightBTCAccount(ctx, view, preview, req.verifier, history); err != nil {
			return nil, err
		}
		if _, err := c.FeeRange(ctx, release.pin); err != nil {
			return nil, err
		}
	}
	bind, err := c.checkBTCOrigin(ctx, view, req, draft)
	if err != nil {
		return nil, err
	}
	final, err := signBTCExact(ctx, w, draft.tx, draft.fund)
	if err != nil {
		return nil, err
	}
	decoded, err := accountbtc.Resolve(final, draft.fund.outs, xctx, uint64(view.Head.Height)+1, req.MaxCarrierBytes)
	if err != nil {
		return nil, err
	}
	if decoded.TxID != final.TxHash().String() || decoded.Operation != req.Instruction.Operation ||
		decoded.FeePayer != hex.EncodeToString(last.PkScript) {
		return nil, indexapi.ErrRequest
	}
	// The decoder derives this failure from the independent mint signature.
	// It is a business rejection, not a field requested by the signer.
	if m := decoded.Private; account.CompactM && m != nil && m.Mode.IsMint() && m.InvalidRecipient {
		return nil, fmt.Errorf("%w: invalid M mint authorization or output", ErrBTCAccountPreflight)
	}
	if account.CompactM && !decoded.MatchIntent(req.Instruction.Private) {
		return nil, indexapi.ErrRequest
	}
	if bind != nil {
		if err := bind(&decoded); err != nil {
			return nil, err
		}
	}
	if err := c.preflightBTCAccount(ctx, view, decoded, req.verifier, history); err != nil {
		return nil, err
	}
	after, err := c.btcAccountView(ctx, xctx, genesis)
	if err != nil {
		return nil, err
	}
	if !reflect.DeepEqual(view, after) {
		return nil, indexapi.ErrChanged
	}
	if release != nil {
		release.tx = decoded
		if _, err := c.FeeRange(ctx, release.pin); err != nil {
			return nil, err
		}
	}
	signed, err := packBTCAccount(final, draft, xctx, genesis)
	if err != nil {
		return nil, err
	}
	signed.view, signed.history = &view, release
	return signed, nil
}

func (c *IndexClient) checkBTCFunding(ctx context.Context, head indexapi.Frontier, batches []indexapi.FeeRequest,
	points []wire.OutPoint, maturity uint64) error {
	return checkFeeBatches(ctx, head, batches, points, maturity, c.paymentFees)
}

func checkFeeBatches(ctx context.Context, head indexapi.Frontier, batches []indexapi.FeeRequest, points []wire.OutPoint, maturity uint64,
	read func(context.Context, indexapi.FeeRequest) (indexapi.FeeResponse, error)) error {
	// Each reader validates the response against the pinned host and
	// previous transactions. Keep the original vin order across requests.
	offset := 0
	for _, batch := range batches {
		facts, err := read(ctx, batch)
		if err != nil {
			return err
		}
		if facts.Head != head {
			return indexapi.ErrChanged
		}
		if len(facts.Inputs) > len(points)-offset || len(facts.Inputs) != len(batch.Inputs) {
			return indexapi.ErrRequest
		}
		for i, fact := range facts.Inputs {
			point := points[offset+i]
			if fact.HostTxID != point.Hash.String() || fact.OutputIndex != point.Index {
				return indexapi.ErrRequest
			}
			if !fact.Unspent || fact.Confirmations == 0 || fact.Coinbase && fact.Confirmations < maturity {
				return fmt.Errorf("%w: Bitcoin funding input %d is unavailable or immature", indexapi.ErrNotReady, offset+i)
			}
		}
		offset += len(batch.Inputs)
	}
	if offset != len(points) {
		return indexapi.ErrRequest
	}
	return nil
}

// Only the host reads for public T are batched. The draft and its
// ownership, duplicate and fee checks always cover the entire payment.
func btcAccountFeeBatches(host indexapi.HostQuery, req BTCAccountRequest) ([]indexapi.FeeRequest, error) {
	const batchItems = 16 // per request, as required by indexapi.FeeRequest.Validate
	var batches []indexapi.FeeRequest
	batch := indexapi.FeeRequest{HostQuery: host}
	left := indexapi.MaxFeeTransactionBytes
	for _, in := range req.Funding {
		if req.Instruction.Private == nil && len(batch.Inputs) > 0 &&
			(len(batch.Inputs) == batchItems || len(in.PreviousTransaction) > left) {
			batches = append(batches, batch)
			batch = indexapi.FeeRequest{HostQuery: host}
			left = indexapi.MaxFeeTransactionBytes
		}
		batch.Inputs = append(batch.Inputs, indexapi.FeeInput(in))
		left -= len(in.PreviousTransaction)
	}
	batches = append(batches, batch)
	for _, q := range batches {
		if err := q.Validate(); err != nil {
			return nil, err
		}
	}
	return batches, nil
}

// BroadcastBTCAccount submits the original once. Only a history-backed M
// spend can be checked again on a strict extension of its signing view.
func (c *IndexClient) BroadcastBTCAccount(ctx context.Context, signed *SignedBTCAccount) (indexapi.BroadcastResponse, error) {
	return c.sendBTCAccount(ctx, signed, false)
}

// RebroadcastBTCAccount explicitly resends identical bytes after checking the
// real TxID. It accepts a newer account head and never rebuilds or re-signs.
func (c *IndexClient) RebroadcastBTCAccount(ctx context.Context, signed *SignedBTCAccount) (indexapi.BroadcastResponse, error) {
	return c.sendBTCAccount(ctx, signed, true)
}

func (c *IndexClient) sendBTCAccount(ctx context.Context, signed *SignedBTCAccount, retry bool) (indexapi.BroadcastResponse, error) {
	if signed == nil || len(signed.raw) == 0 {
		return indexapi.BroadcastResponse{}, indexapi.ErrRequest
	}
	view, err := c.btcAccountView(ctx, signed.xctx, signed.genesis)
	if err != nil {
		return indexapi.BroadcastResponse{}, err
	}
	if signed.view != nil && signed.view.HostQuery != view.HostQuery {
		return indexapi.BroadcastResponse{}, indexapi.ErrInstance
	}
	if !retry && signed.view != nil {
		if !reflect.DeepEqual(*signed.view, view) {
			if signed.history == nil || signed.history.tx.Private == nil || view.Head.Height <= signed.view.Head.Height {
				return indexapi.BroadcastResponse{}, indexapi.ErrChanged
			}
			if err := signed.history.checkAppend(ctx, c, view, signed.txid); err != nil {
				return indexapi.BroadcastResponse{}, err
			}
		} else if signed.history != nil {
			if _, err := c.FeeRange(ctx, signed.history.pin); err != nil {
				return indexapi.BroadcastResponse{}, err
			}
		}
	}
	return c.broadcastBytes(ctx, view.HostQuery, signed.raw, signed.txid)
}

// A new block alone does not invalidate an old proof. The guard checks
// both the proof reference and the exact signing block in this replay.
func (r *btcHistoryRelease) checkAppend(ctx context.Context, c *IndexClient, view indexapi.AccountStatus, txid string) error {
	tx := r.tx
	if tx.Private == nil || tx.TxID != txid || r.pin.ExpectedView == nil {
		return indexapi.ErrRequest
	}
	history, pin, err := r.guard.checkBTCPlan(ctx, c, view, *tx.Private, r.pin.ExpectedView)
	if err != nil {
		return err
	}
	if err := c.checkBTCFunding(ctx, view.Head, r.batches, r.points, r.maturity); err != nil {
		return err
	}
	// Resolve verified every signature and the original bytes at signing.
	// Height is the only execution fact that changes on a descendant.
	tx.Height = uint64(view.Head.Height) + 1
	if err := c.preflightBTCAccount(ctx, view, tx, r.guard, history); err != nil {
		return err
	}
	after, err := c.btcAccountView(ctx, tx.Context, view.Genesis)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(view, after) {
		return indexapi.ErrChanged
	}
	_, err = c.FeeRange(ctx, pin)
	return err
}

func (c *IndexClient) btcAccountView(ctx context.Context, xctx envelope.Context, genesis string) (indexapi.AccountStatus, error) {
	view, err := c.AccountStatus(ctx)
	if err != nil {
		return indexapi.AccountStatus{}, err
	}
	if view.Chain != xctx.Chain || view.Genesis != genesis || view.Rules.Bitcoin != xctx {
		return indexapi.AccountStatus{}, indexapi.ErrInstance
	}
	if !view.Ready {
		return indexapi.AccountStatus{}, indexapi.ErrNotReady
	}
	return view, nil
}
