package xap

import (
	"bytes"
	"context"
	"math/big"
	"slices"

	assetcommon "github.com/sat20-labs/indexer/common"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// SatoshiNetAnchor builds the witnessless registration for the SatoshiNet
// recipients named by the signed ETH transfer. Its source reference is the
// Ethereum transaction hash, in the ASCEND locator's display byte order.
func (t *SignedEthereumCarrier) SatoshiNetAnchor(ctx envelope.Context, maxBytes int) (*wire.NativeXAPFrame, error) {
	host, err := t.ethereumAnchorHost(maxBytes)
	if err != nil {
		return nil, err
	}
	_, frame, err := ethAnchor(ctx, host.Hash(), host.Data(), maxBytes)
	return frame, err
}

// BitcoinRegistration builds the SatoshiNet registration for the BTC
// destination, including any native SatoshiNet receipts in the same source.
func (t *SignedEthereumCarrier) BitcoinRegistration(ctx envelope.Context, maxBytes int) (*wire.MsgTx, error) {
	host, err := t.ethereumAnchorHost(maxBytes)
	if err != nil {
		return nil, err
	}
	const btc = uint32(sncommon.DevXAPBTCChain)
	if ctx.Chain != uint32(sncommon.DevXAPETHChain) {
		return nil, indexapi.ErrUnsupported
	}
	e, err := envelope.Decode(host.Data(), maxBytes)
	if err != nil {
		return nil, err
	}
	if txcore.EthereumLocalFullFrame(e, maxBytes) {
		f, err := txcore.ParseEthereumLocalFull(e, ctx, maxBytes)
		if err != nil {
			return nil, err
		}
		if !f.ExportsToBTC() {
			return nil, indexapi.ErrUnsupported
		}
		if f.ExportsToSN() {
			return nil, indexapi.ErrRequest // SatoshiNetFullAnchor registers the whole source.
		}
		return combinedAnchor(ctx.Chain, btc, host.Hash(), nil)
	}
	if len(e.Proofs) != 0 {
		f, err := txcore.ParseEthereumSemiLocal(host.Data(), ctx, maxBytes)
		if err != nil {
			return nil, err
		}
		if _, ok := f.BitcoinTarget(); !ok {
			return nil, indexapi.ErrUnsupported
		}
		if f.ExportsToSN() {
			return nil, indexapi.ErrRequest // call SatoshiNetSemiAnchor with the actual recipient script
		}
		return combinedAnchor(ctx.Chain, btc, host.Hash(), nil)
	}
	p, err := txcore.ParseEthereumTransparentTransfer(e, ctx, maxBytes)
	if err != nil {
		return nil, err
	}
	return ethTransparentBTCReg(ctx, host.Hash(), p.Body().Outputs, maxBytes)
}

func ethTransparentBTCReg(ctx envelope.Context, host [32]byte, targets []txcore.TieredTransferOutput, maxBytes int) (*wire.MsgTx, error) {
	btc, sn := uint32(sncommon.DevXAPBTCChain), uint32(sncommon.DevXAPSNChain)
	var payouts []*wire.TxOut
	var export bool
	for _, out := range targets {
		switch out.SpendChain {
		case ctx.Chain:
		case btc:
			if export {
				return nil, indexapi.ErrUnsupported
			}
			export = true
		case sn:
			payouts = append(payouts, transparentSNPay(out))
		default:
			return nil, indexapi.ErrUnsupported
		}
	}
	if !export {
		return nil, indexapi.ErrRequest
	}
	tx, err := combinedAnchor(ctx.Chain, btc, host, nil)
	if err != nil || len(payouts) == 0 {
		return tx, err
	}
	native := wire.NativeXAPContext{Universe: ctx.Universe, ExecChain: [2]byte{envelope.SatoshiNet, byte(ctx.Chain)}}
	mixed, _, err := wire.NewNativeXAPETHInboundTBase(native, wire.TxVersion, tx.TxIn[0].SignatureScript,
		append(payouts, tx.TxOut[0]), maxBytes)
	return mixed, err
}

func ethAnchor(ctx envelope.Context, host [32]byte, data []byte, maxBytes int) (*wire.MsgTx, *wire.NativeXAPFrame, error) {
	e, err := envelope.Decode(data, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	projection, err := txcore.ParseEthereumTransparentTransfer(e, ctx, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return transparentAnchor(ctx, host, projection.Body().Outputs, maxBytes)
}

// BitcoinSatoshiNetAnchor builds the receiving chain transaction from the
// checked Bitcoin original, using the recipient scripts and amounts it signed.
func BitcoinSatoshiNetAnchor(source txcore.BTCMixedTransparentSource, maxBytes int) (*wire.NativeXAPFrame, error) {
	if source.HostTxID == (envelope.TxID{}) || source.Context.Chain>>8 != uint32(envelope.Bitcoin) {
		return nil, indexapi.ErrRequest
	}
	h := source.HostTxID
	slices.Reverse(h[:])
	_, frame, err := bitcoinAnchor(source.Context, h, source.Payload, source.Base, nil, maxBytes)
	return frame, err
}

func bitcoinAnchor(ctx envelope.Context, host [32]byte, raw, base []byte, slots map[byte]uint32,
	maxBytes int) ([]*wire.TxOut, *wire.NativeXAPFrame, error) {
	e, err := envelope.Decode(raw, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	w, err := txcore.ParseBTCMixedTransfer(e, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	h := envelope.TxID(host)
	slices.Reverse(h[:])
	if w.IsMixedFullMove() {
		if _, _, err := w.CanonicalFullMoveIDs(ctx, h, base, slots, maxBytes); err != nil {
			return nil, nil, err
		}
		return bitcoinMixedFAnchor(ctx, host, w.Body, slots, maxBytes)
	}
	if _, _, err := w.CheckTransparentBase(ctx, h, base, maxBytes); err != nil {
		return nil, nil, err
	}
	tx, frame, err := transparentAnchor(ctx, host, w.Body.Outputs, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return tx.TxOut[:wire.BTCETHD3Start(tx.TxOut)], frame, nil
}

func transparentAnchor(ctx envelope.Context, host [32]byte, targets []txcore.TieredTransferOutput, maxBytes int) (*wire.MsgTx, *wire.NativeXAPFrame, error) {
	source, err := envelope.EncodeChainTag(ctx.Chain)
	if err != nil {
		return nil, nil, err
	}
	ascend, err := sncommon.EncodePureXAPAscendScript(append(source[:], host[:]...))
	if err != nil {
		return nil, nil, err
	}
	native := wire.NativeXAPContext{Universe: ctx.Universe, ExecChain: [2]byte{envelope.SatoshiNet, source[1]}}
	snChain, err := envelope.DecodeChainTag(native.ExecChain)
	if err != nil {
		return nil, nil, err
	}
	var outputs []*wire.TxOut
	var ethMarkers []*wire.TxOut
	if source[0] == envelope.Bitcoin {
		if err := txcore.CheckBTCMixedTAsset(ctx.Chain, targets); err != nil {
			return nil, nil, err
		}
	}
	for _, target := range targets {
		if target.SpendChain == ctx.Chain {
			continue
		}
		if target.Tier != txcore.TierTransparent {
			return nil, nil, indexapi.ErrUnsupported
		}
		switch {
		case target.SpendChain == snChain:
			outputs = append(outputs, transparentSNPay(target))
		case source[0] == envelope.Bitcoin && target.SpendChain == uint32(envelope.Ethereum)<<8|uint32(source[1]):
			if _, err := txcore.DecodeEthereumEOACondition(target.SpendChain, target); err != nil {
				return nil, nil, err
			}
			d3, err := sncommon.DescendD3Script(sncommon.DescendD3Payload{Destination: uint16(target.SpendChain),
				Kind: sncommon.DescendD3XAP, PayScript: target.PublicCondition})
			if err != nil {
				return nil, nil, err
			}
			ethMarkers = append(ethMarkers, wire.NewTxOut(0, nil, d3))
		default:
			return nil, nil, indexapi.ErrUnsupported
		}
	}
	return wire.NewNativeXAPInboundTBase(native, wire.TxVersion, ascend, append(outputs, ethMarkers...), maxBytes)
}

func transparentSNPay(target txcore.TieredTransferOutput) *wire.TxOut {
	assets := make(wire.TxAssets, len(target.PublicAssets))
	for i, a := range target.PublicAssets {
		assets[i] = wire.AssetInfo{
			Name:   wire.AssetName{Protocol: "xap", Type: assetcommon.ASSET_TYPE_FT, Ticker: a.Ticker},
			Amount: assetcommon.Decimal{Precision: int(a.Precision), Value: new(big.Int).Set(a.Amount)},
		}
	}
	return wire.NewTxOut(0, assets, target.PublicCondition)
}

// AnchorOutput resolves an unspent SatoshiNet output for a recipient who
// knows the Bitcoin or Ethereum source hash and actual registration outpoint.
// The original signed output and both maturity frontiers must match one view.
func (c *IndexClient) AnchorOutput(ctx context.Context, q indexapi.Query, chain uint32, hostID string, id wire.OutPoint) (*wire.TxOut, error) {
	return c.anchorOutput(ctx, q, chain, hostID, id, nil)
}

// ETHSemiAnchorOutput resolves an Ethereum M arrival using the recipient's
// P2TR script, whose hash is committed to by the original transfer.
func (c *IndexClient) ETHSemiAnchorOutput(ctx context.Context, q indexapi.Query, chain uint32, hostID string, id wire.OutPoint, script []byte) (*wire.TxOut, error) {
	if chain>>8 != uint32(envelope.Ethereum) || len(script) == 0 {
		return nil, indexapi.ErrRequest
	}
	return c.anchorOutput(ctx, q, chain, hostID, id, script)
}

func (c *IndexClient) anchorOutput(ctx context.Context, q indexapi.Query, chain uint32, hostID string, id wire.OutPoint, semiScript []byte) (*wire.TxOut, error) {
	family := chain >> 8
	if c == nil || ctx == nil || q.Scope.Normalized() != indexapi.Live || (family != uint32(envelope.Ethereum) && family != uint32(envelope.Bitcoin)) {
		return nil, indexapi.ErrRequest
	}
	q, status, err := c.pin(ctx, q)
	if err != nil {
		return nil, err
	}
	source, err := c.TransactionStatus(ctx, chain, hostID)
	if err != nil {
		return nil, err
	}
	if source.View == nil {
		return nil, indexapi.ErrNotReady
	}
	if !source.View.Equal(*q.ExpectedView) {
		return nil, indexapi.ErrChanged
	}
	if source.HostState == "reverted" || source.XAPState == "rejected" || source.XAPState == "not_xap" {
		return nil, indexapi.ErrNotFound
	}
	if source.HostState != "mined" || (source.XAPState != "accepted" && source.XAPState != "mixed") || source.Block == nil {
		return nil, indexapi.ErrNotReady
	}
	var accepted *indexapi.CarrierResult
	for i := range source.Actions {
		if source.Actions[i].State == "accepted" {
			if accepted != nil {
				return nil, indexapi.ErrRequest
			}
			accepted = &source.Actions[i]
		}
	}
	if accepted == nil {
		return nil, indexapi.ErrNotReady
	}
	if family == uint32(envelope.Ethereum) && accepted.Index != 0 {
		return nil, indexapi.ErrRequest
	}
	universe, err := indexapi.ParseID(status.Identity.Universe)
	if err != nil {
		return nil, err
	}
	host, err := indexapi.ParseID(source.HostTxID)
	if err != nil {
		return nil, err
	}
	budget, slots, _, _, err := status.Identity.Binding()
	if err != nil {
		return nil, err
	}
	exec := envelope.Context{Universe: universe, Chain: chain}
	var frame *wire.NativeXAPFrame
	var regHash [32]byte
	var outputs []*wire.TxOut
	if family == uint32(envelope.Bitcoin) {
		outputs, frame, err = bitcoinAnchor(exec, host, accepted.Envelope, accepted.Base, slots, budget.Bytes)
	} else {
		e, readErr := envelope.Decode(accepted.Envelope, budget.Bytes)
		if readErr != nil {
			return nil, readErr
		}
		if len(semiScript) != 0 {
			var out *wire.TxOut
			out, frame, err = ethSemiAnchor(exec, host, accepted.Envelope, semiScript, slots, budget.Bytes)
			if err == nil {
				m, parseErr := txcore.ParseEthereumSemiLocal(accepted.Envelope, exec, budget.Bytes)
				if parseErr != nil {
					return nil, parseErr
				}
				base, p, _, parseErr := m.CanonicalBase(source.HostTxID, [20]byte{}, slots, nil, budget.Bytes)
				if parseErr != nil || !bytes.Equal(base, accepted.Base) || p.String() != accepted.TxID {
					return nil, indexapi.ErrChanged
				}
				outputs = []*wire.TxOut{out}
			}
		} else if txcore.EthereumLocalFullFrame(e, budget.Bytes) {
			var out *wire.TxOut
			out, frame, err = ethFullAnchor(exec, host, e, accepted.Base, slots, budget.Bytes)
			outputs = []*wire.TxOut{out}
		} else {
			p, err := txcore.ParseEthereumTransparentTransfer(e, exec, budget.Bytes)
			if err != nil {
				return nil, err
			}
			if pID, _, err := p.CanonicalIDs(source.HostTxID, accepted.Base, budget.Bytes); err != nil || pID.String() != accepted.TxID {
				return nil, indexapi.ErrChanged
			}
			targets := p.Body().Outputs
			if slices.ContainsFunc(targets, func(t txcore.TieredTransferOutput) bool { return t.SpendChain>>8 == uint32(envelope.Bitcoin) }) {
				tx, err := ethTransparentBTCReg(exec, host, targets, budget.Bytes)
				if err != nil {
					return nil, err
				}
				regHash, outputs = tx.TxHash(), tx.TxOut[:len(tx.TxOut)-1]
			} else {
				tx, f, err := transparentAnchor(exec, host, targets, budget.Bytes)
				if err != nil {
					return nil, err
				}
				frame, outputs = f, tx.TxOut
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if frame != nil {
		regHash = frame.TxID()
	}
	if regHash != id.Hash || uint64(id.Index) >= uint64(len(outputs)) {
		return nil, indexapi.ErrRequest
	}
	snChain, err := envelope.ChainTag(envelope.SatoshiNet, byte(chain))
	if err != nil {
		return nil, err
	}
	origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: id.Hash.String()})
	if err != nil {
		return nil, err
	}
	if origin.System || origin.Chain != snChain || origin.HostTxID != id.Hash.String() {
		return nil, indexapi.ErrChanged
	}
	if !q.ExpectedView.MatureBlock(chain, *source.Block) || !q.ExpectedView.MatureBlock(snChain, origin.Block) {
		return nil, indexapi.ErrNotReady
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: q, Chain: snChain, IDs: []string{id.String()}}); err != nil {
		return nil, err
	}
	return outputs[id.Index], nil
}
