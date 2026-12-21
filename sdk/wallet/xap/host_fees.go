package xap

import (
	"bytes"
	"context"

	"github.com/btcsuite/btcd/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/indexapi"
)

// QueryFeeFacts uses only the pinned effective-index endpoint. Optional empty
// instance/genesis fields are filled from the already authenticated instance,
// not an arbitrary node. Facts are advisory observations, never a reservation,
// asset-free-coin certificate, gas guarantee, signature or broadcast result.
func (c *IndexClient) QueryFeeFacts(ctx context.Context, q indexapi.FeeRequest) (indexapi.FeeResponse, error) {
	fail := func(e error) (indexapi.FeeResponse, error) { return indexapi.FeeResponse{}, e }
	if c == nil || ctx == nil {
		return fail(indexapi.ErrRequest)
	}
	before, e := c.Status(ctx)
	if e != nil {
		return fail(e)
	}
	if !before.Ready {
		return fail(indexapi.ErrNotReady)
	}
	if q.Instance != "" && q.Instance != c.instance {
		return fail(indexapi.ErrInstance)
	}
	q.Instance = c.instance
	found := false
	for _, h := range before.Identity.Hosts {
		if h.Chain == q.Chain {
			if q.Genesis != "" && q.Genesis != h.Genesis {
				return fail(indexapi.ErrInstance)
			}
			q.Genesis = h.Genesis
			found = true
			break
		}
	}
	if !found {
		return fail(indexapi.ErrUnsupported)
	}
	r, e := c.readHostFees(ctx, q)
	if e != nil {
		return fail(e)
	}
	after, e := c.Status(ctx)
	if e != nil {
		return fail(e)
	}
	if !after.Ready {
		return fail(indexapi.ErrNotReady)
	}
	return r, nil
}

// readHostFees uses an already checked host identity. The caller pins the
// relevant ledger view before and after reading live host facts.
func (c *IndexClient) readHostFees(ctx context.Context, q indexapi.FeeRequest) (indexapi.FeeResponse, error) {
	fail := func(e error) (indexapi.FeeResponse, error) { return indexapi.FeeResponse{}, e }
	if e := q.Validate(); e != nil {
		return fail(e)
	}
	q.Payload = bytes.Clone(q.Payload)
	owned := make([]indexapi.FeeInput, len(q.Inputs))
	for i, in := range q.Inputs {
		owned[i] = indexapi.FeeInput{PreviousTransaction: bytes.Clone(in.PreviousTransaction), OutputIndex: in.OutputIndex}
	}
	q.Inputs = owned
	var r indexapi.FeeResponse
	if e := c.call(ctx, "/v1/xap/host/fees", q, &r); e != nil {
		return fail(e)
	}
	return verifyHostFees(q, r)
}

func verifyHostFees(q indexapi.FeeRequest, r indexapi.FeeResponse) (indexapi.FeeResponse, error) {
	fail := func(e error) (indexapi.FeeResponse, error) { return indexapi.FeeResponse{}, e }
	if e := r.Validate(q); e != nil {
		return fail(e)
	}
	// Recompute native prevout identities/value/scripts locally. A server may
	// not swap a different output under the caller's candidate funding record.
	for i, in := range q.Inputs {
		f := r.Inputs[i]
		reader := bytes.NewReader(in.PreviousTransaction)
		var exact bytes.Buffer
		if q.Chain>>8 == 0 {
			tx := wire.NewMsgTx(2)
			if tx.Deserialize(reader) != nil || reader.Len() != 0 || uint64(in.OutputIndex) >= uint64(len(tx.TxOut)) {
				return fail(indexapi.ErrRequest)
			}
			if tx.Serialize(&exact) != nil || !bytes.Equal(exact.Bytes(), in.PreviousTransaction) {
				return fail(indexapi.ErrRequest)
			}
			out := tx.TxOut[in.OutputIndex]
			value, e := indexapi.DecimalUint(f.ValueSat)
			if e != nil || out.Value < 0 || value != uint64(out.Value) || tx.TxHash().String() != f.HostTxID || !bytes.Equal(out.PkScript, f.PkScript) {
				return fail(indexapi.ErrRequest)
			}
		} else {
			tx := swire.NewMsgTx(2)
			if tx.Deserialize(reader) != nil || reader.Len() != 0 || uint64(in.OutputIndex) >= uint64(len(tx.TxOut)) {
				return fail(indexapi.ErrRequest)
			}
			if tx.Serialize(&exact) != nil || !bytes.Equal(exact.Bytes(), in.PreviousTransaction) {
				return fail(indexapi.ErrRequest)
			}
			out := tx.TxOut[in.OutputIndex]
			value, e := indexapi.DecimalUint(f.ValueSat)
			if e != nil || out.Value < 0 || value != uint64(out.Value) || len(out.Assets) != 0 || tx.TxHash().String() != f.HostTxID || !bytes.Equal(out.PkScript, f.PkScript) {
				return fail(indexapi.ErrRequest)
			}
		}
	}
	return r, nil
}

// EthereumFeeFacts ties estimates to the exact prepared payload, pinned EOA,
// host chain ID and genesis. User fee caps remain explicit input to the existing
// signer. Estimation neither allocates a nonce nor proves sufficient execution
// gas in a future block. No private XAP capability is sent to this API.
func (c *IndexClient) EthereumFeeFacts(ctx context.Context, p *PreparedAction, w *HostWallet, network EthereumNetwork) (indexapi.FeeResponse, error) {
	if c == nil || ctx == nil || p == nil || w == nil || p.context.Chain>>8 != 2 || !ethCarrierNumber(network.ChainID, true) || !ethCarrierGenesis(network.Genesis) {
		return indexapi.FeeResponse{}, indexapi.ErrRequest
	}
	if e := c.CheckPrepared(ctx, p); e != nil {
		return indexapi.FeeResponse{}, e
	}
	address, e := w.EthereumAddress()
	if e != nil {
		return indexapi.FeeResponse{}, e
	}
	r, e := c.QueryFeeFacts(ctx, indexapi.FeeRequest{HostQuery: indexapi.HostQuery{Chain: p.context.Chain, Genesis: network.Genesis}, From: address, Payload: p.Bytes()})
	if e != nil {
		return indexapi.FeeResponse{}, e
	}
	if r.Ethereum == nil || r.Ethereum.ChainID != network.ChainID.String() {
		return indexapi.FeeResponse{}, indexapi.ErrInstance
	}
	if e = c.CheckPrepared(ctx, p); e != nil {
		return indexapi.FeeResponse{}, e
	}
	if current, e := w.EthereumAddress(); e != nil || current != address {
		return indexapi.FeeResponse{}, indexapi.ErrChanged
	}
	return r, nil
}
