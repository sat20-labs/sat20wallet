package xap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

var ErrBroadcastUnknown = errors.New("signed transaction submission outcome is unknown; query its txid or explicitly resend the identical bytes")

// SignedCarrier is implemented by the three locally validated signing results.
// Submission additionally type-checks these concrete immutable SDK types; an
// arbitrary object cannot supply a fabricated hash or authorize a different tx.
type SignedCarrier interface {
	Bytes() []byte
	HostTxID() string
	TxID() envelope.TxID
}

func submissionBytes(chain uint32, signed SignedCarrier) ([]byte, string, error) {
	family := uint32(9)
	switch s := signed.(type) {
	case *SignedBitcoinCarrier:
		if s != nil {
			family = 0
		}
	case *SignedSatoshiNetCarrier:
		if s != nil {
			family = 1
		}
	case *SignedEthereumCarrier:
		if s != nil {
			family = 2
		}
	}
	if !indexapi.ValidChain(chain) || family != chain>>8 {
		return nil, "", indexapi.ErrRequest
	}
	raw := signed.Bytes()
	id := strings.TrimPrefix(signed.HostTxID(), "0x")
	if len(raw) == 0 || len(raw) > indexapi.MaxSignedTransactionBytes {
		return nil, "", indexapi.ErrTooLarge
	}
	if _, e := indexapi.ParseID(id); e != nil {
		return nil, "", e
	}
	return raw, id, nil
}
func (c *IndexClient) submissionHost(ctx context.Context, chain uint32) (indexapi.HostQuery, error) {
	if c == nil || ctx == nil || !indexapi.ValidChain(chain) {
		return indexapi.HostQuery{}, indexapi.ErrRequest
	}
	s, e := c.Status(ctx)
	if e != nil {
		return indexapi.HostQuery{}, e
	}
	for _, h := range s.Identity.Hosts {
		if h.Chain == chain {
			return indexapi.HostQuery{Instance: c.instance, Chain: chain, Genesis: h.Genesis}, nil
		}
	}
	return indexapi.HostQuery{}, indexapi.ErrUnsupported
}

// BroadcastSigned is the FIRST submission of a reviewed PreparedAction and its
// matching local host signature. The client rechecks its live view and consumed NoteIDs, then
// submits exactly once to its existing pinned index endpoint. User approval and
// fee approval must already have happened. No keys/witnesses or RPC URL sent.
// Actions with local parents must use BroadcastPackage so native ordering is
// checked before any member is submitted.
func (c *IndexClient) BroadcastSigned(ctx context.Context, p *PreparedAction, signed SignedCarrier) (indexapi.BroadcastResponse, error) {
	if c == nil || ctx == nil || p == nil {
		return indexapi.BroadcastResponse{}, indexapi.ErrRequest
	}
	if len(p.parents) != 0 {
		return indexapi.BroadcastResponse{}, indexapi.ErrUnsupported
	}
	_, _, e := submissionBytes(p.context.Chain, signed)
	if e != nil {
		return indexapi.BroadcastResponse{}, e
	}
	if signed.TxID() != p.TxID() {
		return indexapi.BroadcastResponse{}, indexapi.ErrRequest
	}
	if e = c.CheckPrepared(ctx, p); e != nil {
		return indexapi.BroadcastResponse{}, e
	}
	return c.RebroadcastSigned(ctx, p.context.Chain, signed)
}

// RebroadcastSigned is an EXPLICIT retry of identical already-signed bytes.
// It intentionally does not demand the old prepared live view: the first send
// may already have been mined and consumed its NoteIDs. It never rebuilds, re-signs,
// increments a nonce, bumps fees or retries automatically. Query status first.
func (c *IndexClient) RebroadcastSigned(ctx context.Context, chain uint32, signed SignedCarrier) (indexapi.BroadcastResponse, error) {
	raw, id, e := submissionBytes(chain, signed)
	if e != nil {
		return indexapi.BroadcastResponse{}, e
	}
	return c.BroadcastRaw(ctx, chain, raw, id)
}

// BroadcastRaw sends an already signed transaction to the selected host through
// the wallet's XAP Indexer. hostTxID comes from the local signer and is checked
// against the submission response even when the transaction has no PreparedAction.
func (c *IndexClient) BroadcastRaw(ctx context.Context, chain uint32, signed []byte, hostTxID string) (indexapi.BroadcastResponse, error) {
	if len(signed) == 0 || len(signed) > indexapi.MaxSignedTransactionBytes {
		return indexapi.BroadcastResponse{}, indexapi.ErrTooLarge
	}
	id := strings.TrimPrefix(hostTxID, "0x")
	if _, err := indexapi.ParseID(id); err != nil {
		return indexapi.BroadcastResponse{}, err
	}
	raw := bytes.Clone(signed)
	q, err := c.submissionHost(ctx, chain)
	if err != nil {
		return indexapi.BroadcastResponse{}, err
	}
	return c.broadcastBytes(ctx, q, raw, id)
}

func (c *IndexClient) broadcastBytes(ctx context.Context, q indexapi.HostQuery, raw []byte, id string) (indexapi.BroadcastResponse, error) {
	request := indexapi.BroadcastRequest{HostQuery: q, SignedTransaction: raw}
	if e := request.Validate(); e != nil {
		return indexapi.BroadcastResponse{}, e
	}
	if e := ctx.Err(); e != nil {
		return indexapi.BroadcastResponse{}, e
	}
	if err := c.finishPayment(ctx, q.Chain); err != nil {
		return indexapi.BroadcastResponse{}, err
	}
	unknown := indexapi.BroadcastResponse{HostQuery: q, HostTxID: id, Result: "unknown"}
	var response indexapi.BroadcastResponse
	if e := c.call(ctx, "/v1/xap/broadcast", request, &response); e != nil {
		// Once the HTTP call starts, transport/parse/HTTP errors cannot prove
		// the signed bytes did not reach a node. Always retain the local txid.
		return unknown, fmt.Errorf("%w: %v", ErrBroadcastUnknown, e)
	}
	if response.Validate(q) != nil || (response.HostTxID != "" && response.HostTxID != id) {
		return unknown, ErrBroadcastUnknown
	}
	// Nodes may omit a transaction hash from an error response.
	if response.HostTxID == "" {
		response.HostTxID = id
	}
	return response, nil
}

// TransactionStatus combines current host observations with per-position XAP
// decisions. A host receipt/status=1, submitted or pending is not XAP success.
// Stable is the effective ledger prefix after all cross-chain dependencies.
// Unknown is not proof of rejection; no cached result or automatic retry used.
func (c *IndexClient) TransactionStatus(ctx context.Context, chain uint32, txid string) (indexapi.TransactionResponse, error) {
	id := strings.TrimPrefix(txid, "0x")
	if _, e := indexapi.ParseID(id); e != nil {
		return indexapi.TransactionResponse{}, e
	}
	q, e := c.submissionHost(ctx, chain)
	if e != nil {
		return indexapi.TransactionResponse{}, e
	}
	request := indexapi.TransactionRequest{HostQuery: q, HostTxID: id}
	var response indexapi.TransactionResponse
	if e = c.call(ctx, "/v1/xap/transaction", request, &response); e != nil {
		return indexapi.TransactionResponse{}, e
	}
	if e = response.Validate(request); e != nil {
		return indexapi.TransactionResponse{}, e
	}
	after, e := c.Status(ctx)
	if e != nil {
		return indexapi.TransactionResponse{}, e
	}
	if !after.Ready {
		return indexapi.TransactionResponse{}, indexapi.ErrNotReady
	}
	if response.View != nil && !response.View.Equal(after.LiveView) {
		return indexapi.TransactionResponse{}, indexapi.ErrChanged
	}
	universe, err := indexapi.ParseID(after.Identity.Universe)
	if err != nil {
		return indexapi.TransactionResponse{}, err
	}
	budget, _, _, _, err := after.Identity.Binding()
	if err != nil {
		return indexapi.TransactionResponse{}, err
	}
	for _, items := range [][]indexapi.CarrierResult{response.Actions, response.KnownActions} {
		for _, a := range items {
			// Use the native TxID we asked about, not a virtual/envelope hash
			// self-reported by one of its candidate receipts.
			if err = a.ValidateHostLinks(universe, chain, request.HostTxID, budget); err != nil {
				return indexapi.TransactionResponse{}, err
			}
		}
	}
	return response, nil
}
