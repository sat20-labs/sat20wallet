package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"reflect"
	"slices"
	"strings"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// EthereumNetwork is trusted caller configuration, not values learned from an
// untrusted signing request. Genesis is lowercase 32-byte hex without 0x and is
// pinned against the XAP instance. Host ChainID must be provisioned with this
// genesis; an EVM signature itself binds ChainID, not the chain's genesis hash.
type EthereumNetwork struct {
	ChainID *big.Int
	Genesis string
}

// Caller supplies fresh fee facts. This method does not query host RPC, reserve
// a nonce, estimate execution gas or claim the ETH balance covers the budget.
type EthereumFeeBudget struct {
	Nonce                uint64
	GasLimit             uint64
	MaxPriorityFeePerGas *big.Int
	MaxFeePerGas         *big.Int
	MaxFeeWei            *big.Int
}

type SignedEthereumCarrier struct {
	raw    []byte
	txid   string
	maxFee *big.Int
	txID   envelope.TxID
}

func (t *SignedEthereumCarrier) Bytes() []byte {
	if t == nil {
		return nil
	}
	return bytes.Clone(t.raw)
}
func (t *SignedEthereumCarrier) HostTxID() string {
	if t == nil {
		return ""
	}
	return t.txid
}
func (t *SignedEthereumCarrier) TxID() envelope.TxID {
	if t == nil {
		return [32]byte{}
	}
	return t.txID
}
func (t *SignedEthereumCarrier) MaxFeeWei() *big.Int {
	if t == nil {
		return nil
	}
	return new(big.Int).Set(t.maxFee)
}

// Pin the optional ETH address from the independently cloned, selected wallet.
// The signer interface is local trusted wallet code. A change after pinning is
// rejected; the actual signed transaction must recover to this exact address.
func pinEthereumIdentity(w common.BaseWallet) (string, error) {
	backend, ok := w.(common.EthereumWallet)
	if !ok {
		return "", errors.New("wallet does not support Ethereum signing")
	}
	got, err := backend.GetEthereumAddress()
	if err != nil {
		return "", err
	}
	if !ethcommon.IsHexAddress(got) {
		return "", errors.New("invalid Ethereum wallet address")
	}
	return ethcommon.HexToAddress(got).Hex(), nil
}

// EthereumAddress is independent of the Bitcoin P2TR public key. It remains
// tied to the immutable subaccount view captured by NewHostWallet.
func (w *HostWallet) EthereumAddress() (string, error) {
	if w == nil || nilWallet(w.backend) {
		return "", errors.New("uninitialized host wallet")
	}
	if w.ethereumError != nil {
		return "", w.ethereumError
	}
	if w.ethereumAddress == "" || w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
		return "", errors.New("Ethereum wallet subaccount changed")
	}
	got, err := pinEthereumIdentity(w.backend)
	if err != nil {
		return "", err
	}
	if got != w.ethereumAddress {
		return "", errors.New("Ethereum address differs from pinned BIP44/60 identity")
	}
	return w.ethereumAddress, nil
}
func ethCarrierGenesis(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, e := hex.DecodeString(s)
	return e == nil
}
func ethCarrierNumber(x *big.Int, positive bool) bool {
	return x != nil && x.Sign() >= 0 && x.BitLen() <= 256 && (!positive || x.Sign() > 0)
}

// Snapshot caller-owned numbers before any wallet or network calls. Both host
// profiles pay their own native gas; neither carries ETH value to the recipient.
func ethereumCarrierFeeTemplate(chainID *big.Int, b EthereumFeeBudget) (*types.DynamicFeeTx, *big.Int, error) {
	if !ethCarrierNumber(chainID, true) || !ethCarrierNumber(b.MaxPriorityFeePerGas, false) ||
		!ethCarrierNumber(b.MaxFeePerGas, true) || !ethCarrierNumber(b.MaxFeeWei, true) ||
		b.GasLimit < 21000 || b.MaxPriorityFeePerGas.Cmp(b.MaxFeePerGas) > 0 {
		return nil, nil, indexapi.ErrRequest
	}
	cap := new(big.Int).Set(b.MaxFeePerGas)
	maxFee := new(big.Int).Mul(new(big.Int).SetUint64(b.GasLimit), cap)
	if maxFee.Cmp(b.MaxFeeWei) > 0 {
		return nil, nil, errors.New("Ethereum gas exceeds approved maximum fee")
	}
	return &types.DynamicFeeTx{
		ChainID: new(big.Int).Set(chainID), Nonce: b.Nonce,
		GasTipCap: new(big.Int).Set(b.MaxPriorityFeePerGas), GasFeeCap: cap,
		Gas: b.GasLimit, Value: new(big.Int),
	}, maxFee, nil
}

func ethereumCarrierTo(fees *types.DynamicFeeTx, to ethcommon.Address, data []byte) *types.Transaction {
	fees.To, fees.Data = &to, data
	return types.NewTx(fees)
}

// BuildETHTransparent embeds a reviewed transparent transfer in a zero-value
// self-send. The transfer carries the protocol fee and recipients. The host
// budget covers the separate Ethereum fee for the account signing this intent.
func BuildETHTransparent(transfer txcore.TieredTransfer, sender ethcommon.Address, chainID *big.Int,
	hostBudget EthereumFeeBudget, maxBytes int) (*types.Transaction, error) {
	if sender == (ethcommon.Address{}) || maxBytes <= 0 || maxBytes > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	fees, _, err := ethereumCarrierFeeTemplate(chainID, hostBudget)
	if err != nil {
		return nil, err
	}
	data, err := txcore.EncodeTieredTransfer(transfer, maxBytes)
	if err != nil {
		return nil, err
	}
	e := envelope.Envelope{Operation: envelope.Transfer, Data: data}
	if _, err := txcore.ParseEthereumTransparentTransfer(e, transfer.Context, maxBytes); err != nil {
		return nil, err
	}
	calldata, err := envelope.Encode(e, maxBytes)
	if err != nil {
		return nil, err
	}
	return ethereumCarrierTo(fees, sender, calldata), nil
}

// BuildETHSemiBTC embeds the prepared M transfer in a zero-value Ethereum
// self-send. Bitcoin ownership is determined by the signed target outpoint.
func BuildETHSemiBTC(ctx envelope.Context, calldata []byte, sender ethcommon.Address, chainID *big.Int,
	hostBudget EthereumFeeBudget, maxBytes int) (*types.Transaction, error) {
	if sender == (ethcommon.Address{}) || maxBytes <= 0 || maxBytes > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	fees, _, err := ethereumCarrierFeeTemplate(chainID, hostBudget)
	if err != nil {
		return nil, err
	}
	f, err := txcore.ParseEthereumSemiLocal(calldata, ctx, maxBytes)
	if err != nil {
		return nil, err
	}
	if _, ok := f.BitcoinTarget(); !ok {
		return nil, indexapi.ErrUnsupported
	}
	if err := f.CheckPayment([20]byte(sender), [20]byte(sender)); err != nil {
		return nil, err
	}
	return ethereumCarrierTo(fees, sender, bytes.Clone(calldata)), nil
}

// BuildEthereumPaidMint builds an unsigned type-2 intent for ordinary,
// transparent non-Gas minting. The mint recipient is To, and the ETH value
// is zero. Calldata binds the canonical ticker, explicit XAP Gas inputs and
// optional transparent Gas change, with actual issuance amount and precisions.
//
// hostBudget caps ETH fees only and never substitutes for XAP Gas. This
// builder checks the wire intent, not the instance, deployment, input
// authority, exact protocol fee or recipient code at execution. It neither
// estimates native gas nor signs, submits or returns a PreparedAction.
func BuildEthereumPaidMint(xctx envelope.Context, chainID *big.Int, recipient, ticker string,
	gasInputs []envelope.OutPoint, batch *big.Int, precision uint8, change *txcore.TieredTransferOutput,
	gasPrecision uint8, hostBudget EthereumFeeBudget, maxBytes int) (*types.Transaction, error) {
	if !ethcommon.IsHexAddress(recipient) || maxBytes <= 0 || maxBytes > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	fees, _, err := ethereumCarrierFeeTemplate(chainID, hostBudget)
	if err != nil {
		return nil, err
	}
	calldata, err := txcore.PackEthereumPaidMint(xctx, ticker, gasInputs, batch, precision, change, gasPrecision, maxBytes)
	if err != nil {
		return nil, err
	}
	unsigned := ethereumCarrierTo(fees, ethcommon.HexToAddress(recipient), calldata)
	actual := unsigned.Data()
	parsed, err := txcore.ParseEthereumPaidMint(actual, xctx.Chain, maxBytes)
	if err != nil || !bytes.Equal(actual, calldata) || parsed.Context != xctx || parsed.Ticker != ticker ||
		!slices.Equal(parsed.GasInputs, gasInputs) || (parsed.Change == nil) != (change == nil) ||
		parsed.MintAmount.Precision != int(precision) || parsed.MintAmount.Value.Cmp(batch) != 0 ||
		(change != nil && parsed.ChangePrecision != gasPrecision) {
		return nil, indexapi.ErrRequest
	}
	return unsigned, nil
}

// SignEthereumCarrier encodes the exact self-verified XAP envelope as the data
// of a zero-value EOA self-send. XAP recipient networks live inside that envelope;
// they are NOT Ethereum 'to' destinations. The wallet signs locally. No contract
// invocation, key export, node fallback or broadcast is performed here.
func (c *IndexClient) SignEthereumCarrier(ctx context.Context, p *PreparedAction, w *HostWallet, network EthereumNetwork, budget EthereumFeeBudget) (*SignedEthereumCarrier, error) {
	if c == nil || p == nil || w == nil || ctx == nil || p.context.Chain>>8 != 2 || !ethCarrierGenesis(network.Genesis) {
		return nil, indexapi.ErrRequest
	}
	fees, maxFee, err := ethereumCarrierFeeTemplate(network.ChainID, budget)
	if err != nil {
		return nil, err
	}
	if err := c.CheckPrepared(ctx, p); err != nil {
		return nil, err
	}
	status, err := c.Status(ctx)
	if err != nil {
		return nil, err
	}
	found := false
	for _, h := range status.Identity.Hosts {
		if h.Chain == p.context.Chain {
			found = h.Genesis == network.Genesis
		}
	}
	if !found {
		return nil, indexapi.ErrInstance
	}
	address, err := w.EthereumAddress()
	if err != nil {
		return nil, err
	}
	to := ethcommon.HexToAddress(address)
	unsigned := ethereumCarrierTo(fees, to, p.Bytes())
	signed, err := w.SignEthereumIntent(ctx, unsigned, maxFee)
	if err != nil {
		return nil, err
	}
	if err := c.CheckPrepared(ctx, p); err != nil {
		return nil, err
	}
	signed.txID = p.txID
	return signed, nil
}

// SignEthereumIntent signs an already reviewed zero-value EIP-1559 host
// transaction using this pinned account. It is the shared host-signature
// boundary for T/M/F. The caller must independently check XAP semantics,
// deployment, proofs, input authorization and the source view before and
// after signing. This method does not derive a virtual ID or broadcast.
func (w *HostWallet) SignEthereumIntent(ctx context.Context, unsigned *types.Transaction, approvedMaxFee *big.Int) (*SignedEthereumCarrier, error) {
	if ctx == nil || unsigned == nil || unsigned.Type() != types.DynamicFeeTxType ||
		unsigned.To() == nil || unsigned.Value().Sign() != 0 ||
		!ethCarrierNumber(unsigned.ChainId(), true) || !ethCarrierNumber(unsigned.GasTipCap(), false) ||
		!ethCarrierNumber(unsigned.GasFeeCap(), true) || !ethCarrierNumber(approvedMaxFee, true) ||
		unsigned.Gas() < 21000 || unsigned.GasTipCap().Cmp(unsigned.GasFeeCap()) > 0 ||
		len(unsigned.Data()) > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	maxFee := new(big.Int).Mul(new(big.Int).SetUint64(unsigned.Gas()), unsigned.GasFeeCap())
	if maxFee.Cmp(approvedMaxFee) > 0 {
		return nil, errors.New("Ethereum gas exceeds approved maximum fee")
	}
	address, err := w.EthereumAddress()
	if err != nil {
		return nil, err
	}
	chainID := unsigned.ChainId()
	// Reject already signed intents, rather than silently re-signing them.
	v, r, sigS := unsigned.RawSignatureValues()
	if v.Sign() != 0 || r.Sign() != 0 || sigS.Sign() != 0 {
		return nil, indexapi.ErrRequest
	}
	intent, err := unsigned.MarshalBinary()
	if err != nil {
		return nil, err
	}
	if len(intent) > indexapi.MaxBytes {
		return nil, indexapi.ErrRequest
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signedBytes, err := w.backend.(common.EthereumWallet).SignEthereumTransaction(common.EthereumSignRequest{UnsignedTransaction: bytes.Clone(intent), ChainID: new(big.Int).Set(chainID), From: address, MaxFeeWei: new(big.Int).Set(maxFee)})
	if err != nil {
		return nil, err
	}
	if len(signedBytes) == 0 || len(signedBytes) > indexapi.MaxBytes {
		return nil, errors.New("invalid signed Ethereum transaction size")
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(signedBytes); err != nil || signed.Type() != types.DynamicFeeTxType {
		return nil, errors.New("wallet returned invalid Ethereum transaction")
	}
	canonical, err := signed.MarshalBinary()
	if err != nil || !bytes.Equal(canonical, signedBytes) {
		return nil, errors.New("wallet returned noncanonical Ethereum transaction")
	}
	signer := types.NewLondonSigner(chainID)
	sender, err := types.Sender(signer, &signed)
	if err != nil || sender != ethcommon.HexToAddress(address) || signer.Hash(&signed) != signer.Hash(unsigned) {
		return nil, errors.New("wallet changed approved Ethereum sender or transaction")
	}
	if current, err := w.EthereumAddress(); err != nil || current != address {
		return nil, errors.New("Ethereum wallet identity changed during signing")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &SignedEthereumCarrier{raw: canonical, txid: signed.Hash().Hex(), maxFee: maxFee}, nil
}

// EthereumSemiMintProver is an offline-loaded M mint relation for one layout.
type EthereumSemiMintProver interface {
	MatchesLayout(bool, txcore.Budget) bool
	Build(txcore.View, txcore.EthereumPublicMintDeployment, []txcore.EthereumSemiLocalInput,
		txcore.PrivateMintBody, [20]byte, [20]byte, [32]byte, [32]byte, [32]byte) ([]byte, error)
}

// EthereumSemiMintProvers holds the fixed M mint relations by output shape.
// The wallet selects the prover only after validating the issuance plan.
type EthereumSemiMintProvers struct {
	Exact  EthereumSemiMintRelation
	Change EthereumSemiMintRelation
}

type EthereumSemiMintRelation interface {
	EthereumSemiMintProver
	Relation() string
}

func (p *EthereumSemiMintProvers) prover(change bool) EthereumSemiMintRelation {
	if p == nil {
		return nil
	}
	prover := p.Exact
	if change {
		prover = p.Change
	}
	if prover == nil || prover.Relation() != txcore.EthereumSemiLocalMintRelation(change) {
		return nil
	}
	return prover
}

func (p *EthereumSemiMintProvers) MatchesLayout(change bool, budget txcore.Budget) bool {
	prover := p.prover(change)
	return prover != nil && prover.MatchesLayout(change, budget)
}

func (p *EthereumSemiMintProvers) Build(v txcore.View, deployment txcore.EthereumPublicMintDeployment,
	previous []txcore.EthereumSemiLocalInput, plan txcore.PrivateMintBody, from, to [20]byte, view, seed, sender [32]byte) ([]byte, error) {
	defer clear(seed[:])
	defer clear(sender[:])
	change := len(plan.Outputs) == 2
	prover := p.prover(change)
	if prover == nil {
		return nil, indexapi.ErrUnsupported
	}
	return prover.Build(v, deployment, previous, plan, from, to, view, seed, sender)
}

// PrepareEthereumPublicMint returns the reviewed output plan and exact
// calldata for the accepted deployment's immutable MintMode. A T payout
// requires no proof, M binds the real host To and independent view key,
// and F uses the hidden recipient with a native self-send. The caller owns
// the pinned, authenticated source view and must recheck it before signing.
// It does not reserve Gas, authenticate a remote view, or submit a transaction.
func PrepareEthereumPublicMint(v txcore.View, deployment txcore.EthereumPublicMintDeployment,
	previous []txcore.FullNativePublicInput, from, to [20]byte, recipient txcore.Recipient,
	seed, sender [32]byte, withChange bool, extra *big.Int, budget txcore.Budget,
	semi EthereumSemiMintProver, full *txcore.EthereumFullNativeMintProof) (txcore.PrivateMintBody, []byte, error) {
	defer clear(seed[:])
	defer clear(sender[:])
	var zero txcore.PrivateMintBody
	plan, err := txcore.PlanEthereumPublicMint(v, deployment, previous, from, to, withChange, extra, budget)
	if err != nil {
		return zero, nil, err
	}
	tier := deployment.Terms.MintOutputTier()
	var raw []byte
	switch tier {
	case txcore.TierTransparent:
		if semi != nil || full != nil {
			return zero, nil, indexapi.ErrRequest
		}
		ids := make([]envelope.OutPoint, len(plan.Inputs))
		for i, in := range plan.Inputs {
			ids[i] = in.PreviousOutPoint
		}
		var change *txcore.TieredTransferOutput
		if withChange {
			change = &plan.Outputs[1]
		}
		raw, err = txcore.PackEthereumPaidMint(v.Context, deployment.Terms.Ticker, ids,
			plan.Outputs[0].PublicAssets[0].Amount, deployment.Terms.Precision, change, v.Policy.Gas.Precision, budget.Bytes)
	case txcore.TierAssetHidden:
		change := len(plan.Outputs) == 2
		if semi == nil || !semi.MatchesLayout(change, budget) || full != nil || recipient.View == ([32]byte{}) {
			return zero, nil, indexapi.ErrUnsupported
		}
		inputs := make([]txcore.EthereumSemiLocalInput, len(previous))
		for i, p := range previous {
			inputs[i] = txcore.EthereumSemiLocalInput{SemiPrevious: txcore.SemiPrevious{
				ID: p.ID, Context: p.Context, Num: p.ID.Index, Output: p.Output}, Deployments: p.Deployments}
		}
		raw, err = semi.Build(v, deployment, inputs, plan, from, to, recipient.View, seed, sender)
	case txcore.TierFullyHidden:
		if semi != nil || full == nil || !full.MatchesLayout(len(previous), withChange, budget) ||
			recipient.Validate() != nil {
			return zero, nil, indexapi.ErrUnsupported
		}
		raw, err = full.Build(v, deployment, previous, plan, recipient, seed, sender)
	default:
		return zero, nil, indexapi.ErrUnsupported
	}
	if err != nil {
		return zero, nil, err
	}
	// Check the returned carrier against the approved input/output geometry.
	// This is not a replacement for the independent host and proof verifier.
	ids := make([]envelope.OutPoint, len(plan.Inputs))
	for i, in := range plan.Inputs {
		ids[i] = in.PreviousOutPoint
	}
	var outputs []txcore.TieredTransferOutput
	switch tier {
	case txcore.TierTransparent:
		m, err := txcore.ParseEthereumPaidMint(raw, v.Context.Chain, budget.Bytes)
		if err != nil || m.Context != v.Context || m.Ticker != plan.Ticker || !slices.Equal(m.GasInputs, ids) ||
			(m.Change != nil) != withChange || m.MintAmount.Precision != int(deployment.Terms.Precision) ||
			m.MintAmount.Value.Cmp(plan.Outputs[0].PublicAssets[0].Amount) != 0 ||
			(withChange && m.ChangePrecision != v.Policy.Gas.Precision) {
			return zero, nil, indexapi.ErrRequest
		}
		if withChange && !reflect.DeepEqual(*m.Change, plan.Outputs[1]) {
			return zero, nil, indexapi.ErrRequest
		}
	case txcore.TierAssetHidden:
		m, err := txcore.ParseEthereumSemiLocal(raw, v.Context, budget.Bytes)
		if err != nil || m.Operation() != envelope.Mint || m.Ticker() != plan.Ticker ||
			!slices.Equal(m.Inputs(), ids) || m.CheckPayment(from, to) != nil {
			return zero, nil, indexapi.ErrRequest
		}
		outputs = m.Outputs()
		if len(outputs) == 0 || outputs[0].EncryptionKey != recipient.View {
			return zero, nil, indexapi.ErrRequest
		}
	case txcore.TierFullyHidden:
		m, err := txcore.ParseEthereumFullMint(raw, v.Context, budget.Bytes)
		if err != nil || m.Ticker() != plan.Ticker || !slices.Equal(m.GasInputs(), ids) {
			return zero, nil, indexapi.ErrRequest
		}
		b, err := txcore.DecodeEthereumFullMintBody(m.BodyBytes(), v.Context, budget.Bytes)
		if err != nil || b.Fee.Cmp(plan.Fee) != 0 || b.ExtraFee.Cmp(plan.ExtraFee) != 0 {
			return zero, nil, indexapi.ErrRequest
		}
		outputs = m.Outputs()
	}
	if tier != txcore.TierTransparent {
		if len(outputs) != len(plan.Outputs) || outputs[0].Tier != tier || outputs[0].SpendChain != v.Context.Chain ||
			outputs[0].Commitment == ([32]byte{}) || (withChange && !reflect.DeepEqual(outputs[1], plan.Outputs[1])) {
			return zero, nil, indexapi.ErrRequest
		}
	}
	return plan, raw, nil
}

// SignEthereumPublicMint constructs and signs a T/M/F public mint against
// one pinned live view. The caller supplies authenticated predecessor facts;
// the index read below checks the accepted issuance count and deployment
// and view, not independent host consensus. No broadcast or reservation occurs.
// The returned Base and P are reconstructed from the final signed host H.
func (c *IndexClient) SignEthereumPublicMint(ctx context.Context, q indexapi.Query, n CompactNetwork,
	w *HostWallet, network EthereumNetwork, hostFee EthereumFeeBudget, v txcore.View,
	deployment txcore.EthereumPublicMintDeployment, previous []txcore.FullNativePublicInput,
	to [20]byte, recipient txcore.Recipient, seed, sender [32]byte, withChange bool, extra *big.Int,
	semi EthereumSemiMintProver, full *txcore.EthereumFullNativeMintProof) (txcore.PrivateMintBody, *SignedEthereumCarrier, []byte, error) {
	defer clear(seed[:])
	defer clear(sender[:])
	var zero txcore.PrivateMintBody
	if c == nil || ctx == nil || w == nil || q.ExpectedView == nil || n.Policy == nil ||
		q.Scope != indexapi.Live || v.Context.Chain>>8 != uint32(envelope.Ethereum) ||
		v.Context.Universe != n.Policy.Instance().Universe || !ethCarrierGenesis(network.Genesis) {
		return zero, nil, nil, indexapi.ErrRequest
	}
	status, err := c.Status(ctx)
	if err != nil {
		return zero, nil, nil, err
	}
	if !status.Ready || !status.LiveView.Equal(*q.ExpectedView) {
		return zero, nil, nil, indexapi.ErrChanged
	}
	if err := checkNetwork(status, n); err != nil {
		return zero, nil, nil, err
	}
	tip, ok := status.LiveView.Tip(v.Context.Chain)
	if !ok || tip.Height < 0 || v.Height != uint64(tip.Height)+1 {
		return zero, nil, nil, indexapi.ErrChanged
	}
	found := false
	for _, h := range status.Identity.Hosts {
		if h.Chain == v.Context.Chain {
			found = h.Genesis == network.Genesis
		}
	}
	if !found {
		return zero, nil, nil, indexapi.ErrInstance
	}
	btc := n.Policy.Instance().Chain
	d, err := c.ResolvePublicDeployment(ctx, indexapi.NameRequest{Query: q, Name: deployment.Terms.Ticker, TickerOnly: true, Chain: &btc}, n)
	if err != nil {
		return zero, nil, nil, err
	}
	want := deployment.Terms
	want.MintMode = want.MintOutputTier()
	if !reflect.DeepEqual(d.Terms, want) || d.Origin.Chain != deployment.Host.HostChain ||
		d.Origin.HostTxID != deployment.Host.HostTxID || !d.Origin.View.Equal(status.LiveView) {
		return zero, nil, nil, indexapi.ErrChanged
	}
	// Use the read-back definition and count, never a separately supplied mode
	// or a stale caller estimate of available supply.
	if d.Issued == nil || (deployment.Issued != nil && deployment.Issued.Cmp(d.Issued) != 0) {
		return zero, nil, nil, indexapi.ErrChanged
	}
	deployment.Terms = d.Terms
	deployment.Issued = new(big.Int).Set(d.Issued)
	ids := make([]string, len(previous))
	for i, input := range previous {
		ids[i] = input.ID.String()
		origin, err := c.ActionOrigin(ctx, indexapi.ActionOriginRequest{Query: q, TxID: input.ID.Hash.String()})
		if err != nil {
			return zero, nil, nil, err
		}
		if origin.Chain == v.Context.Chain {
			continue
		}
		if origin.Chain != btc {
			return zero, nil, nil, indexapi.ErrUnsupported
		}
		pub, err := c.NotePublication(ctx, indexapi.PublicationRequest{Query: q, SUTXOID: ids[i], RequireBTCImport: true})
		if err != nil {
			return zero, nil, nil, err
		}
		e, err := envelope.Decode(pub.Envelope, n.Budget.Bytes)
		if err != nil {
			return zero, nil, nil, err
		}
		route, err := txcore.ParseBTCMixedTransfer(e, n.Budget.Bytes)
		if err != nil || uint64(pub.Output) >= uint64(len(route.Body.Outputs)) ||
			pub.HostTxID != origin.HostTxID || pub.Chain != origin.Chain || pub.Block != origin.Block ||
			!reflect.DeepEqual(route.Body.Outputs[pub.Output], input.Output) {
			return zero, nil, nil, indexapi.ErrRequest
		}
	}
	if err := c.checkInputAvailability(ctx, indexapi.SpentRequest{Query: q, Chain: v.Context.Chain, IDs: ids}); err != nil {
		return zero, nil, nil, err
	}
	address, err := w.EthereumAddress()
	if err != nil {
		return zero, nil, nil, err
	}
	from := [20]byte(ethcommon.HexToAddress(address))
	fees, maxFee, err := ethereumCarrierFeeTemplate(network.ChainID, hostFee)
	if err != nil {
		return zero, nil, nil, err
	}
	plan, raw, err := PrepareEthereumPublicMint(v, deployment, previous, from, to, recipient,
		seed, sender, withChange, extra, n.Budget, semi, full)
	if err != nil {
		return zero, nil, nil, err
	}
	if err := c.current(ctx, status.LiveView); err != nil {
		return zero, nil, nil, err
	}
	unsigned := ethereumCarrierTo(fees, ethcommon.Address(to), raw)
	signed, err := w.SignEthereumIntent(ctx, unsigned, maxFee)
	if err != nil {
		return zero, nil, nil, err
	}
	host := strings.TrimPrefix(signed.HostTxID(), "0x")
	var base []byte
	var p envelope.TxID
	precision := map[string]uint8{"gas": n.Policy.Precision()}
	switch d.Terms.MintOutputTier() {
	case txcore.TierTransparent:
		m, e := txcore.ParseEthereumPaidMint(raw, v.Context.Chain, n.Budget.Bytes)
		if e != nil {
			return zero, nil, nil, e
		}
		t, e := m.ReconstructTransaction(v.Context, to, n.Budget.Bytes)
		if e != nil {
			return zero, nil, nil, e
		}
		frame, e := t.BuildFrame(nil, n.Budget.Bytes, false)
		if e != nil {
			return zero, nil, nil, e
		}
		base = frame.BaseBytes()
		p, err = m.CanonicalID(v.Context, host, base, n.Budget.Bytes)
	case txcore.TierAssetHidden:
		m, e := txcore.ParseEthereumSemiLocal(raw, v.Context, n.Budget.Bytes)
		if e != nil {
			return zero, nil, nil, e
		}
		base, p, _, err = m.CanonicalBase(host, to, n.Slots, precision, n.Budget.Bytes)
	case txcore.TierFullyHidden:
		e, parseErr := envelope.Decode(raw, n.Budget.Bytes)
		if parseErr != nil {
			return zero, nil, nil, parseErr
		}
		m, parseErr := txcore.ParseEthereumLocalFull(e, v.Context, n.Budget.Bytes)
		if parseErr != nil {
			return zero, nil, nil, parseErr
		}
		base, p, _, err = m.CanonicalBase(host, n.Slots, precision, n.Budget.Bytes)
	default:
		return zero, nil, nil, indexapi.ErrUnsupported
	}
	if err != nil {
		return zero, nil, nil, err
	}
	if len(base) == 0 || p == (envelope.TxID{}) || p.String() == host {
		return zero, nil, nil, indexapi.ErrRequest
	}
	if err := c.current(ctx, status.LiveView); err != nil {
		return zero, nil, nil, err
	}
	signed.txID = p
	return plan, signed, base, nil
}
