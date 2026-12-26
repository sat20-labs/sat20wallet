//go:build xap_plan_chain && xap_account_regtest

package xap

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"sync/atomic"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

type paymentOriginals struct {
	heads accounteth.Heads
	rows  map[string]*indexapi.BTCHostRecord
}

type nativePlanProfile struct {
	catalog   string
	balances  *atomic.Pointer[paymentPages]
	pages     *paymentPages
	originals *paymentOriginals
	semi      *txscript.PlanM
	holds     *basketLocks
}

func newPlanProfile() nativePlanProfile {
	return nativePlanProfile{balances: new(atomic.Pointer[paymentPages]), holds: &basketLocks{byPoint: make(map[basketKey]*basketHold)}}
}

// WithNativeM returns a client bound to locally loaded verification keys.
// The Indexer cannot select these keys or substitute another deployment.
func (c *IndexClient) WithNativeM(p *txscript.PlanM) (*IndexClient, error) {
	if c == nil || p == nil || len(p.Verifiers().Pins()) == 0 {
		return nil, indexapi.ErrRequest
	}
	copy := *c
	profile := *p
	copy.semi = &profile
	return &copy, nil
}

func (c *IndexClient) verifyNativeM(ctx context.Context, v nativeTView, tx *wire.MsgTx, raw []byte, height uint64,
	prev map[wire.OutPoint]txscript.NativeXAPPrevout, result *NativeTStatus) (*big.Int, int64, error) {
	if c.semi == nil {
		return nil, 0, indexapi.ErrUnsupported
	}
	facts := make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset)
	for _, row := range prev {
		for n, f := range row.Assets {
			if old, ok := facts[n]; ok && old != f {
				return nil, 0, indexapi.ErrChanged
			}
			facts[n] = f
		}
	}
	for _, out := range tx.TxOut {
		for _, a := range out.Assets {
			if _, ok := facts[a.Name]; ok {
				continue
			}
			f, err := c.nativeDeployment(ctx, v.status, v.heads, a.Name.Ticker)
			if err != nil {
				return nil, 0, err
			}
			facts[a.Name] = f
		}
	}
	if txscript.NativeCD3(tx) {
		rules := v.status.Rules
		if !rules.NativeM || rules.CKey == "" || rules.UseC(c.semi.CVerifier()) != nil {
			return nil, 0, indexapi.ErrUnsupported
		}
		name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: tx.TxOut[0].SAssets.NativeTicker()}
		f, err := c.nativeDeployment(ctx, v.status, v.heads, name.Ticker)
		if err != nil {
			return nil, 0, err
		}
		if old, found := facts[name]; found && old != f {
			return nil, 0, indexapi.ErrChanged
		}
		facts[name] = f
	}
	projection, err := c.semi.View(height, facts)
	if err != nil {
		return nil, 0, err
	}
	joint := txscript.JointPayment(tx, prev)
	if result != nil && (joint || tx.IsJointFullExit() || txscript.JointCredit(tx, prev)) {
		_, frame, err := parseNativePayment(raw, v.native)
		if err != nil {
			return nil, 0, err
		}
		b := c.semi.Verifiers().Budget()
		t, err := txcore.JointExitBody(projection.Context, frame.BaseBytes(), c.semi.Slots(), b.Bytes)
		if err != nil {
			return nil, 0, err
		}
		result.joint = &t
		result.semi = t.JointReturn(b)
	}
	if txscript.NativeCD3(tx) {
		source, effect, err := c.semi.CheckCExit(projection, tx, raw, prev)
		if err != nil {
			return nil, 0, err
		}
		if result != nil {
			result.outC, result.cEffect = source, effect
			result.full = source.FReturn
		}
		return new(big.Int), 0, nil
	}
	if joint || txscript.PlanLocalF(tx) {
		fee, sats, verified, e := c.semi.CheckFullPaid(projection, tx, raw, prev)
		if e != nil {
			return nil, 0, e
		}
		if result != nil {
			result.full = verified
			if joint || tx.IsJointFullExit() {
				return fee, sats, nil
			}
			if tx.IsNativeFullMerge() || tx.IsNativeFAllocation() {
				for _, out := range tx.TxOut {
					if out.SAssets == nil || out.SAssets.Mode != wire.PrivacyModeSemi {
						continue
					}
					_, frame, e := parseNativePayment(raw, v.native)
					if e != nil {
						return nil, 0, e
					}
					result.semi, e = txcore.NativeMergeReceipt(projection, frame.BaseBytes(), c.semi.Slots(), c.semi.Verifiers().Budget())
					if e != nil {
						return nil, 0, e
					}
					break
				}
			} else if kind := txscript.NativeFConversionKind(tx); tx.IsNativeXAPFConversion() && (txscript.NativeFToMExit(tx) || kind == txcore.SatoshiNetLocalFToM || kind == txcore.SatoshiNetLocalFTToMT || kind == txcore.NativeFToC || kind == txcore.NativeFPayM || kind == txcore.NativeFPayC) {
				_, frame, e := parseNativePayment(raw, v.native)
				if e != nil {
					return nil, 0, e
				}
				result.semi, e = txcore.NativeFToMReceipt(projection, frame.BaseBytes(), c.semi.Slots(), c.semi.Verifiers().Budget())
				if e != nil {
					return nil, 0, e
				}
			}
		}
		return fee, sats, nil
	}
	proof, fee, sats, err := c.semi.Check(projection, tx, raw, prev)
	if err != nil {
		return nil, 0, err
	}
	if result != nil {
		result.semi = proof
	}
	return fee, sats, nil
}

type NativeMInvoice struct {
	Address   string
	View      [32]byte
	Signature []byte
}

func (invoice NativeMInvoice) setCRecipient(row *account.CTransfer) error {
	lock, err := nativeLock(invoice.Address, 1)
	if err != nil {
		return err
	}
	row.Destination, row.To = account.PlanNativeChain, hex.EncodeToString(lock)
	row.ToC, row.Recipient, row.Invoice = !row.MOutput, invoice.View, bytes.Clone(invoice.Signature)
	return nil
}

func (c *IndexClient) NativeCDeposits(ctx context.Context, address string, after *BTCDepositCursor, limit int) (BTCDepositPage, error) {
	lock, err := nativeLock(address, limit)
	if err != nil {
		return BTCDepositPage{}, err
	}
	return c.btcDeposits(ctx, indexapi.BTCDepositQuery{Chain: account.PlanNativeChain, Owner: hex.EncodeToString(lock), Confidential: true, Limit: limit}, after)
}

func (c *IndexClient) NativeCFromETH(ctx context.Context, address string, after *ETHDepositCursor, limit int) (ETHDepositPage, error) {
	lock, err := nativeLock(address, limit)
	if err != nil {
		return ETHDepositPage{}, err
	}
	return c.ethDeposits(ctx, account.PlanNativeChain, lock, txcore.TierAmountHidden, after, limit)
}

// Discover signed sources before or after registration using the native lock.
func (c *IndexClient) NativeMDeposits(ctx context.Context, address string, after *BTCDepositCursor, limit int) (BTCDepositPage, error) {
	lock, err := nativeLock(address, limit)
	if err != nil {
		return BTCDepositPage{}, err
	}
	return c.btcDeposits(ctx, indexapi.BTCDepositQuery{Chain: account.PlanNativeChain, Owner: hex.EncodeToString(lock), Private: true, Limit: limit}, after)
}

func (c *IndexClient) NativeMFromETH(ctx context.Context, address string, after *ETHDepositCursor, limit int) (ETHDepositPage, error) {
	lock, err := nativeLock(address, limit)
	if err != nil {
		return ETHDepositPage{}, err
	}
	return c.ethDeposits(ctx, account.PlanNativeChain, lock, txcore.TierAssetHidden, after, limit)
}

func nativeMKeys(w *HostWallet, v nativeTView) (*PersonalKeys, error) {
	if w == nil || nilWallet(w.backend) || w.backend.GetWalletId() != w.id || w.backend.GetSubAccount() != w.id.SubAccountId {
		return nil, indexapi.ErrRequest
	}
	source, ok := w.backend.(common.XAPKeySource)
	if !ok {
		return nil, indexapi.ErrUnsupported
	}
	return DerivePersonalKeys(source, w.id.SubAccountId, v.native.Universe)
}

func nativeMContext(v nativeTView) envelope.Context {
	return envelope.Context{Universe: v.native.Universe, Chain: uint32(v.native.ExecChain[0])<<8 | uint32(v.native.ExecChain[1])}
}

// A native invoice signs the actual P2TR lock and viewing key under
// the SatoshiNet domain. The invoice is never put into the UTXO.
func (c *IndexClient) NativeMInvoice(ctx context.Context, w *HostWallet) (NativeMInvoice, error) {
	var z NativeMInvoice
	if c.semi == nil {
		return z, indexapi.ErrUnsupported
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	if v.heads.Native.Height+1 < v.status.Rules.NativeStart {
		return z, indexapi.ErrNotReady
	}
	keys, err := nativeMKeys(w, v)
	if err != nil {
		return z, err
	}
	defer keys.Clear()
	lock, err := nativeLock(w.Address(), 1)
	if err != nil {
		return z, err
	}
	recipient, err := keys.Recipient()
	if err != nil {
		return z, err
	}
	x := nativeMContext(v)
	sig, err := w.SignHostMessage(accountbtc.ViewMessage(x, lock, recipient.ViewPublicKey))
	if err != nil {
		return z, err
	}
	auth := append(w.PublicKey(), sig...)
	if err := accountbtc.CheckInvoice(x, lock, recipient.ViewPublicKey, auth); err != nil {
		return z, err
	}
	return NativeMInvoice{w.Address(), recipient.ViewPublicKey, auth}, nil
}

type nativeBook struct {
	txcore.View
	registry []account.Asset
}

func (r *NativeTStatus) checkItem(v txcore.View, row txcore.SemiOpening) error {
	if r.Registration != nil && len(r.Outputs) == 1 {
		out := r.Outputs[0].Output
		if r.credit != nil {
			return r.credit.Check(row)
		}
		if r.basket != nil {
			return r.basket.Body.CheckNativeBasket(v, r.Registration.Index, out, row)
		}
		return txcore.CheckNativeArrival(v, out.PkScript, out.SAssets, row)
	}
	if r.isFPaymentReturn(row.Index) {
		return txcore.CheckFReturn(v, r.Outputs[1].Output, row)
	}
	if r.isCExitReturn(row.Index) {
		return r.outC.CheckCExitReturn(v, row)
	}
	if r.semi == nil {
		return indexapi.ErrChanged
	}
	return r.semi.CheckNativeItem(v, row)
}

// Fetch the same public registry and deployment originals for every
// wallet. A hidden name must never select a network lookup.
func (c *IndexClient) nativeMBook(ctx context.Context, v nativeTView) (nativeBook, error) {
	var z nativeBook
	assets, err := c.publicMRegistry(ctx, v.status, v.heads)
	if err != nil {
		return z, err
	}
	return c.nativeAssetBook(v, assets)
}

func (c *IndexClient) nativeAssetBook(v nativeTView, assets []account.Asset) (nativeBook, error) {
	var z nativeBook
	if c.semi == nil {
		return z, indexapi.ErrUnsupported
	}
	facts := make(map[wire.AssetName]txscript.NativeXAPRegisteredAsset, len(assets))
	for _, a := range assets {
		name := wire.AssetName{Protocol: "xap", Type: "f", Ticker: a.Terms.Ticker}
		facts[name] = txscript.NativeXAPRegisteredAsset{Precision: a.Terms.Precision, Deployment: txscript.NativeXAPDeployment{
			Chain: [2]byte{envelope.Bitcoin, envelope.PlanNetwork}, HostTxID: a.TxID}}
	}
	if facts[wire.AssetName{Protocol: "xap", Type: "f", Ticker: "gas"}] != c.semi.Gas() {
		return z, indexapi.ErrChanged
	}
	view, err := c.semi.View(v.heads.Native.Height+1, facts)
	if err != nil {
		return z, err
	}
	return nativeBook{view, assets}, nil
}

func (r *NativeTStatus) sourceOrdinal(n uint32) uint32 {
	if r.basket != nil || r.credit != nil {
		return r.Registration.Index
	}
	return n
}

// Reopen the original group only after authenticating both the source
// debit and the exact R:0. No view material is part of the lookup.
func (r *NativeTStatus) openArrival(book nativeBook, keys *PersonalKeys, incoming bool, changeView ...[32]byte) (txcore.SemiOpening, error) {
	key := keys.ViewSecret
	if !incoming {
		key = keys.SenderRecovery
	}
	if r.credit != nil {
		if r.basket != nil {
			return r.basket.OpenNativeCredit(r.Registration.Index, r.budget, key, incoming, changeView...)
		}
		return r.credit.Open(r.cv, key, incoming)
	}
	if r.basket == nil {
		return openAccountArrival(book, r, keys, incoming)
	}
	var z txcore.SemiOpening
	n := r.Registration.Index
	row, err := r.basket.Body.OpenNativeBasket(book.View, n, r.budget, key, incoming, changeView...)
	if err != nil {
		return z, err
	}
	if err := r.checkItem(book.View, row); err != nil {
		return z, err
	}
	return row, nil
}

func (r *NativeTStatus) isFPaymentReturn(n uint32) bool {
	return n == 1 && (len(r.Outputs) == 2 || len(r.Outputs) == 3) && r.Outputs[0].Full != nil && r.Outputs[1].Output != nil && r.Outputs[1].Output.SAssets.IsSemiReturn()
}

func (r *NativeTStatus) isCExitReturn(n uint32) bool {
	return n == 1 && r.outC != nil && r.outC.Receipt.Semi != nil && len(r.Outputs) == 2 &&
		r.Outputs[n].Output != nil && r.Outputs[n].Output.SAssets.IsSemiReturn()
}

// Only open a group after authenticating its inclusion, exact predecessors,
// signature and proof. Use the local registry for all recovered names.
func openNativeM(book nativeBook, r *NativeTStatus, num uint32, keys *PersonalKeys) (txcore.SemiOpening, error) {
	var z txcore.SemiOpening
	if r.market != nil {
		return r.marketOpening(num, keys)
	}
	if r.isFPaymentReturn(num) {
		book.Height = r.Block.Height
		return txcore.OpenFReturn(book.View, r.Outputs[0].Output, r.Outputs[1].Output, keys.ViewSecret, indexapi.MaxSignedTransactionBytes)
	}
	if r.isCExitReturn(num) {
		book.Height = r.Block.Height
		row, err := r.outC.Statement.OpenBasketM(book.View, r.outC.Receipt, keys.ViewSecret)
		if err != nil {
			return z, err
		}
		if err = r.outC.CheckCExitReturn(book.View, row); err != nil {
			return z, err
		}
		return row, nil
	}
	if r.semi == nil && r.Registration == nil || uint64(num) >= uint64(len(r.Outputs)) || r.Outputs[num].Output.SAssets == nil {
		return z, indexapi.ErrChanged
	}
	if r.Registration != nil {
		return r.openArrival(book, keys, true)
	}
	group := uint32(0)
	for _, row := range r.Outputs[:num] {
		if row.Output.SAssets != nil {
			group++
		}
	}
	book.Height = r.Block.Height
	rows, err := r.semi.OpenNativeSemiGroup(book.View, group, keys.ViewSecret)
	if err != nil {
		return z, err
	}
	if len(rows) != 1 || rows[0].Index != num || len(rows[0].Assets) == 0 {
		return z, indexapi.ErrChanged
	}
	if ticker := r.Outputs[num].Output.SAssets.NativeTicker(); ticker != "" && (len(rows[0].Assets) != 1 || rows[0].Assets[0].Name.Ticker != ticker) {
		return z, indexapi.ErrChanged
	}
	return rows[0], nil
}

// Never return view keys, blinding seeds or spend capabilities.
type NativeMCoin struct {
	OutPoint wire.OutPoint
	Height   uint64
	Assets   []txcore.SemiEntry `json:"-"`
}
type NativeMState struct {
	Heads           accounteth.Heads
	Coins           []NativeMCoin       `json:"-"`
	Burned          map[string]*big.Int `json:"-"`
	Received, Spent int
}

// RestoreNativeM follows actual script receipts and subsequent spends in
// order, then reconciles the result with the independent live UTXO query.
func (c *IndexClient) RestoreNativeM(ctx context.Context, w *HostWallet) (NativeMState, error) {
	return c.restoreNativePrivate(ctx, w, false)
}

// RestoreNativeC reconciles C receipts against unspent native outpoints.
// A mixed C/M transaction is included only for its matching rows.
func (c *IndexClient) RestoreNativeC(ctx context.Context, w *HostWallet) (NativeMState, error) {
	return c.restoreNativePrivate(ctx, w, true)
}

func (c *IndexClient) restoreNativePrivate(ctx context.Context, w *HostWallet, named bool) (NativeMState, error) {
	var z NativeMState
	if c.semi == nil {
		return z, indexapi.ErrUnsupported
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	keys, err := nativeMKeys(w, v)
	if err != nil {
		return z, err
	}
	defer keys.Clear()
	return c.viewNativePrivate(ctx, v, w.Address(), keys, named)
}

// ViewNativeM needs only the payment address, local universe and viewing
// capability. It cannot sign, and releases no opening or viewing key.
func (c *IndexClient) ViewNativeM(ctx context.Context, address string, keys *PersonalKeys) (NativeMState, error) {
	return c.readNativePrivate(ctx, address, keys, false)
}

func (c *IndexClient) ViewNativeC(ctx context.Context, address string, keys *PersonalKeys) (NativeMState, error) {
	return c.readNativePrivate(ctx, address, keys, true)
}

func (c *IndexClient) readNativePrivate(ctx context.Context, address string, keys *PersonalKeys, named bool) (NativeMState, error) {
	var z NativeMState
	if c.semi == nil {
		return z, indexapi.ErrUnsupported
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	if keys == nil || keys.ViewSecret == ([32]byte{}) {
		return z, indexapi.ErrRequest
	}
	if keys.Universe != v.native.Universe {
		return z, indexapi.ErrInstance
	}
	view := &PersonalKeys{Universe: keys.Universe, ViewSecret: keys.ViewSecret}
	defer view.Clear()
	return c.viewNativePrivate(ctx, v, address, view, named)
}

func (c *IndexClient) viewNativePrivate(ctx context.Context, v nativeTView, address string, keys *PersonalKeys, named bool) (NativeMState, error) {
	var z NativeMState
	lock, err := nativeLock(address, 1)
	if err != nil {
		return z, err
	}
	book, err := c.nativeMBook(ctx, v)
	if err != nil {
		return z, err
	}
	state := NativeMState{Heads: v.heads, Burned: make(map[string]*big.Int)}
	owned := make(map[wire.OutPoint]NativeMCoin)
	spent := make(map[wire.OutPoint]bool)
	f := indexapi.NativeFunds{Private: true, PublicTicker: named, History: true, Script: hex.EncodeToString(lock), Limit: indexapi.MaxItems}
	var height uint64
	var slot uint32
	total := -1
	for {
		page, err := c.nativeFundPage(ctx, v, f)
		if err != nil {
			return z, err
		}
		if total >= 0 && total != page.Total {
			return z, indexapi.ErrChanged
		}
		total = page.Total
		for _, id := range page.Transactions {
			if !chainindex.ValidHash(id) {
				return z, indexapi.ErrChanged
			}
			r, err := c.nativeTTransaction(ctx, v, id)
			if err != nil {
				return z, err
			}
			// nativeTTransaction already verified the complete spend. A mixed
			// payment may consume an owned C/M input and leave only T outputs.
			// Match its spent outpoints below even without a receipt to open.
			if r.Block.Height < height || r.Block.Height == height && r.Slot <= slot {
				return z, indexapi.ErrChanged
			}
			height, slot = r.Block.Height, r.Slot
			matched := false
			for op, p := range r.Inputs {
				if p.Output.SAssets == nil || p.Output.SAssets.IsNativeC() != named || !bytes.Equal(p.Output.PkScript, lock) {
					continue
				}
				if !spent[op] {
					return z, indexapi.ErrChanged
				}
				delete(owned, op)
				delete(spent, op)
				state.Spent++
				matched = true
			}
			hash, err := chainhash.NewHashFromStr(id)
			if err != nil {
				return z, err
			}
			for i, p := range r.Outputs {
				if p.Output.SAssets == nil || p.Output.SAssets.IsNativeC() != named || !bytes.Equal(p.Output.PkScript, lock) {
					continue
				}
				op := wire.OutPoint{Hash: *hash, Index: uint32(i)}
				opening, err := openNativeM(book, r, op.Index, keys)
				if err != nil {
					return z, err
				}
				clear(opening.Seed[:])
				if i == 0 && r.PrivateBurn {
					for _, a := range opening.Assets {
						name := a.Name.Ticker
						if state.Burned[name] == nil {
							state.Burned[name] = new(big.Int)
						}
						state.Burned[name].Add(state.Burned[name], a.Amount)
					}
					continue
				}
				owned[op] = NativeMCoin{op, height, opening.Assets}
				spent[op] = r.Spent[i]
				state.Received++
				matched = true
			}
			if !matched {
				return z, indexapi.ErrChanged
			}
		}
		f.Offset += len(page.Transactions)
		if f.Offset == total {
			break
		}
	}
	f.Offset, f.History = 0, false
	total = len(owned)
	for {
		page, err := c.nativeFundPage(ctx, v, f)
		if err != nil {
			return z, err
		}
		if page.Total != total {
			return z, indexapi.ErrChanged
		}
		for _, ref := range page.Coins {
			hash, err := chainhash.NewHashFromStr(ref.TxID)
			if err != nil || hash.String() != ref.TxID {
				return z, indexapi.ErrChanged
			}
			op := wire.OutPoint{Hash: *hash, Index: ref.Vout}
			coin, ok := owned[op]
			if !ok || spent[op] {
				return z, indexapi.ErrChanged
			}
			state.Coins = append(state.Coins, coin)
			delete(owned, op)
		}
		f.Offset += len(page.Coins)
		if f.Offset == total {
			break
		}
	}
	if len(owned) != 0 {
		return z, indexapi.ErrChanged
	}
	return state, ctx.Err()
}

func (c *IndexClient) BroadcastNativeM(ctx context.Context, signed *wire.NativeXAPSemiSpendFull) (indexapi.BroadcastResponse, error) {
	var z indexapi.BroadcastResponse
	if signed == nil || c.semi == nil {
		return z, indexapi.ErrRequest
	}
	v, err := c.nativeTView(ctx)
	if err != nil {
		return z, err
	}
	raw := signed.FullBytes()
	tx, frame, err := parseNativePayment(raw, v.native)
	if err != nil || !txscript.PlanLocalM(tx) && !txscript.NativeSemiD3(tx) && !txscript.NativeFullD3(tx) && !(tx.IsNativeXAPSemiSpend() && tx.IsNativeFAllocation()) || frame.TxID() != signed.TxID() || frame.WitnessID() != signed.WitnessID() {
		return z, indexapi.ErrRequest
	}
	if _, _, _, err := c.verifyNativeT(ctx, v, tx, raw, v.heads.Native.Height+1, nil); err != nil {
		return z, err
	}
	return c.submitNative(ctx, v, raw, frame.TxID().String())
}
