package xap

import (
	"bytes"

	"github.com/ethereum/go-ethereum/core/types"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// SatoshiNetFullAnchor registers the F receipt and any BTC destination
// authorized by the same signed Ethereum self-publication.
func (t *SignedEthereumCarrier) SatoshiNetFullAnchor(ctx envelope.Context, network CompactNetwork) (*wire.NativeXAPFrame, error) {
	host, err := t.ethereumAnchorHost(network.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	e, err := envelope.Decode(host.Data(), network.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	_, frame, err := ethFullAnchor(ctx, host.Hash(), e, nil, network.Slots, network.Budget.Bytes)
	return frame, err
}

func (t *SignedEthereumCarrier) ethereumAnchorHost(maxBytes int) (*types.Transaction, error) {
	if t == nil || maxBytes <= 0 || maxBytes > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	var host types.Transaction
	if err := host.UnmarshalBinary(t.raw); err != nil {
		return nil, err
	}
	if host.Hash().Hex() != t.txid || host.To() == nil || host.Type() != types.DynamicFeeTxType {
		return nil, indexapi.ErrRequest
	}
	sender, err := types.Sender(types.NewLondonSigner(host.ChainId()), &host)
	if err != nil || *host.To() != sender || host.Value().Sign() != 0 {
		return nil, indexapi.ErrRequest
	}
	return &host, nil
}

func ethFullAnchor(ctx envelope.Context, host [32]byte, e envelope.Envelope, acceptedBase []byte,
	slots map[byte]uint32, maxBytes int) (*wire.TxOut, *wire.NativeXAPFrame, error) {
	p, err := txcore.ParseEthereumLocalFull(e, ctx, maxBytes)
	if err != nil || !p.ExportsToSN() {
		return nil, nil, indexapi.ErrUnsupported
	}
	tag, err := envelope.EncodeChainTag(ctx.Chain)
	if err != nil || tag[0] != envelope.Ethereum {
		return nil, nil, indexapi.ErrRequest
	}
	snChain, err := envelope.ChainTag(envelope.SatoshiNet, tag[1])
	if err != nil {
		return nil, nil, err
	}
	slot, err := xwire.ResolveChainSlot(slots, snChain)
	if err != nil {
		return nil, nil, err
	}
	tx, err := p.ReconstructTransaction(slots, nil, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	if len(acceptedBase) != 0 {
		base, err := tx.BuildFrame(nil, maxBytes, false)
		if err != nil || !bytes.Equal(acceptedBase, base.BaseBytes()) {
			return nil, nil, indexapi.ErrChanged
		}
	}
	anchor, err := sncommon.EncodePureXAPAscendScript(append(tag[:], host[:]...))
	if err != nil {
		return nil, nil, err
	}
	out := tx.TxOut[0]
	commitment, err := wire.ExtractNativeXAPFullLock(out.PkScript)
	if err != nil || out.SAssets == nil {
		return nil, nil, indexapi.ErrRequest
	}
	ephemeral, ciphertext, recoveryTag, err := xwire.UnpackNativeXAPFullRecovery(out.SAssets.Recovery, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	native := wire.NativeXAPContext{Universe: ctx.Universe, ExecChain: [2]byte{envelope.SatoshiNet, tag[1]}}
	var markers []*wire.TxOut
	if p.ExportsToBTC() {
		btc, err := envelope.ChainTag(envelope.Bitcoin, tag[1])
		if err != nil {
			return nil, nil, err
		}
		meta, err := combinedAnchor(ctx.Chain, btc, host, nil)
		if err != nil {
			return nil, nil, err
		}
		markers = meta.TxOut
	}
	frame, err := wire.EncodeNativeXAPFullInboundBase(native, wire.TxVersion, slot, anchor,
		wire.NativeXAPBTCFullOutput{Commitment: commitment, Ephemeral: ephemeral, Ciphertext: ciphertext, Tag: recoveryTag}, maxBytes, markers...)
	return out, frame, err
}

// SatoshiNetSemiAnchor opens the SatoshiNet recipient lock and includes any
// BTC destination from the same signed Ethereum M transfer.
func (t *SignedEthereumCarrier) SatoshiNetSemiAnchor(ctx envelope.Context, script []byte, n CompactNetwork) (*wire.NativeXAPFrame, error) {
	host, err := t.ethereumAnchorHost(n.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	_, frame, err := ethSemiAnchor(ctx, host.Hash(), host.Data(), script, n.Slots, n.Budget.Bytes)
	return frame, err
}

func ethSemiAnchor(ctx envelope.Context, host [32]byte, raw, script []byte, slots map[byte]uint32,
	maxBytes int) (*wire.TxOut, *wire.NativeXAPFrame, error) {
	m, err := txcore.ParseEthereumSemiLocal(raw, ctx, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	data, err := m.SatoshiNetSemiPayment(script, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	tag, err := envelope.EncodeChainTag(ctx.Chain)
	if err != nil {
		return nil, nil, err
	}
	chain, err := envelope.ChainTag(envelope.SatoshiNet, tag[1])
	if err != nil {
		return nil, nil, err
	}
	slot, err := xwire.ResolveChainSlot(slots, chain)
	if err != nil {
		return nil, nil, err
	}
	ascend, err := sncommon.EncodePureXAPAscendScript(append(tag[:], host[:]...))
	if err != nil {
		return nil, nil, err
	}
	native := wire.NativeXAPContext{Universe: ctx.Universe, ExecChain: [2]byte{envelope.SatoshiNet, tag[1]}}
	var markers []*wire.TxOut
	if _, ok := m.BitcoinTarget(); ok {
		btc, err := envelope.ChainTag(envelope.Bitcoin, tag[1])
		if err != nil {
			return nil, nil, err
		}
		meta, err := combinedAnchor(ctx.Chain, btc, host, nil)
		if err != nil {
			return nil, nil, err
		}
		markers = meta.TxOut
	}
	tx, frame, err := wire.NewNativeInboundMBase(native, wire.TxVersion, ascend, script, data, slot, maxBytes, markers...)
	if err != nil {
		return nil, nil, err
	}
	return tx.TxOut[0], frame, nil
}
