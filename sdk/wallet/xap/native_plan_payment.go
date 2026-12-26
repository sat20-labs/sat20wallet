//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"math/big"

	"github.com/sat20-labs/satoshinet/chaincfg"
	"github.com/sat20-labs/satoshinet/contract"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
	xwire "github.com/sat20-labs/xaplib/wire"
)

// NativeTStatus includes withdrawals and D3 departures. An exported
// output never enters the local spendable set. Output facts are
// for the returned view. Admission rechecks the active parent independently.
type NativeTStatus struct {
	market map[uint32]txcore.SemiOpening
	joint  *txcore.TieredTransfer
	TxID   string
	indexapi.NativeTRecord
	Heads        accounteth.Heads
	Inputs       map[wire.OutPoint]txscript.NativeXAPPrevout
	Outputs      []txscript.NativeXAPPrevout
	GasFee       *big.Int
	SatFee       int64
	ETHAt, BTCAt uint64
	// InvalidTarget records an ineffective BTC M exit, not a rejected
	// native transaction. A later spend leaves a valid target intact.
	InvalidTarget bool
	// Burned is the signed T destruction basket, never a spendable receipt.
	Burned      wire.TxAssets
	PrivateBurn bool // ordinal zero is an authenticated destruction record
	semi        *txcore.NativeMToTStatement
	full        []txcore.DevVerifiedNativeFOutput
	fields      []txcore.DevNativeFToFRecoveryFields
	basket      *txcore.AccountExport
	credit      *txcore.NativeCSource
	outC        *txcore.NativeCSource
	cEffect     *account.CEffect
	cv          txcore.CVerifier
	budget      int
	exit        account.MIntent
	departure   *account.BasketCoin
}

// PrepareNativeTExit pays one ticker in atomic units from an actual T
// prevout. A nonempty remainder goes to the input lock at vout 1.
func PrepareNativeTExit(ctx wire.NativeXAPContext, id wire.OutPoint, prev *wire.TxOut, route []byte,
	ticker string, units *big.Int, maxBytes int) (*wire.NativeXAPFrame, error) {
	if !xwire.NativeExitChangeEnabled || ctx.ExecChain != [2]byte{envelope.SatoshiNet, envelope.PlanNetwork} ||
		prev == nil || prev.Value != 0 || prev.SAssets != nil || !txscript.IsPayToTaproot(prev.PkScript) {
		return nil, indexapi.ErrRequest
	}
	selected, back, err := nativeTExitParts(prev, wire.AssetName{Protocol: "xap", Type: "f", Ticker: ticker}, units)
	if err != nil {
		return nil, err
	}
	return prepareDeAnchor(ctx, []*wire.TxIn{wire.NewTxIn(&id, nil, nil)}, selected, route, back, maxBytes)
}

// T, C, M and F destinations consume the same T basket. Preserve all
// metadata and the actual input script on the optional native return.
func nativeTExitParts(prev *wire.TxOut, name wire.AssetName, units *big.Int) (*wire.TxOut, *wire.TxOut, error) {
	if units == nil || units.Sign() <= 0 {
		return nil, nil, indexapi.ErrRequest
	}
	var pay wire.TxAssets
	for i := range prev.Assets {
		a := &prev.Assets[i]
		if a.Amount.Value == nil || a.Amount.Value.Sign() <= 0 || a.BindingSat != 0 {
			return nil, nil, indexapi.ErrRequest
		}
		if a.Name != name {
			continue
		}
		if len(pay) != 0 || units.Cmp(a.Amount.Value) > 0 {
			return nil, nil, indexapi.ErrRequest
		}
		pay = wire.TxAssets{*a.Clone()}
		pay[0].Amount.Value.Set(units)
	}
	rest := prev.Assets
	if len(pay) != 1 || rest.Split(pay) != nil {
		return nil, nil, indexapi.ErrRequest
	}
	var back *wire.TxOut
	if len(rest) > 0 {
		back = wire.NewTxOut(0, rest, prev.PkScript)
	}
	selected := wire.NewTxOut(0, pay, prev.PkScript)
	return selected, back, nil
}

func (r *NativeTStatus) exported(i uint32) bool {
	return i == 0 && (r.ETHAt != 0 || r.BTCAt != 0)
}

// Spendable reports availability for a payment in the next block. An
// inbound registration must already have one confirmed successor.
func (r *NativeTStatus) Spendable(i uint32) bool {
	return r != nil && (uint64(i) >= uint64(len(r.Outputs)) || !xwire.TemplateFunding(r.Outputs[i].Output)) && !(i == 0 && (len(r.Burned) > 0 || r.PrivateBurn)) && !r.exported(i) && uint64(i) < uint64(len(r.Spent)) && !r.Spent[i] &&
		(r.Registration == nil || r.Block.Height < r.Heads.Native.Height) &&
		(r.Slot != 0 || r.Heads.Native.Height+1-r.Block.Height >= uint64(chaincfg.XAPParams().CoinbaseMaturity))
}

type nativeTView struct {
	status  indexapi.AccountStatus
	history *chainview.History
	heads   accounteth.Heads
	native  wire.NativeXAPContext
}

func (c *IndexClient) nativeTView(ctx context.Context) (nativeTView, error) {
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nativeTView{}, err
	}
	if c.semi != nil && !c.semi.Matches(s.Rules) {
		return nativeTView{}, indexapi.ErrChanged
	}
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return nativeTView{}, err
	}
	native := wire.NativeXAPContext{Universe: s.Rules.Bitcoin.Universe, ExecChain: [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}}
	return nativeTView{s, h, heads, native}, nil
}

func (c *IndexClient) nativeTPage(ctx context.Context, v nativeTView, id string, track bool) (indexapi.PlanViewPage, error) {
	q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch, NativeID: id, Track: track}
	return c.readPlanView(ctx, q, &v.heads)
}

// Verify a payment or a registration against the same accepted header.
func nativeMember(v nativeTView, id string, r *indexapi.NativeTRecord, tx *wire.MsgTx) error {
	f, err := v.history.FrameAt(r.Block.Height)
	var header wire.BlockHeader
	if err != nil || f.Point != r.Block || len(r.Header) != wire.MaxBlockHeaderPayload || header.Deserialize(bytes.NewReader(r.Header)) != nil ||
		header.BlockHash() != f.Hash || header.PrevBlock != f.Parent {
		return indexapi.ErrChanged
	}
	hash := tx.TxHash()
	root, err := r.Root(hash)
	if err != nil || root != header.MerkleRoot || hash.String() != id {
		return indexapi.ErrChanged
	}
	return nil
}

func (c *IndexClient) nativeDeployment(ctx context.Context, s indexapi.AccountStatus, heads accounteth.Heads, ticker string) (txscript.NativeXAPRegisteredAsset, error) {
	var z txscript.NativeXAPRegisteredAsset
	page, err := c.AccountRead(ctx, indexapi.AccountAssetPath, indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Ticker: ticker})
	if err != nil {
		return z, err
	}
	if err := c.checkBTCDeployment(ctx, s, heads, page.Asset); err != nil {
		return z, err
	}
	if page.Asset.Terms.Ticker != ticker || ticker == "gas" && (page.Asset.TxID != s.Rules.GasTxID || page.Asset.Terms.Precision != s.Rules.GasPrecision) {
		return z, indexapi.ErrChanged
	}
	return txscript.NativeXAPRegisteredAsset{Precision: page.Asset.Terms.Precision,
		Deployment: txscript.NativeXAPDeployment{Chain: [2]byte{envelope.Bitcoin, envelope.PlanNetwork}, HostTxID: page.Asset.TxID}}, nil
}

// Read one level only. A payment's inputs are checked against their exact
// accepted outputs, without recursively following the entire payment graph.
func (c *IndexClient) nativeTOriginal(ctx context.Context, v nativeTView, id string, r *indexapi.NativeTRecord) (*NativeTStatus, *wire.MsgTx, error) {
	s := v.status
	var err error
	var tx *wire.MsgTx
	if r == nil || r.Plain || r.Slot == 0 {
		return nil, nil, indexapi.ErrNotFound
	}
	result := &NativeTStatus{TxID: id, NativeTRecord: *r, Heads: v.heads, GasFee: new(big.Int)}
	if a := r.Registration; a != nil {
		var anchor wire.MsgTx
		if err := anchor.Deserialize(bytes.NewReader(r.Original)); err != nil {
			return nil, nil, indexapi.ErrChanged
		}
		slot, hidden := anchor.NativeXAPSemiSpendChainSlot()
		switch {
		case len(anchor.TxOut) == 1 && anchor.TxOut[0].IsFAnchor():
			if c.semi.Full() == nil || !c.semi.UsesBaskets() || !s.Rules.NativeM || c.semi.Slot() != s.Rules.NativeSlot {
				return nil, nil, indexapi.ErrChanged
			}
			_, _, err = wire.ParseNativeXAPFullInboundBase(r.Original, v.native, wire.TxVersion, c.semi.Slot(), wire.MaxBlockPayload)
			tx = &anchor
		case hidden:
			if c.semi == nil || !s.Rules.NativeM || slot != s.Rules.NativeSlot || slot != c.semi.Slot() {
				return nil, nil, indexapi.ErrChanged
			}
			tx, _, err = wire.ParseNativeInboundMBase(r.Original, v.native, wire.TxVersion, slot, wire.MaxBlockPayload)
		case a.SourceChain == s.Chain:
			tx, _, err = wire.ParseNativeXAPBTCInboundTBase(r.Original, v.native, wire.TxVersion, wire.MaxBlockPayload)
		case a.SourceChain == accounteth.Chain:
			tx, _, err = wire.ParseNativeXAPETHInboundTBase(r.Original, v.native, wire.TxVersion, wire.MaxBlockPayload)
		default:
			return nil, nil, indexapi.ErrChanged
		}
		if err != nil || a.Native != r.Block || a.Slot != r.Slot || a.TxID != id || a.ETHAt != 0 || a.BTCAt != 0 {
			return nil, nil, indexapi.ErrChanged
		}
		if err := c.checkAnchor(ctx, v, tx, r, result); err != nil {
			return nil, nil, err
		}
	} else {
		tx, _, err = parseNativePayment(r.Original, v.native)
		if err != nil || tx.IsNativeXAPSemiSpend() && c.semi == nil || txscript.PlanLocalF(tx) && !c.semi.LocalF(tx) {
			return nil, nil, indexapi.ErrChanged
		}
	}
	if nativeMember(v, id, r, tx) != nil || len(tx.TxOut) != len(r.Spent) {
		return nil, nil, indexapi.ErrChanged
	}
	if txscript.NativePrivateBurn(tx) {
		if !r.Spent[0] {
			return nil, nil, indexapi.ErrChanged
		}
		result.PrivateBurn = true
	}
	if txscript.NativeTBurn(tx) {
		if !r.Spent[0] {
			return nil, nil, indexapi.ErrChanged
		}
		result.Burned = tx.TxOut[0].Assets.Clone()
	}
	if txscript.NativeTransparentD3(tx) || txscript.NativeSemiD3(tx) || txscript.NativeFullD3(tx) {
		dest, _, ok := txscript.PlanRecipient(tx)
		if txscript.NativeFullD3(tx) {
			coin, e := c.semi.FullExit(tx)
			if e != nil {
				return nil, nil, e
			}
			result.departure = &coin
			dest, ok = coin.Previous.Output.SpendChain, true
		} else if txscript.NativeSemiD3(tx) && !txscript.NativePrivateToT(tx) {
			if txscript.NativeCD3(tx) {
				dest, _, err = c.semi.CDestination(tx)
			} else if c.semi.UsesBaskets() {
				var coin account.BasketCoin
				coin, err = c.semi.BasketExit(tx)
				result.departure = &coin
				dest = coin.Previous.Output.SpendChain
			} else {
				dest, result.exit, err = c.semi.AccountExit(tx)
			}
			ok = err == nil
		}
		target, e := v.history.At(dest, r.Block)
		if !ok || e != nil || !r.Spent[0] || target.Boundary() == 0 || len(tx.TxOut) != 1 && !txscript.PlanExitChange(tx) {
			return nil, nil, indexapi.ErrChanged
		}
		if coin := result.departure; coin != nil {
			coin.Height, coin.MatureAt = target.Boundary(), target.Boundary()+1
			if coin.MatureAt == 0 {
				return nil, nil, indexapi.ErrChanged
			}
		}
		if dest == accounteth.Chain {
			result.ETHAt = target.Boundary()
		} else {
			result.BTCAt = target.Boundary()
		}
	}
	facts := make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset)
	call := xwire.MarketCall(tx.TxOut)
	switch r.MarketState {
	case "marketOpen", "marketPartial", "marketFilled", "marketReturn", "marketCancel", "marketDone", "marketFailed":
		if call == 0 {
			return nil, nil, indexapi.ErrChanged
		}
	case "":
		if call != 0 {
			return nil, nil, indexapi.ErrChanged
		}
	default:
		return nil, nil, indexapi.ErrChanged
	}
	for i, out := range tx.TxOut {
		if call != 0 && i >= call {
			result.Outputs = append(result.Outputs, txscript.NativeXAPPrevout{Output: out})
			continue
		}
		if r.Registration == nil && txscript.PlanSat(out) && txscript.PlanLocalPay(tx) ||
			out.SAssets != nil && (r.Registration != nil || txscript.PlanLocalM(tx) || c.semi.LocalF(tx) || txscript.NativeSemiD3(tx)) {
			row := txscript.NativeXAPPrevout{Output: out}
			if out.IsFAnchor() {
				if r.Registration == nil || i != 0 || result.basket == nil {
					return nil, nil, indexapi.ErrChanged
				}
				row.Full, row.ExpandedF, err = result.basket.RegisteredF(envelope.OutPoint{Hash: envelope.TxID(tx.TxHash())}, r.Registration.Index, c.semi.Slot(), result.budget)
				if err != nil {
					return nil, nil, err
				}
			} else if out.SAssets != nil && out.SAssets.Mode == wire.PrivacyModeFull {
				if result.fields == nil {
					result.fields = make([]txcore.DevNativeFToFRecoveryFields, len(tx.TxOut))
				}
				result.fields[i], row.Full, err = c.semi.FullReceipt(tx, uint32(i))
				if err != nil {
					return nil, nil, err
				}
			}
			if result.credit != nil {
				row.Credit = result.credit.Input()
			}
			if result.basket != nil || result.credit != nil {
				row.MChain, row.MIndex = r.Registration.SourceChain, r.Registration.Index
			}
			result.Outputs = append(result.Outputs, row)
			continue
		}
		if (out.Value != 0 && !(call > 0 && i == 0)) || out.SAssets != nil || len(out.Assets) == 0 {
			return nil, nil, indexapi.ErrChanged
		}
		row := txscript.NativeXAPPrevout{Output: out, Assets: make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset)}
		for _, a := range out.Assets {
			fact, ok := facts[a.Name]
			if !ok {
				fact, err = c.nativeDeployment(ctx, s, v.heads, a.Name.Ticker)
				if err != nil {
					return nil, nil, err
				}
				facts[a.Name] = fact
			}
			if int(fact.Precision) != a.Amount.Precision {
				return nil, nil, indexapi.ErrChanged
			}
			row.Assets[a.Name] = fact
		}
		result.Outputs = append(result.Outputs, row)
	}
	return result, tx, nil
}

// Read both local T predecessors and ordinary sat funding from the
// pinned archive. A plain proof can only supply P2TR sat outputs.
func (c *IndexClient) nativeParent(ctx context.Context, v nativeTView, id string) (*NativeTStatus, error) {
	p, err := c.nativeTPage(ctx, v, id, false)
	if err != nil {
		return nil, err
	}
	r := p.Native
	if !r.Plain {
		parent, _, err := c.nativeTOriginal(ctx, v, id, r)
		return parent, err
	}
	var tx wire.MsgTx
	rd := bytes.NewReader(r.Original)
	if r.Registration != nil || tx.Deserialize(rd) != nil || rd.Len() != 0 || tx.IsNativeXAP() || tx.HasSUTXOOutputs() ||
		len(tx.TxOut) != len(r.Spent) || nativeMember(v, id, r, &tx) != nil {
		return nil, indexapi.ErrChanged
	}
	if contract.MarketResult(&tx) {
		return c.marketResult(ctx, v, id, r)
	}
	parent := &NativeTStatus{NativeTRecord: *r, Heads: v.heads, Outputs: make([]txscript.NativeXAPPrevout, len(tx.TxOut))}
	for i, out := range tx.TxOut {
		if txscript.PlanSat(out) {
			parent.Outputs[i].Output = out
		}
	}
	return parent, nil
}

func (v nativeTView) fixedGas() txscript.NativeXAPRegisteredAsset {
	return txscript.NativeXAPRegisteredAsset{Precision: v.status.Rules.GasPrecision, Deployment: txscript.NativeXAPDeployment{Chain: [2]byte{envelope.Bitcoin, envelope.PlanNetwork}, HostTxID: v.status.Rules.GasTxID}}
}

// A confirmed payment has consumed its inputs. A proposed payment needs
// those same inputs still unspent, at the exact current parent.
func (c *IndexClient) nativeInputs(ctx context.Context, v nativeTView, tx *wire.MsgTx, height uint64) (map[wire.OutPoint]txscript.NativeXAPPrevout, error) {
	return c.nativePrevouts(ctx, v, tx.TxIn, height, txscript.PlanLocalPay(tx))
}

func (c *IndexClient) nativePrevouts(ctx context.Context, v nativeTView, inputs []*wire.TxIn, height uint64, allowSats bool) (map[wire.OutPoint]txscript.NativeXAPPrevout, error) {
	if height < v.status.Rules.NativeStart {
		return nil, indexapi.ErrNotReady
	}
	confirmed := height <= v.heads.Native.Height
	previous := make(map[wire.OutPoint]txscript.NativeXAPPrevout)
	parents := make(map[string]*NativeTStatus)
	for _, in := range inputs {
		if in == nil {
			return nil, indexapi.ErrRequest
		}
		id := in.PreviousOutPoint
		if _, ok := previous[id]; ok {
			return nil, indexapi.ErrRequest
		}
		hash := id.Hash.String()
		parent := parents[hash]
		if parent == nil {
			verified, err := c.nativeParent(ctx, v, hash)
			if err != nil {
				return nil, err
			}
			parent = verified
			parents[hash] = parent
		}
		if id.Index == 0 && (len(parent.Burned) > 0 || parent.PrivateBurn) || parent.exported(id.Index) || uint64(id.Index) >= uint64(len(parent.Outputs)) || parent.Spent[id.Index] != confirmed {
			return nil, indexapi.ErrChanged
		}
		out := parent.Outputs[id.Index].Output
		if out == nil || xwire.TemplateFunding(out) || txscript.IsUnspendable(out.PkScript) || txscript.PlanSat(out) && !allowSats {
			return nil, indexapi.ErrChanged
		}
		if parent.Block.Height >= height || parent.Registration != nil && parent.Block.Height+1 >= height ||
			parent.Slot == 0 && height-parent.Block.Height < uint64(chaincfg.XAPParams().CoinbaseMaturity) {
			if confirmed {
				return nil, indexapi.ErrChanged
			}
			return nil, indexapi.ErrNotReady
		}
		previous[id] = parent.Outputs[id.Index]
	}

	return previous, nil
}

func (c *IndexClient) verifyNativeT(ctx context.Context, v nativeTView, tx *wire.MsgTx, raw []byte, height uint64, result *NativeTStatus) (*big.Int, int64, map[wire.OutPoint]txscript.NativeXAPPrevout, error) {
	previous, err := c.nativeInputs(ctx, v, tx, height)
	if err != nil {
		return nil, 0, nil, err
	}
	if txscript.PlanLocalM(tx) || txscript.NativeSemiD3(tx) || txscript.PlanLocalF(tx) {
		fee, sats, err := c.verifyNativeM(ctx, v, tx, raw, height, previous, result)
		if err != nil {
			return nil, 0, nil, err
		}
		if xwire.MarketCall(tx.TxOut) != 0 {
			if err = checkMarketBase(tx, previous, sats, fee, height, v.fixedGas().Precision); err != nil {
				return nil, 0, nil, err
			}
		}
		return fee, sats, previous, nil
	}
	if err := txscript.CheckNativeXAPTransparentKeyPathSignatures(raw, v.native, wire.TxVersion, tx.TxHash(), tx.WitnessHash(), previous, wire.MaxBlockPayload); err != nil {
		return nil, 0, nil, err
	}
	fixed := v.fixedGas()
	if _, ok := txscript.NativeXAPWithdrawSource(tx); ok {
		fee, err := c.checkPlanWithdraw(ctx, v, tx, height, previous, &fixed)
		if err != nil {
			return nil, 0, nil, err
		}
		return fee, 0, previous, nil
	}
	sats, gas, err := txscript.CheckNativeXAPTransparentTransferBalance(tx, previous, &fixed, height)
	exit := txscript.NativeTransparentD3(tx)
	if err != nil || exit && (sats != 0 || gas.Sign() != 0) || !exit && sats == 0 && gas.Sign() <= 0 {
		return nil, 0, nil, indexapi.ErrChanged
	}
	if xwire.MarketCall(tx.TxOut) != 0 {
		if err = checkMarketBase(tx, previous, sats, gas, height, fixed.Precision); err != nil {
			return nil, 0, nil, err
		}
	}
	return gas, sats, previous, nil
}

// NativeTTransaction reports accepted native transactions, including public change on a local M spend.
// Absence in this view does not establish that submission failed.
func (c *IndexClient) NativeTTransaction(ctx context.Context, id string) (*NativeTStatus, error) {
	if !chainindex.ValidHash(id) {
		return nil, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return nil, err
	}
	return c.nativeTTransaction(ctx, v, id)
}

func (c *IndexClient) nativeTTransaction(ctx context.Context, v nativeTView, id string) (*NativeTStatus, error) {
	page, err := c.nativeTPage(ctx, v, id, false)
	if err != nil {
		return nil, err
	}
	return c.confirmedNativeT(ctx, v, id, page.Native)
}

func (c *IndexClient) confirmedNativeT(ctx context.Context, v nativeTView, id string, record *indexapi.NativeTRecord) (*NativeTStatus, error) {
	if record != nil && record.Plain {
		return c.marketResult(ctx, v, id, record)
	}
	r, tx, err := c.nativeTOriginal(ctx, v, id, record)
	if err != nil {
		return nil, err
	}
	if r.Registration == nil {
		r.GasFee, r.SatFee, r.Inputs, err = c.verifyNativeT(ctx, v, tx, r.Original, r.Block.Height, r)
		if err != nil {
			return nil, err
		}
		if want := r.departure; want != nil && !want.ValidTier(true) && r.BTCAt != 0 && r.BTCAt <= v.heads.Bitcoin.Height {
			coin, _, err := c.btcArrivalCoin(ctx, v, *want)
			if err != nil {
				return nil, err
			}
			r.InvalidTarget = coin == nil
		}
	}
	return r, nil
}

// ProposedFee is only the difference in a pending original. Only Confirmed
// can report a fee paid and verified outputs from a canonical block.
type NativeTProgress struct {
	Heads         accounteth.Heads
	State         string
	Pending       []byte
	ProposedFee   *big.Int
	ProposedSats  int64
	Confirmed     *NativeTStatus
	Confirmations uint64
	// CReceipt exists only when the target ledger has applied this D3.
	CReceipt *indexapi.PlanReceipt
}

// TrackNativeT looks up a local payment by TxID without submitting it.
// Unknown means absent from both the accepted prefix and this local pool.
func (c *IndexClient) TrackNativeT(ctx context.Context, id string) (NativeTProgress, error) {
	var z NativeTProgress
	if !chainindex.ValidHash(id) {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	p, err := c.nativeTPage(ctx, v, id, true)
	if err != nil {
		return z, err
	}
	out := NativeTProgress{Heads: v.heads}
	if p.Native != nil {
		if a := p.Native.Registration; a != nil && (a.ETHAt != 0 || a.BTCAt != 0) {
			return z, indexapi.ErrUnsupported
		}
		r, err := c.confirmedNativeT(ctx, v, id, p.Native)
		if err != nil {
			return z, err
		}
		if e := r.cEffect; e != nil {
			receipt := indexapi.PlanReceipt{Native: r.Block, Slot: r.Slot, TxID: id, BTCAt: r.BTCAt, ETHAt: r.ETHAt}
			due := r.BTCAt != 0 && r.BTCAt <= v.heads.Bitcoin.Height || r.ETHAt != 0 && r.ETHAt <= v.heads.Ethereum.Height
			if err := c.checkCCredit(ctx, v, e, receipt, due); err != nil {
				return z, err
			}
			if due {
				out.CReceipt = &receipt
			}
		}
		out.State, out.Confirmed = "mined", r
		out.Confirmations = v.heads.Native.Height - r.Block.Height + 1
		return out, nil
	}
	raw := p.NativePool.Original
	if len(raw) == 0 {
		out.State = "unknown"
		return out, nil
	}
	tx, frame, err := parseNativePayment(raw, v.native)
	if err != nil || frame.TxID().String() != id {
		return z, indexapi.ErrChanged
	}
	fee, sats, _, err := c.verifyNativeT(ctx, v, tx, raw, v.heads.Native.Height+1, nil)
	if err != nil {
		return z, err
	}
	out.State, out.Pending, out.ProposedFee, out.ProposedSats = "pending", raw, fee, sats
	return out, nil
}

func parseNativePayment(raw []byte, native wire.NativeXAPContext) (*wire.MsgTx, *wire.NativeXAPFrame, error) {
	tx, frame, err := wire.ParseNativeXAPSpendFull(raw, native, wire.TxVersion, indexapi.MaxSignedTransactionBytes)
	if err != nil || badPlanExit(tx) {
		return nil, nil, indexapi.ErrRequest
	}
	if !txscript.PlanTOutputs(tx) && !txscript.PlanLocalM(tx) && !txscript.NativeSemiD3(tx) && !txscript.PlanLocalF(tx) {
		return nil, nil, indexapi.ErrRequest
	}
	return tx, frame, nil
}

// BroadcastNativeT rechecks a signed native T original and relays it once.
// Retain the local TxID and call TrackNativeT even on an unknown reply.
func (c *IndexClient) BroadcastNativeT(ctx context.Context, signed *wire.NativeXAPFrame) (indexapi.BroadcastResponse, error) {
	var z indexapi.BroadcastResponse
	if signed == nil {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	raw := signed.FullBytes()
	tx, frame, err := parseNativePayment(raw, v.native)
	if err != nil || !txscript.PlanTOutputs(tx) || frame.TxID() != signed.TxID() || frame.WitnessID() != signed.WitnessID() {
		return z, indexapi.ErrRequest
	}
	if _, _, _, err := c.verifyNativeT(ctx, v, tx, raw, v.heads.Native.Height+1, nil); err != nil {
		return z, err
	}
	return c.submitNative(ctx, v, raw, frame.TxID().String())
}

func (c *IndexClient) submitNative(ctx context.Context, v nativeTView, raw []byte, id string) (indexapi.BroadcastResponse, error) {
	chain, err := envelope.ChainTag(envelope.SatoshiNet, envelope.PlanNetwork)
	if err != nil {
		return indexapi.BroadcastResponse{}, err
	}
	host := indexapi.HostQuery{Instance: v.status.Instance, Chain: chain, Genesis: chaincfg.XAPParams().GenesisHash.String()}
	return c.broadcastBytes(ctx, host, raw, id)
}

func badPlanExit(tx *wire.MsgTx) bool {
	if !txscript.NativeTransparentD3(tx) {
		return false
	}
	_, _, ok := txscript.PlanRecipient(tx)
	return !ok
}

// Verify progress strictly before this payment. A confirmed payout uses
// the committed tip in its own block, never the current external head.
func (c *IndexClient) checkPlanWithdraw(ctx context.Context, v nativeTView, tx *wire.MsgTx, height uint64, prev map[wire.OutPoint]txscript.NativeXAPPrevout, gas *txscript.NativeXAPRegisteredAsset) (*big.Int, error) {
	_, data, _ := tx.NativeXAPFields()
	w, err := xwire.ParseWithdraw(data)
	if err != nil || w.Chain != v.status.Chain && w.Chain != accounteth.Chain || height <= 1 {
		return nil, indexapi.ErrRequest
	}
	parent, err := v.history.FrameAt(height - 1)
	if err != nil {
		return nil, err
	}
	cut := indexapi.ExternalCut{Chain: w.Chain, Native: parent.Point, Block: indexapi.TransactionBlock{Height: w.Height, Hash: indexapi.Hex(w.Hash)}}
	q := indexapi.PlanViewRequest{HostQuery: v.status.HostQuery, Head: v.status.Head, ReplayEpoch: v.heads.ReplayEpoch}
	f, err := c.externalPosition(ctx, v.status, q, cut, &v.heads)
	if err != nil {
		return nil, err
	}
	claim, err := f.Claim(w.Chain)
	if err != nil {
		return nil, err
	}
	owner, err := indexapi.ParseID(claim.Owner)
	if err != nil {
		return nil, err
	}
	payout, err := claim.Payout()
	if err != nil {
		return nil, err
	}
	if height <= v.heads.Native.Height {
		frame, err := v.history.FrameAt(height)
		if err != nil {
			return nil, err
		}
		cut.Native = frame.Point
		final, err := c.externalPosition(ctx, v.status, q, cut, &v.heads)
		if err != nil {
			return nil, err
		}
		if !final.Mature || final.PoolOwner != f.PoolOwner || final.PaidThrough == nil || *final.PaidThrough != cut.Block || final.Withdrawn.Cmp(f.Collected) != 0 {
			return nil, indexapi.ErrChanged
		}
	} else {
		tip := v.heads.Bitcoin.Height
		if w.Chain == accounteth.Chain {
			tip = v.heads.Ethereum.Height
		}
		d, err := chainview.Depth(byte(w.Chain >> 8))
		if err != nil || tip < d || w.Height > tip-d {
			return nil, indexapi.ErrNotReady
		}
	}
	if f.PaidThrough != nil {
		cut.Block = *f.PaidThrough
		paid, err := c.externalPosition(ctx, v.status, q, cut, &v.heads)
		if err != nil {
			return nil, err
		}
		if paid.Collected.Cmp(f.Withdrawn) != 0 {
			return nil, indexapi.ErrChanged
		}
	}
	sats, fee, err := txscript.CheckNativeXAPWithdraw(tx, prev, gas, height, owner, payout)
	if err != nil || sats != 0 || fee.Sign() <= 0 {
		return nil, indexapi.ErrChanged
	}
	return fee, nil
}

const planSingleExit = true
const singlePrivateMode = true
