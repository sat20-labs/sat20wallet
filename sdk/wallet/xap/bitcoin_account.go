package xap

import (
	"bytes"
	"context"
	"fmt"

	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
)

// btcAccountDust is the P2TR dust threshold at the default Bitcoin relay
// policy. Only P2TR recipient and change outputs use this amount.
const btcAccountDust int64 = 330

// BTCAccountRequest spends explicitly selected BTC funding controlled by a
// single wallet account. Recipients are P2TR addresses in real vout order,
// followed by native change when present and the XAP OP_RETURN. Instruction
// outputs for mint and transfer must refer to these recipient indices.
type BTCAccountRequest struct {
	Instruction     accountbtc.Instruction
	Funding         []BitcoinFeeInput
	Recipients      []string
	Budget          BitcoinFeeBudget
	MaxCarrierBytes int
	verifier        account.MVerifier
}

// SignedBTCAccount is a locally verified account operation awaiting explicit
// submission. Bytes returns a detached copy of the signed Bitcoin transaction.
type SignedBTCAccount struct {
	raw     []byte
	txid    string
	fee     int64
	change  int64
	vbytes  int64
	xctx    envelope.Context
	genesis string
	view    *indexapi.AccountStatus
	history *btcHistoryRelease
}

func (s *SignedBTCAccount) Bytes() []byte    { return bytes.Clone(s.raw) }
func (s *SignedBTCAccount) HostTxID() string { return s.txid }
func (s *SignedBTCAccount) FeeSat() int64    { return s.fee }
func (s *SignedBTCAccount) ChangeSat() int64 { return s.change }
func (s *SignedBTCAccount) VBytes() int64    { return s.vbytes }

// SignBTCAccount constructs and signs one account T operation offline. This
// also permits the fixed GAS deployment TxID to be obtained before configuring
// an indexer. The caller establishes funding availability and selects inputs
// safe to spend. Use the IndexClient method for a verified current host view.
func SignBTCAccount(ctx context.Context, w *HostWallet, network *chaincfg.Params,
	xctx envelope.Context, req BTCAccountRequest) (*SignedBTCAccount, error) {
	if ctx == nil || w == nil || nilWallet(w.backend) {
		return nil, indexapi.ErrRequest
	}
	if err := checkBTCAccountNetwork(network, xctx); err != nil {
		return nil, err
	}
	req.Instruction.Operation = req.Instruction.Operation.OrTransfer()
	if needsBTCOrigin(req) {
		return nil, ErrBTCAccountPreflight
	}
	draft, err := buildBTCAccount(w, network, xctx, req)
	if err != nil {
		return nil, err
	}
	final, err := signBTCExact(ctx, w, draft.tx, draft.fund)
	if err != nil {
		return nil, err
	}
	return packBTCAccount(final, draft, xctx, network.GenesisHash.String())
}

func checkBTCAccountNetwork(network *chaincfg.Params, xctx envelope.Context) error {
	if network == nil || network.GenesisHash == nil || xctx.Chain>>8 != 0 {
		return indexapi.ErrRequest
	}
	var expected *chaincfg.Params
	switch xctx.Chain {
	case uint32(envelope.Mainnet):
		expected = &chaincfg.MainNetParams
	case uint32(envelope.Regtest):
		expected = &chaincfg.RegressionNetParams
	default:
		return indexapi.ErrUnsupported
	}
	universe, err := envelope.NetworkUniverse(byte(xctx.Chain))
	if err != nil || universe != xctx.Universe || *network.GenesisHash != *expected.GenesisHash || network.Net != expected.Net {
		return indexapi.ErrInstance
	}
	return nil
}

type btcAccountDraft struct {
	tx          *wire.MsgTx
	fund        btcFeeSet
	fee, change int64
}

func buildBTCAccount(w *HostWallet, network *chaincfg.Params, xctx envelope.Context, req BTCAccountRequest) (btcAccountDraft, error) {
	var zero btcAccountDraft
	if len(req.Funding) == 0 || len(req.Recipients) > indexapi.MaxItems || req.MaxCarrierBytes < 8 ||
		req.Budget.FeeSat <= 0 || req.Budget.FeeSat > req.Budget.MaxFeeSat || req.Budget.MaxFeeSat > btcutil.MaxSatoshi || req.Budget.MinChangeSat < 0 {
		return zero, indexapi.ErrRequest
	}
	if err := checkBTCAccountVouts(req); err != nil {
		return zero, err
	}
	script, err := btcWalletScript(w, network)
	if err != nil {
		return zero, err
	}
	if err := checkBTCName(req, xctx, script); err != nil {
		return zero, err
	}
	fund, err := readBTCFees(req.Funding, script)
	if err != nil {
		return zero, err
	}
	tx := wire.NewMsgTx(2)
	for _, point := range fund.points {
		tx.AddTxIn(wire.NewTxIn(&point, nil, nil))
	}
	change := fund.total - req.Budget.FeeSat
	for _, address := range req.Recipients {
		out, err := btcAccountRecipient(address, network)
		if err != nil {
			return zero, err
		}
		tx.AddTxOut(out)
		change -= out.Value
	}
	if change < 0 || change > 0 && change < max(req.Budget.MinChangeSat, btcAccountDust) {
		return zero, fmt.Errorf("%w: insufficient funding for Bitcoin fee, recipients and change", indexapi.ErrRequest)
	}
	if change > 0 {
		tx.AddTxOut(wire.NewTxOut(change, script))
	}
	limit := min(req.MaxCarrierBytes, indexapi.MaxSignedTransactionBytes)
	if err := appendBTCSource(tx, req); err != nil {
		return zero, err
	}
	raw, err := accountbtc.Encode(xctx, tx, req.Instruction, limit)
	if err != nil {
		return zero, err
	}
	carrier, err := txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddFullData(raw).Script()
	if err != nil {
		return zero, err
	}
	tx.AddTxOut(wire.NewTxOut(0, carrier))
	if req.Instruction.Private == nil {
		if btcSignedTBytes(tx) > indexapi.MaxSignedTransactionBytes {
			return zero, indexapi.ErrTooLarge
		}
	}
	return btcAccountDraft{tx: tx, fund: fund, fee: req.Budget.FeeSat, change: change}, nil
}

// Single-wallet T spends have one 64-byte P2TR DEFAULT signature per
// input. Include the witness marker/flag and both CompactSizes.
func btcSignedTBytes(tx *wire.MsgTx) int {
	const witnessBytes = 1 + 1 + 64
	return tx.SerializeSizeStripped() + 2 + witnessBytes*len(tx.TxIn)
}

func checkBTCAccountVouts(req BTCAccountRequest) error {
	if btcRuneMint(req) {
		if len(req.Recipients) != 0 {
			return indexapi.ErrRequest
		}
		return nil
	}
	if m := req.Instruction.Private; m != nil {
		if m.Mode.IsMint() {
			if req.Instruction.Operation != envelope.Mint || len(req.Recipients) != 1 || m.Output != 0 ||
				len(req.Instruction.Outputs) != 1 || req.Instruction.Outputs[0].Vout != 0 {
				return indexapi.ErrRequest
			}
			return nil
		}
		local := 1
		if m.ForeignM() {
			local = 0
		}
		if len(req.Funding) > indexapi.MaxItems || req.Instruction.Operation != envelope.Transfer ||
			len(req.Recipients) != local || m.Output != 0 || len(req.Instruction.Outputs) != 0 {
			return indexapi.ErrRequest
		}
		return nil
	}
	switch req.Instruction.Operation {
	case envelope.Deploy, envelope.Burn:
		if len(req.Recipients) != 0 {
			return indexapi.ErrRequest
		}
	case envelope.Mint, envelope.Transfer:
		if len(req.Recipients) == 0 || len(req.Instruction.Outputs) != len(req.Recipients) {
			return indexapi.ErrRequest
		}
		seen := make([]bool, len(req.Recipients))
		for _, out := range req.Instruction.Outputs {
			if uint64(out.Vout) >= uint64(len(seen)) || seen[out.Vout] {
				return indexapi.ErrRequest
			}
			seen[out.Vout] = true
		}
	default:
		return indexapi.ErrUnsupported
	}
	return nil
}

func btcAccountRecipient(address string, network *chaincfg.Params) (*wire.TxOut, error) {
	decoded, err := btcutil.DecodeAddress(address, network)
	if err != nil || !decoded.IsForNet(network) {
		return nil, fmt.Errorf("%w: invalid Bitcoin recipient address for this network", indexapi.ErrRequest)
	}
	if _, ok := decoded.(*btcutil.AddressTaproot); !ok {
		return nil, fmt.Errorf("%w: Bitcoin account recipients require P2TR", indexapi.ErrUnsupported)
	}
	script, err := txscript.PayToAddrScript(decoded)
	if err != nil {
		return nil, err
	}
	return wire.NewTxOut(btcAccountDust, script), nil
}

func packBTCAccount(final *wire.MsgTx, draft btcAccountDraft, xctx envelope.Context, genesis string) (*SignedBTCAccount, error) {
	if final.SerializeSize() > indexapi.MaxSignedTransactionBytes {
		return nil, indexapi.ErrTooLarge
	}
	var raw bytes.Buffer
	if err := final.Serialize(&raw); err != nil {
		return nil, err
	}
	weight := int64(final.SerializeSizeStripped()*3 + final.SerializeSize())
	return &SignedBTCAccount{raw: raw.Bytes(), txid: final.TxHash().String(), fee: draft.fee,
		change: draft.change, vbytes: (weight + 3) / 4, xctx: xctx, genesis: genesis}, nil
}
