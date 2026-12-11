package xap

import (
	"bytes"
	"context"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// BTCAddress discovers unspent T/M sources from the Bitcoin payment address
// alone. It uses the instance's native Bitcoin address network and view.
func (c *IndexClient) BTCAddress(ctx context.Context, q indexapi.Query, chain uint32,
	address string, limit int, after *indexapi.BTCAddressCursor) (indexapi.BTCAddressResponse, error) {
	var out indexapi.BTCAddressResponse
	if chain != uint32(envelope.Bitcoin)<<8|uint32(envelope.Regtest) {
		return out, indexapi.ErrUnsupported
	}
	net := &chaincfg.RegressionNetParams
	addr, err := btcutil.DecodeAddress(address, net)
	if err != nil || !addr.IsForNet(net) {
		return out, indexapi.ErrRequest
	}
	script, err := txscript.PayToAddrScript(addr)
	if err != nil {
		return out, indexapi.ErrRequest
	}
	request := indexapi.BTCAddressRequest{Query: q, Chain: chain, PayScript: script, Limit: limit, After: after}
	if err := request.Validate(); err != nil {
		return out, err
	}
	if err := c.call(ctx, indexapi.BTCAddressPath, request, &out); err != nil {
		return indexapi.BTCAddressResponse{}, err
	}
	if err := c.checkView(q, out.View); err != nil {
		return indexapi.BTCAddressResponse{}, err
	}
	last := after
	for _, entry := range out.Entries {
		id := indexapi.BTCAddressCursor{Target: entry.Target, Source: entry.Source.Source}
		if _, err := indexapi.ParseOutPoint(id.Target); err != nil {
			return indexapi.BTCAddressResponse{}, indexapi.ErrRequest
		}
		if _, err := indexapi.ParseOutPoint(id.Source); err != nil || last != nil && id.Compare(*last) <= 0 ||
			!bytes.Equal(entry.Source.PayScript, script) || entry.Source.Output.SpendChain != chain {
			return indexapi.BTCAddressResponse{}, indexapi.ErrRequest
		}
		p := entry.Source.Output
		switch p.Tier {
		case txcore.TierTransparent:
			if entry.Recovery != nil || !bytes.Equal(p.PublicCondition, script) || len(p.PublicAssets) == 0 {
				return indexapi.BTCAddressResponse{}, indexapi.ErrRequest
			}
		case txcore.TierAssetHidden:
			r := entry.Recovery
			if len(p.PublicAssets) != 0 || len(p.PublicCondition) != 0 || r == nil || len(r.Original) == 0 || len(r.Base) == 0 {
				return indexapi.BTCAddressResponse{}, indexapi.ErrRequest
			}
		default:
			return indexapi.BTCAddressResponse{}, indexapi.ErrRequest
		}
		last = &id
	}
	if len(out.Entries) > limit || out.Next != nil && (len(out.Entries) == 0 || *out.Next != *last) {
		return indexapi.BTCAddressResponse{}, indexapi.ErrRequest
	}
	return out, nil
}

// OpenBTCNativeM recovers a native SatoshiNet D3 contribution locally. The
// address query provides its accepted source bytes and payment binding.
func OpenBTCNativeM(view txcore.View, entry indexapi.BTCAddressEntry, network CompactNetwork,
	viewKey [32]byte) (txcore.SemiOpening, error) {
	var zero txcore.SemiOpening
	budget := network.Budget.Bytes
	r, p := entry.Recovery, entry.Source.Output
	if r == nil || len(r.Body) == 0 || p.Tier != txcore.TierAssetHidden || view.Context.Chain != entry.Source.Chain {
		return zero, indexapi.ErrRequest
	}
	source, err := indexapi.ParseOutPoint(entry.Source.Source)
	if err != nil {
		return zero, err
	}
	target, err := indexapi.ParseOutPoint(entry.Target)
	if err != nil {
		return zero, err
	}
	ctx := snwire.NativeXAPContext{Universe: view.Context.Universe, ExecChain: [2]byte{byte(view.Context.Chain >> 8), byte(view.Context.Chain)}}
	frame, err := snwire.ParseNativeXAPSemiSpendFull(r.Original, ctx, snwire.TxVersion, budget)
	if err != nil || source.Hash != envelope.TxID(frame.TxID()) || r.HostTxID != source.Hash.String() ||
		!bytes.Equal(frame.BaseBytes(), r.Base) {
		return zero, indexapi.ErrRequest
	}
	base, err := xwire.ParseBase(r.Base, budget, false)
	if err != nil || uint64(source.Index) >= uint64(len(base.TxOut)) {
		return zero, indexapi.ErrRequest
	}
	output := base.TxOut[source.Index]
	chain, binding, err := xwire.ParseBTCXAPDescendD3Script(output.PkScript)
	if err != nil || chain != p.SpendChain || binding != target {
		return zero, indexapi.ErrRequest
	}
	actual, err := txcore.NativeSemiPrevious(source, view.Context, source.Index, chain, network.Slots, output, budget)
	if err != nil || actual.Output.Commitment != p.Commitment || actual.Output.PaymentCommitment != p.PaymentCommitment ||
		actual.Output.EncryptionKey != p.EncryptionKey || actual.Output.EntryCount != p.EntryCount {
		return zero, indexapi.ErrRequest
	}
	body, err := txcore.DecodeTieredTransfer(r.Body, budget)
	if err != nil || body.Context != view.Context || uint64(source.Index) >= uint64(len(body.Outputs)) {
		return zero, indexapi.ErrRequest
	}
	desc := body.Outputs[source.Index]
	if desc.Tier != p.Tier || desc.SpendChain != p.SpendChain || desc.Commitment != p.Commitment ||
		desc.PaymentCommitment != p.PaymentCommitment || desc.EncryptionKey != p.EncryptionKey || desc.EntryCount != p.EntryCount {
		return zero, indexapi.ErrRequest
	}
	recovery := output.SAssets.Recovery
	group := uint32(0)
	for _, prior := range base.TxOut[:source.Index] {
		if prior.SAssets != nil && prior.SAssets.Mode == xwire.PrivacyModeSemi {
			group++
		}
	}
	if desc.Group != group || uint64(group) >= uint64(len(body.Recovery)) || len(recovery) < 64 {
		return zero, indexapi.ErrRequest
	}
	seal := body.Recovery[group]
	end := len(recovery) - 32
	if !bytes.Equal(body.Ephemeral[:], recovery[:32]) || !bytes.Equal(seal.Ciphertext, recovery[32:end]) ||
		!bytes.Equal(seal.Tag[:], recovery[end:]) {
		return zero, indexapi.ErrRequest
	}
	opened, err := txcore.OpenSemiGroup(view, r.Body, budget, desc.Group, viewKey)
	if err != nil {
		return zero, err
	}
	for _, o := range opened {
		if o.Index == source.Index {
			return o, nil
		}
	}
	return zero, indexapi.ErrRequest
}
