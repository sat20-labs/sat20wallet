package xap

import (
	"slices"

	"github.com/btcsuite/btcd/wire"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	snwire "github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// BitcoinBasketRegistration registers the original signed cross-domain
// basket. The supplied conditions reveal only the foreign M payment locks.
func BitcoinBasketRegistration(ctx envelope.Context, signed *wire.MsgTx, carrier uint32,
	conditions [][]byte, network CompactNetwork) (*snwire.NativeXAPFrame, error) {
	if signed == nil || !signed.HasWitness() || ctx.Chain != uint32(sncommon.DevXAPBTCChain) ||
		network.Policy == nil || network.Policy.Instance() != ctx {
		return nil, indexapi.ErrRequest
	}
	budget := network.Budget.Bytes
	basket, err := txcore.ReadBTCBasketExport(signed, carrier, ctx, budget)
	if err != nil {
		return nil, err
	}
	slot, err := xwire.ResolveChainSlot(network.Slots, uint32(sncommon.DevXAPSNChain))
	if err != nil {
		return nil, err
	}
	_, outputs, err := btcRegistrationOutputs(basket.Body, conditions, slot, budget)
	if err != nil {
		return nil, err
	}
	host := signed.TxHash()
	slices.Reverse(host[:])
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{0, byte(envelope.Regtest)}, host[:]...))
	if err != nil {
		return nil, err
	}
	return snwire.NewNativeBTCBasketAnchor(snwire.NativeXAPContext{Universe: ctx.Universe,
		ExecChain: [2]byte{envelope.SatoshiNet, byte(envelope.Regtest)}}, snwire.TxVersion, ascend, slot, outputs, budget)
}

// BitcoinMixedMRegistration reveals each foreign recipient's payment
// condition in original source order and builds the single BTC ASCEND.
func BitcoinMixedMRegistration(ctx envelope.Context, signed *wire.MsgTx, carrier uint32,
	conditions [][]byte, network CompactNetwork) (*snwire.NativeXAPFrame, error) {
	if signed == nil || !signed.HasWitness() || ctx.Chain != uint32(sncommon.DevXAPBTCChain) ||
		network.Policy == nil || network.Policy.Instance() != ctx {
		return nil, indexapi.ErrRequest
	}
	host := signed.TxHash()
	mixed, err := txcore.ReadBTCMixedTransfer(signed, carrier, ctx, host, network.Budget.Bytes)
	if err != nil || !mixed.IsSemiMixedExport() {
		return nil, indexapi.ErrRequest
	}
	e, err := envelope.Decode(mixed.ProofCarrier(), network.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	body, err := txcore.DecodeTieredTransfer(e.Data, network.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	slot, err := xwire.ResolveChainSlot(network.Slots, uint32(sncommon.DevXAPSNChain))
	if err != nil {
		return nil, err
	}
	_, outputs, err := btcRegistrationOutputs(body, conditions, slot, network.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	slices.Reverse(host[:])
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{0, byte(envelope.Regtest)}, host[:]...))
	if err != nil {
		return nil, err
	}
	return snwire.NewNativeBTCMixedMBase(snwire.NativeXAPContext{Universe: ctx.Universe,
		ExecChain: [2]byte{envelope.SatoshiNet, byte(envelope.Regtest)}}, snwire.TxVersion,
		ascend, slot, outputs, network.Budget.Bytes)
}

// BitcoinMixedFRegistration builds one BTC ASCEND from the original ordered
// commitments and recovery groups. The two ETH markers carry their exact C.
func BitcoinMixedFRegistration(ctx envelope.Context, signed *wire.MsgTx, carrier uint32,
	network CompactNetwork) (*snwire.NativeXAPFrame, error) {
	if signed == nil || !signed.HasWitness() || ctx.Chain != uint32(sncommon.DevXAPBTCChain) ||
		network.Policy == nil || network.Policy.Instance() != ctx {
		return nil, indexapi.ErrRequest
	}
	host := signed.TxHash()
	budget := network.Budget.Bytes
	mixed, err := txcore.ReadBTCFullMove(signed, carrier, ctx, host, signed.WitnessHash(), network.Slots, budget)
	if err != nil || !mixed.IsMixedFullMove() {
		return nil, indexapi.ErrRequest
	}
	e, err := envelope.Decode(mixed.ProofCarrier(), budget)
	if err != nil {
		return nil, err
	}
	body, err := txcore.DecodeTieredTransfer(e.Data, budget)
	if err != nil {
		return nil, err
	}
	slices.Reverse(host[:])
	_, frame, err := bitcoinMixedFAnchor(ctx, host, body, network.Slots, budget)
	return frame, err
}

func bitcoinMixedFAnchor(ctx envelope.Context, host [32]byte, body txcore.TieredTransfer,
	slots map[byte]uint32, budget int) ([]*snwire.TxOut, *snwire.NativeXAPFrame, error) {
	slot, err := xwire.ResolveChainSlot(slots, uint32(sncommon.DevXAPSNChain))
	if err != nil {
		return nil, nil, err
	}
	receipts, outputs, err := btcRegistrationOutputs(body, nil, slot, budget)
	if err != nil {
		return nil, nil, err
	}
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{0, byte(envelope.Regtest)}, host[:]...))
	if err != nil {
		return nil, nil, err
	}
	frame, err := snwire.NewNativeBTCMixedFBase(snwire.NativeXAPContext{Universe: ctx.Universe,
		ExecChain: [2]byte{envelope.SatoshiNet, byte(envelope.Regtest)}}, snwire.TxVersion,
		ascend, slot, outputs, budget)
	return receipts, frame, err
}

func btcRegistrationOutputs(body txcore.TieredTransfer, conditions [][]byte, slot byte,
	budget int) ([]*snwire.TxOut, []*snwire.TxOut, error) {
	receipts, markers, err := txcore.ProjectBTCAnchorOutputs(body, conditions, slot, budget)
	if err != nil {
		return nil, nil, err
	}
	outputs := make([]*snwire.TxOut, 0, len(receipts)+len(markers))
	for _, receipt := range receipts {
		outputs = append(outputs, receipt.Output)
	}
	n := len(outputs)
	for _, marker := range markers {
		outputs = append(outputs, marker.Output)
	}
	return outputs[:n:n], outputs, nil
}

// BitcoinSemiSNRegistration constructs the witnessless registration for the
// signed BTC carrier and the receiver's committed SatoshiNet payment script.
func BitcoinSemiSNRegistration(ctx envelope.Context, signed *wire.MsgTx, carrier uint32,
	payment []byte, network CompactNetwork) (*snwire.NativeXAPFrame, error) {
	if signed == nil || ctx.Chain != uint32(sncommon.DevXAPBTCChain) {
		return nil, indexapi.ErrRequest
	}
	mixed, err := txcore.ReadBTCMixedTransfer(signed, carrier, ctx, signed.TxHash(), network.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	ascend, body, selected, slot, err := bitcoinPrivateAnchor(ctx, signed, mixed, txcore.TierAssetHidden, network)
	if err != nil {
		return nil, err
	}
	commitment, err := txcore.BTCSemiPayment(payment)
	if err != nil || commitment != selected.PaymentCommitment {
		return nil, indexapi.ErrRequest
	}
	recovery := body.Recovery[selected.Group]
	_, registration, err := snwire.NewNativeXAPBTCInboundMSlottedBase(snwire.NativeXAPContext{
		Universe: ctx.Universe, ExecChain: [2]byte{1, byte(envelope.Regtest)},
	}, snwire.TxVersion, ascend, payment, snwire.NativeXAPBTCInboundMOutput{
		EntryCount: uint64(selected.EntryCount), Commitment: selected.Commitment, EncryptionKey: selected.EncryptionKey,
		Ephemeral: body.Ephemeral, Ciphertext: recovery.Ciphertext, Tag: recovery.Tag,
	}, slot, network.Budget.Bytes)
	return registration, err
}

// BitcoinFullSNRegistration constructs the witnessless registration for the
// signed BTC creation. Precisions come from the wallet's authenticated catalog.
func BitcoinFullSNRegistration(ctx envelope.Context, signed *wire.MsgTx, carrier uint32,
	precisions map[string]uint8, network CompactNetwork) (*snwire.NativeXAPFrame, error) {
	if signed == nil || ctx.Chain != uint32(sncommon.DevXAPBTCChain) {
		return nil, indexapi.ErrRequest
	}
	mixed, err := txcore.ReadBTCFullCreation(signed, carrier, ctx, signed.TxHash(), network.Slots, precisions, network.Budget.Bytes)
	if err != nil {
		return nil, err
	}
	ascend, body, selected, slot, err := bitcoinPrivateAnchor(ctx, signed, mixed, txcore.TierFullyHidden, network)
	if err != nil {
		return nil, err
	}
	recovery := body.Recovery[selected.Group]
	return snwire.EncodeNativeXAPBTCFullLocalBase(snwire.NativeXAPContext{
		Universe: ctx.Universe, ExecChain: [2]byte{1, byte(envelope.Regtest)},
	}, snwire.TxVersion, slot, ascend, snwire.NativeXAPBTCFullOutput{
		Commitment: selected.Commitment, Ephemeral: body.Ephemeral, Ciphertext: recovery.Ciphertext, Tag: recovery.Tag,
	}, network.Budget.Bytes)
}

func bitcoinPrivateAnchor(ctx envelope.Context, signed *wire.MsgTx, mixed *txcore.BTCMixedTransfer,
	tier txcore.DisclosureTier, network CompactNetwork) ([]byte, txcore.TieredTransfer, txcore.TieredTransferOutput, byte, error) {
	var body txcore.TieredTransfer
	var selected txcore.TieredTransferOutput
	if !signed.HasWitness() || network.Policy == nil || network.Policy.Instance().Universe != ctx.Universe {
		return nil, body, selected, 0, indexapi.ErrRequest
	}
	slot, err := xwire.ResolveChainSlot(network.Slots, uint32(sncommon.DevXAPSNChain))
	if err != nil {
		return nil, body, selected, 0, err
	}
	f, err := envelope.Decode(mixed.ProofCarrier(), network.Budget.Bytes)
	if err != nil || f.Operation != envelope.Transfer || len(f.Proofs) == 0 {
		return nil, body, selected, 0, indexapi.ErrRequest
	}
	body, err = txcore.DecodeTieredTransfer(f.Data, network.Budget.Bytes)
	routes := mixed.Outputs()
	if err != nil || body.Context != ctx || len(body.Outputs) != len(routes) {
		return nil, body, selected, 0, indexapi.ErrRequest
	}
	found := false
	for i, out := range body.Outputs {
		if routes[i].Physical && out.Tier == txcore.TierTransparent && out.SpendChain == ctx.Chain {
			continue
		}
		if found || routes[i].Physical || out.Tier != tier || out.SpendChain != uint32(sncommon.DevXAPSNChain) ||
			uint64(out.Group) >= uint64(len(body.Recovery)) {
			return nil, body, selected, 0, indexapi.ErrUnsupported
		}
		selected, found = out, true
	}
	if !found {
		return nil, body, selected, 0, indexapi.ErrUnsupported
	}
	h := signed.TxHash()
	slices.Reverse(h[:])
	ascend, err := sncommon.EncodePureXAPAscendScript(append([]byte{0, byte(envelope.Regtest)}, h[:]...))
	return ascend, body, selected, slot, err
}
