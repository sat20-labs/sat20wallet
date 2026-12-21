//go:build xap_plan_chain && xap_account_regtest && xapnative

package xap_test

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	eth "github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/xaplib/accountbtc"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func basketViewKeys(t *testing.T, r *planChainRun) *xap.PersonalKeys {
	t.Helper()
	k, err := xap.DerivePersonalKeys(r.f.root.(common.XAPKeySource), 0, r.x.Universe)
	planOK(t, err)
	defer k.Clear()
	return &xap.PersonalKeys{Universe: k.Universe, ViewSecret: k.ViewSecret, SenderRecovery: k.SenderRecovery}
}

// Exercise the SDK's selective disclosure on the same original used
// for balance recovery. A verifier has only the public chain view.
func checkBasketDisclosure(t *testing.T, c *xap.IndexClient, keys *xap.PersonalKeys, chain uint32, pt envelope.OutPoint, incoming bool, ticker string, amount *big.Int) *xap.BasketMDisclosure {
	t.Helper()
	ctx := t.Context()
	d, err := c.DiscloseBasketM(ctx, keys, chain, pt, incoming)
	planOK(t, err)
	if d == nil || d.Chain != chain || d.Point != pt || d.Ticker != ticker || d.Amount == nil || d.Amount.Cmp(amount) != 0 || d.DeployID == "" || d.Blind == ([32]byte{}) {
		t.Fatal("wrong M receipt or opening")
	}
	planOK(t, c.VerifyBasketMDisclosure(ctx, d))
	return d
}

// One SDK journey over the current BTC account endpoint. No history root,
// recursive credential or second M ledger is configured in this instance.
func TestAccountBasketBTC(t *testing.T) {
	m1 := txcore.SemiInputLayout{Tier: txcore.TierAssetHidden, Entries: 1}
	m2 := txcore.SemiInputLayout{Tier: txcore.TierAssetHidden, Entries: 2}
	t1 := txcore.SemiInputLayout{Tier: txcore.TierTransparent, Entries: 1}
	deposit := txcore.NativeTToMBasketLayout()
	deposit.Groups = [][]int{{2}, {1}}
	set := basketParameters(t, deposit, txcore.NativeTToMBasketLayout(),
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m2}, Transparent: []int{1}, Groups: [][]int{{1}, {2}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m2}, Groups: [][]int{{1}, {1}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m1, m1}, Transparent: []int{1}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m2}, Transparent: []int{2}, Groups: [][]int{{2}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m2}, Groups: [][]int{{1}, {2}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{m2}, Transparent: []int{1}, Groups: [][]int{{2}}},
		txcore.SemiLayout{Inputs: []txcore.SemiInputLayout{t1, m2}, Transparent: []int{2}})
	runBasketBTC(t, set, set)
}

func runBasketBTC(t *testing.T, set, verify *txcore.SemiVerifiers) {
	ctx := t.Context()
	t.Logf("BTC basket parameter digest %s", set.AccountKey())
	r := planBaskets(t, nil, 1, newPlanPOS(t), "", nil, verify, nil)
	f, net := r.f, &chaincfg.RegressionNetParams
	const ticker = "xapbirch"
	planLocalMint(t, r, acctTerms(ticker, 5))
	alice, importA, readerA := offlineAccountReader(t)
	bobAddress, importB, readerB := offlineAccountReader(t)
	a, err := importA().BTCMInvoice(r.x)
	planOK(t, err)
	b, err := importB().BTCMInvoice(r.x)
	planOK(t, err)
	script := acctScript(t, alice, net)
	assets := func(g, tree int64) []txcore.TieredPublicAsset {
		out := []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(g)}}
		if tree > 0 {
			out = append(out, txcore.TieredPublicAsset{Ticker: ticker, Amount: big.NewInt(tree)})
		}
		return out
	}
	payment := func(fund acctSpend, fee int64, out xap.BTCBasketRecipient) xap.BTCBasketRequest {
		return xap.BTCBasketRequest{Funding: []xap.BitcoinFeeInput{{PreviousTransaction: fund.prev, OutputIndex: fund.vout}},
			Budget: xap.BitcoinFeeBudget{FeeSat: acctHostFee, MaxFeeSat: acctHostFee}, GasFee: acctGas(fee), Outputs: []xap.BTCBasketRecipient{out}}
	}
	pay := func(w *xap.HostWallet, q xap.BTCBasketRequest, height int, fee int64) *xap.SignedBTCAccount {
		t.Helper()
		signed, err := r.c.SignBTCBasket(ctx, w, set, q)
		planOK(t, err)
		tx, err := indexapi.ReadBTCOriginal(signed.HostTxID(), signed.Bytes())
		planOK(t, err)
		raw, ok, err := accountbtc.Recognize(tx, acctMaxData)
		planOK(t, err)
		if !ok {
			t.Fatal("missing basket instruction")
		}
		decoded, err := txcore.ReadAccountBasket(raw, acctMaxData)
		planOK(t, err)
		e, err := envelope.Decode(raw, acctMaxData)
		planOK(t, err)
		offset := len(decoded.Body.Inputs) - len(q.Points)
		if offset < 0 || offset > 1 {
			t.Fatal("unexpected number of asset inputs")
		}
		for i, id := range q.Points {
			if decoded.Body.Inputs[i+offset].PreviousOutPoint != id {
				t.Fatal("lost full basket reference")
			}
		}
		event := sendAcct(t, f, r.c, signed, height)
		checkAcctFee(t, event, acctGas(fee), true)
		var routed []uint32
		for i, out := range q.Outputs {
			if out.ToETHM != nil {
				routed = append(routed, uint32(i))
			}
		}
		if event.Result.Private != nil || len(event.Result.Consumed) != len(q.Points) || !slices.Equal(routed, event.Result.ExportedM) || len(event.Result.Created)+len(routed) != len(decoded.Body.Recovery) {
			t.Fatal("account and output effects not separated")
		}
		added := tx.TxOut[len(tx.TxOut)-1].SerializeSize()
		t.Logf("BTC h=%d %s, T GAS fee %d, %d M inputs %d local M outputs %d foreign M outputs, host %d B XAP +%d B payload %d B proof %d B signed %d B", height, signed.HostTxID(), fee, len(q.Points), len(event.Result.Created), len(routed), tx.SerializeSize()-added, added, len(raw), len(e.Proofs), tx.SerializeSize())
		return signed
	}
	restore := func(w *xap.HostWallet, gas, birch int64, count int) xap.BasketWallet {
		t.Helper()
		start := time.Now()
		s, err := r.c.RestoreBTCBaskets(ctx, w, 1)
		elapsed := time.Since(start)
		planOK(t, err)
		// At 129 both wallets have one M income. At 132 both have
		// two, but only Alice has spent one. One opening per live row.
		t.Logf("BTC M import h=%d Alice=%t pages=%d live openings=%d elapsed=%s", s.Heads.Bitcoin.Height, w.Address() == alice, s.Pages, len(s.Outputs), elapsed)
		if len(s.Immature) != 0 || len(s.Outputs) != count || s.Pages != max(1, count) || count == 0 && len(s.Spendable) != 0 || gas > 0 && (s.Spendable["gas"] == nil || s.Spendable["gas"].Cmp(acctGas(gas)) != 0) ||
			birch == 0 && s.Spendable[ticker] != nil || birch > 0 && (s.Spendable[ticker] == nil || s.Spendable[ticker].Cmp(big.NewInt(birch)) != 0) {
			t.Fatal("wrong recovered live baskets")
		}
		return s
	}
	const depositFee = 10 + 2*wantMOutput
	const sendFee = wantMInput + 2*wantMOutput
	const partialFee = wantMInput + 5 + wantMOutput
	const mergeFee = 10 + wantMInput + 5
	const lockFee = 10 + wantMOutput
	const awayFee = wantMInput + 2*(5+wantCrossFee) + wantMOutput
	const firstM = wantMInput + 5 + 2*wantMOutput + 2*wantCrossFee
	const nextM = wantMInput + 2*wantMOutput + wantCrossFee
	const funding = 300 + lockFee + awayFee + mergeFee + lockFee + firstM + nextM + ethPairFee + 25
	const returned = funding - sendFee - partialFee - mergeFee - 10 + 80
	q := payment(r.spend, depositFee, xap.BTCBasketRecipient{ToM: &a, Assets: assets(100, 5)})
	q.Outputs = append(q.Outputs, xap.BTCBasketRecipient{ToM: &b, Assets: assets(1, 0)})
	q.Debit = assets(101, 5)
	first := pay(f.host, q, 129, depositFee)
	public, err := r.c.AccountTransfers(ctx, r.x.Chain, ticker, nil, 1)
	planOK(t, err)
	if public.Total != 0 || public.Next != nil || len(public.Rows) != 0 || public.Supply.Bitcoin.NetToM.Cmp(big.NewInt(5)) != 0 {
		t.Fatal("T to M was reported as a public transfer or its net deposit was lost")
	}
	bobFirst := restore(importB(), 1, 0, 1).Outputs[0].Point
	if bobFirst.Index != 1 || bobFirst.Hash.String() != first.HostTxID() {
		t.Fatal("second output lost its physical index")
	}
	original := restore(importA(), 100, 5, 1).Outputs[0].Point
	if original.Hash.String() != first.HostTxID() || original.Index != 0 {
		t.Fatal("wrong BTC physical binding")
	}
	// The M recipient must own separate transparent GAS and ordinary BTC.
	transfer := acctReq(acctChange(t, f, first), oneTransfer("gas", acctGas(funding).Int64(), acctGasPrec), []string{alice})
	gas, err := r.c.SignBTCAccount(ctx, f.host, net, r.x, transfer)
	planOK(t, err)
	checkAcctFee(t, sendAcct(t, f, r.c, gas, 130), acctGas(15), true)
	spend := acctFundRecipient(t, f, alice, script, 131, r.c)
	move := payment(spend, sendFee, xap.BTCBasketRecipient{ToM: &b, Assets: assets(30, 0)})
	move.Points = []wire.OutPoint{original}
	short := move
	short.GasFee = new(big.Int).Sub(acctGas(sendFee), big.NewInt(1))
	if bad, err := r.c.SignBTCBasket(ctx, importA(), set, short); bad != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("short GAS fee: %v", err)
	}
	duplicate := move
	duplicate.Points = []wire.OutPoint{original, original}
	if bad, err := r.c.SignBTCBasket(ctx, importA(), set, duplicate); bad != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("duplicate: %v", err)
	}
	split := pay(importA(), move, 132, sendFee)
	live := restore(importA(), 70, 5, 1)
	change := live.Outputs[0].Point
	if change.Index != 1 || change.Hash.String() != split.HostTxID() {
		t.Fatal("wrong M change vout")
	}
	// A separate import has only the incoming capability. The same
	// two unspent physical outputs must appear one per page.
	sentOnly := readerB(false)
	_, err = r.c.ViewBTCBaskets(ctx, bobAddress, sentOnly, 1)
	sentOnly.Clear()
	if !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("sender-only capability accepted for incoming M: %v", err)
	}
	view := readerB(true)
	defer view.Clear()
	checkView := func(gas int64, n int) {
		t.Helper()
		live := restore(importB(), gas, 0, n)
		watched, err := r.c.ViewBTCBaskets(ctx, bobAddress, view, 1)
		planOK(t, err)
		if !reflect.DeepEqual(live, watched) {
			t.Fatal("BTC incoming capability disagrees with full recovery")
		}
	}
	checkView(31, 2)
	pointB := envelope.OutPoint{Hash: change.Hash, Index: 0}
	sender := readerA(false)
	defer sender.Clear()
	if d, e := r.c.DiscloseBasketM(ctx, sender, r.x.Chain, change, false); d != nil || !errors.Is(e, indexapi.ErrUnsupported) {
		t.Fatalf("shared basket seed was not rejected: %v", e)
	}
	received := checkBasketDisclosure(t, r.c, view, r.x.Chain, pointB, true, "gas", acctGas(30))
	sentProof := checkBasketDisclosure(t, r.c, sender, r.x.Chain, pointB, false, "gas", acctGas(30))
	if !reflect.DeepEqual(sentProof, received) || sentProof.Origin != split.HostTxID() || sentProof.Ordinal != 0 || sentProof.Block.Height != 132 || sentProof.Precision != acctGasPrec {
		t.Fatal("BTC payer and payee disagree on original M receipt")
	}
	wrong := *received
	wrong.Amount = new(big.Int).Add(wrong.Amount, big.NewInt(1))
	if e := r.c.VerifyBasketMDisclosure(ctx, &wrong); !errors.Is(e, txcore.ErrProfile) {
		t.Fatalf("modified disclosure amount: %v", e)
	}
	wrong = *received
	wrong.Ordinal++
	if e := r.c.VerifyBasketMDisclosure(ctx, &wrong); !errors.Is(e, indexapi.ErrChanged) {
		t.Fatalf("modified disclosure ordinal: %v", e)
	}
	wrong = *received
	wrong.DeployID = first.HostTxID()
	if e := r.c.VerifyBasketMDisclosure(ctx, &wrong); !errors.Is(e, indexapi.ErrRequest) {
		t.Fatalf("replaced deployment: %v", e)
	}
	if bad, err := r.c.SignBTCBasket(ctx, importA(), set, move); bad != nil || !errors.Is(err, xap.ErrBTCAccountPreflight) {
		t.Fatalf("spent: %v", err)
	}
	// W01: the first page opens a real receipt. Lose the next request,
	// then replace the tip between pages without changing its height.
	// Neither interruption may publish any part of the prior result.
	before := acctReady(t, f, r.c, 132)
	lost := errors.New("second M page unavailable")
	interrupted := func(want error) {
		t.Helper()
		pages := 0
		reader, err := xap.NewIndexClient(r.endpoint, before.Instance, xapRoundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == indexapi.AccountBalancePath {
				body, err := req.GetBody()
				if err != nil {
					return nil, err
				}
				defer body.Close()
				var q indexapi.AccountQuery
				if err := json.NewDecoder(body).Decode(&q); err != nil {
					return nil, err
				}
				if q.Unspent {
					pages++
					if q.Head != before.Head || q.Limit != 1 || (q.After == "") != (pages == 1) || pages > 2 {
						t.Fatal("wrong M page or ledger view")
					}
					if pages == 2 {
						if want == lost {
							req.Body.Close()
							return nil, lost
						}
						f.node.call(t, ctx, "", "invalidateblock", []any{indexapi.Hex(live.Heads.Bitcoin.Hash)}, nil)
						f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
						if acctReady(t, f, r.c, 132).Head == before.Head {
							t.Fatal("expected a different BTC block at 132")
						}
					}
				}
			}
			return http.DefaultTransport.RoundTrip(req)
		}))
		planOK(t, err)
		partial, err := reader.ViewBTCBaskets(ctx, bobAddress, view, 1)
		if pages != 2 || !errors.Is(err, want) || !reflect.DeepEqual(partial, xap.BasketWallet{}) {
			t.Fatalf("interrupted M recovery: pages=%d outputs=%d error=%v, want %v", pages, len(partial.Outputs), err, want)
		}
	}
	interrupted(lost)
	interrupted(indexapi.ErrChanged)
	if restore(importA(), 100, 5, 1).Outputs[0].Point != original {
		t.Fatal("wrong output after rewind")
	}
	checkView(1, 1)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(split.Bytes())}}, nil)
	checkAcctFee(t, acctTx(t, r.c, acctReady(t, f, r.c, 133), split.HostTxID()), acctGas(sendFee), true)
	if restore(importA(), 70, 5, 1).Outputs[0].Point != change {
		t.Fatal("change reference changed after reinclusion")
	}
	checkView(31, 2)
	view.Clear()
	if e := r.c.VerifyBasketMDisclosure(ctx, received); !errors.Is(e, indexapi.ErrChanged) {
		t.Fatalf("old inclusion after fork: %v", e)
	}
	fresh := checkBasketDisclosure(t, r.c, sender, r.x.Chain, pointB, false, "gas", acctGas(30))
	if fresh.Block.Height != 133 || fresh.Blind != received.Blind || fresh.Block.Hash == received.Block.Hash {
		t.Fatal("re-inclusion must move the same receipt to its new block")
	}
	next := payment(acctChangeFor(t, script, split), partialFee, xap.BTCBasketRecipient{ToT: alice, Assets: assets(40, 0)})
	next.Points = []wire.OutPoint{change}
	partial := pay(importA(), next, 134, partialFee)
	left := restore(importA(), 30, 5, 1).Outputs[0].Point
	mixed := payment(acctChangeFor(t, script, partial), mergeFee, xap.BTCBasketRecipient{ToT: alice, Assets: assets(40, 5)})
	mixed.Debit = assets(10, 0)
	mixed.Points = []wire.OutPoint{left}
	local := pay(importA(), mixed, 135, mergeFee)
	check := func() {
		t.Helper()
		s := acctReady(t, f, r.c, 135)
		restore(importA(), 0, 0, 0)
		restore(importB(), 31, 0, 2)
		if s.Fees.Cmp(acctGas(10000+105+depositFee+15+sendFee+partialFee+mergeFee)) != 0 || acctBalance(t, r.c, s, script, "gas").Spendable.Cmp(acctGas(returned)) != 0 ||
			acctBalance(t, r.c, s, script, ticker).Spendable.Cmp(big.NewInt(5)) != 0 {
			t.Fatal("T balance or fee mismatch")
		}
		supply, _, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		if supply.Bitcoin.NetToM.Cmp(acctGas(31)) != 0 || supply.Bitcoin.InTransit.Sign() != 0 {
			t.Fatal("local M counted as cross-chain")
		}
		history, err := r.c.BTCTHistory(ctx, alice, "gas", nil, indexapi.MaxItems)
		planOK(t, err)
		if history.Next != nil || history.Balance == nil || history.Balance.Spendable.Cmp(acctGas(returned)) != 0 {
			t.Fatal("mixed T history mismatch")
		}
	}
	check()
	r.start(t)
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	check()
	t.Log("BTC M [100 GAS,5 xapbirch] -> 30 M + [70,5] M -> 40 T + [30,5] M, merged with 10 T, after reimport, fork, reopen and cold replay")

	// Both remote ordinals have no Bitcoin vout. The third logical
	// output must survive as the first physical vout, including a reorg.
	lock := payment(acctChangeFor(t, script, local), lockFee, xap.BTCBasketRecipient{ToM: &a, Assets: assets(30, 5)})
	lock.Debit = assets(30, 5)
	depositTx := pay(importA(), lock, 136, lockFee)
	origin := restore(importA(), 30, 5, 1).Outputs[0].Point
	legs := assets(20, 2)
	away := payment(acctChangeFor(t, script, depositTx), awayFee, xap.BTCBasketRecipient{ToETH: r.g.payer, Assets: legs})
	away.Points = []wire.OutPoint{origin}
	if invalid, err := r.c.SignBTCBasket(ctx, importA(), set, away); invalid != nil || !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("two assets under one remote ordinal: %v", err)
	}
	away.Outputs[0].Assets = legs[:1]
	away.Outputs = append(away.Outputs, xap.BTCBasketRecipient{ToNative: f.script, Assets: legs[1:]})
	sent := pay(importA(), away, 137, awayFee)
	id := sent.HostTxID()
	remaining := restore(importA(), 10, 3, 1)
	point := remaining.Outputs[0].Point
	if point.Index != 0 || point.Hash.String() != id {
		t.Fatal("remote ordinal consumed a physical vout")
	}
	f.node.call(t, ctx, "", "invalidateblock", []any{indexapi.Hex(remaining.Heads.Bitcoin.Hash)}, nil)
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{}}, nil)
	acctReady(t, f, r.c, 137)
	if restore(importA(), 30, 5, 1).Outputs[0].Point != origin {
		t.Fatal("detached basket transfer still consumes the input")
	}
	empty, err := r.c.BTCExportHistory(ctx, alice, nil, indexapi.MaxItems)
	planOK(t, err)
	if len(empty.Rows) != 0 || empty.Next != nil {
		t.Fatal("detached basket export still visible")
	}
	f.node.call(t, ctx, "", "generateblock", []any{f.addr, []string{hex.EncodeToString(sent.Bytes())}}, nil)
	checkAcctFee(t, acctTx(t, r.c, acctReady(t, f, r.c, 138), id), acctGas(awayFee), true)
	if restore(importA(), 10, 3, 1).Outputs[0].Point != point {
		t.Fatal("basket change moved on reinclusion")
	}
	if _, err := r.c.TrackBTCExport(ctx, id, 2); !errors.Is(err, indexapi.ErrRequest) {
		t.Fatalf("M change tracked as cross-chain: %v", err)
	}
	unlock := payment(acctChangeFor(t, script, sent), mergeFee, xap.BTCBasketRecipient{ToT: alice, Assets: assets(20, 3)})
	unlock.Points = []wire.OutPoint{point}
	unlock.Debit = assets(10, 0)
	unlocked := pay(importA(), unlock, 139, mergeFee)
	restore(importA(), 0, 0, 0)
	acctBlocks(t, f, 5)
	acctReady(t, f, r.c, 144)
	checkBTCBasketArrival(t, r, alice, id, ticker, importB())
	restore(importA(), 0, 0, 0)
	restore(importB(), 31, 0, 2)
	s := acctReady(t, f, r.c, 144)
	if s.Fees.Cmp(acctGas(10000+105+depositFee+15+sendFee+partialFee+mergeFee+lockFee+awayFee+mergeFee)) != 0 ||
		acctBalance(t, r.c, s, script, "gas").Spendable.Cmp(acctGas(returned-lockFee-awayFee-mergeFee-20)) != 0 ||
		acctBalance(t, r.c, s, script, ticker).Spendable.Cmp(big.NewInt(3)) != 0 {
		t.Fatal("BTC basket fee or residual changed after replay")
	}

	// Use two source statements, one mixed and one entirely private.
	// The same recipient needs two different target references and just
	// enough T GAS to merge both M outputs in E+1.
	x := envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}
	inv, err := f.host.ETHMInvoice(x, s.Instance, r.g.network.Genesis)
	planOK(t, err)
	lock = payment(acctChangeFor(t, script, unlocked), lockFee, xap.BTCBasketRecipient{ToM: &a, Assets: assets(ethPairFee+25, 3)})
	lock.Debit = lock.Outputs[0].Assets
	held := pay(importA(), lock, 145, lockFee)
	basket := restore(importA(), ethPairFee+25, 3, 1).Outputs[0].Point
	q1 := payment(acctChangeFor(t, script, held), firstM, xap.BTCBasketRecipient{ToETH: inv.Address, Assets: assets(ethPairFee, 0)})
	q1.Points = []wire.OutPoint{basket}
	q1.Outputs = append(q1.Outputs, xap.BTCBasketRecipient{ToETHM: &inv, Assets: assets(0, 2)[1:]})
	one := pay(importA(), q1, 146, firstM)
	rest := restore(importA(), 25, 1, 1).Outputs[0].Point
	if rest.Hash.String() != one.HostTxID() || rest.Index != 0 {
		t.Fatal("wrong local change alongside ETH M")
	}
	q2 := payment(acctChangeFor(t, script, one), nextM, xap.BTCBasketRecipient{ToETHM: &inv, Assets: assets(0, 1)[1:]})
	q2.Points = []wire.OutPoint{rest}
	two := pay(importA(), q2, 147, nextM)
	restore(importA(), 25, 0, 1)
	acctBlocks(t, f, 6)
	acctReady(t, f, r.c, 153)
	checkETHBasketPair(t, r, set, one.HostTxID(), two.HostTxID(), ticker, importB())
	restore(importA(), 25, 0, 1)
}

const ethPairFee = 2*wantMInput + 5

func checkETHBasketPair(t *testing.T, r *planChainRun, set *txcore.SemiVerifiers, first, second, ticker string, recipient *xap.HostWallet) {
	ctx, n, g := t.Context(), r.native, r.g
	payer := func() *xap.HostWallet { w, err := xap.NewHostWallet(r.f.root, 0); planOK(t, err); return w }
	n.confirm(t, r.replay(t))
	r.replay(t)
	deposits := func() []xap.BTCExportProgress {
		t.Helper()
		p, err := r.c.ETHMDeposits(ctx, g.payer, nil, 1)
		planOK(t, err)
		if p.Total != 2 || p.Next == nil || len(p.Rows) != 1 || p.Rows[0].Event.TxID != first || p.Rows[0].Index != 1 {
			t.Fatal("missing BTC mixed M source")
		}
		last, err := r.c.ETHMDeposits(ctx, g.payer, p.Next, 1)
		planOK(t, err)
		if last.Heads != p.Heads || last.Next != nil || len(last.Rows) != 1 || last.Rows[0].Event.TxID != second || last.Rows[0].Index != 0 {
			t.Fatal("missing BTC all-M source")
		}
		return []xap.BTCExportProgress{p.Rows[0], last.Rows[0]}
	}
	inputs := deposits()
	points := make([]envelope.OutPoint, 0, 2)
	for _, item := range inputs {
		if !item.Mature || item.Basket != nil || item.Delivered() || len(item.Body.Outputs[item.Index].PublicAssets) != 0 {
			t.Fatal("premature or public M receipt")
		}
		points = append(points, envelope.OutPoint{Hash: item.XAPTxID, Index: item.Index})
	}
	makeClaim := func(item xap.BTCExportProgress, i uint32) *btcutil.Tx {
		t.Helper()
		tx, err := item.Anchor(i)
		planOK(t, err)
		return sendPlanAnchor(t, r, tx, false)
	}
	last := makeClaim(inputs[1], 0)
	fee := makeClaim(inputs[0], 0)
	start := makeClaim(inputs[0], 1)
	n.accept(t, r.replay(t), n.templates(t, n.pool)(last.MsgTx(), fee.MsgTx(), start.MsgTx()))
	for _, member := range []*btcutil.Tx{last, fee, start} {
		n.pool.RemoveTransaction(member, false)
	}
	r.replay(t)
	wait := deposits()
	due := wait[0].FirstSpend
	if due != wait[0].Heads.Ethereum.Height+129 || wait[1].FirstSpend != due || wait[0].Basket != nil || wait[1].Basket != nil {
		t.Fatal("registration prematurely made the ETH coins spendable")
	}
	r.ethThrough(t, due-2)
	r.replay(t)
	empty, err := r.c.RestoreETHBaskets(ctx, payer(), 1)
	planOK(t, err)
	if len(empty.Outputs) != 0 {
		t.Fatal("ETH M arrived before E")
	}
	r.ethThrough(t, due-1)
	r.replay(t)
	r.dir = t.TempDir()
	r.reopenNative(t)
	live, err := r.c.RestoreETHBaskets(ctx, payer(), 1)
	planOK(t, err)
	if len(live.Outputs) != 2 || live.Pages != 2 || live.Immature[ticker] == nil || live.Immature[ticker].Cmp(big.NewInt(3)) != 0 ||
		!slices.Contains(points, live.Outputs[0].Point) || !slices.Contains(points, live.Outputs[1].Point) || live.Outputs[0].Point == live.Outputs[1].Point {
		t.Fatal("wrong restored ETH coins, source references or openings")
	}
	receiverKeys := basketViewKeys(t, r)
	defer receiverKeys.Clear()
	proof := checkBasketDisclosure(t, r.c, receiverKeys, accounteth.Chain, points[0], true, ticker, big.NewInt(2))
	if proof.Origin != first || proof.Source != r.x.Chain || proof.Ordinal != 1 {
		t.Fatal("BTC to ETH disclosure lost the original payment ordinal")
	}
	dest, err := recipient.EthereumAddress()
	planOK(t, err)
	to := eth.HexToAddress(dest)
	q := xap.ETHBasketRequest{Points: points, ToT: to, GasFee: acctGas(ethPairFee), Assets: []txcore.TieredPublicAsset{{Ticker: ticker, Amount: big.NewInt(3)}}}
	draft, err := r.c.PrepareETHBasket(ctx, payer(), set, q)
	planOK(t, err)
	signed, err := payer().SignETHBasket(ctx, r.c, g.network, draft, ethMBudget(1))
	planOK(t, err)
	event := r.sendETHM(t, signed, due, ethPairFee, true)
	if !slices.Equal(event.Result.Consumed, points) || len(event.Result.Created) != 0 {
		t.Fatal("ETH did not spend both registered outputs")
	}
	verify := func() {
		t.Helper()
		planOK(t, r.c.VerifyBasketMDisclosure(ctx, proof))
		for i, d := range deposits() {
			if d.Basket == nil || d.Basket.Previous.ID != points[i] || d.Basket.SpentBy != event.TxID || !d.Delivered() {
				t.Fatal("wrong spent or delivered status after merge")
			}
		}
		live, err := r.c.RestoreETHBaskets(ctx, payer(), 1)
		planOK(t, err)
		if len(live.Outputs) != 0 {
			t.Fatal("spent ETH basket restored as active")
		}
		balance, err := r.c.ETHBalance(ctx, to, ticker)
		planOK(t, err)
		total, _, err := r.c.AccountSupply(ctx, ticker)
		planOK(t, err)
		if balance.Spendable.Cmp(big.NewInt(3)) != 0 || total.Bitcoin.NetToM.Cmp(big.NewInt(3)) != 0 ||
			total.Ethereum.NetToM.Cmp(big.NewInt(-3)) != 0 || total.Native.Cmp(big.NewInt(2)) != 0 ||
			total.Bitcoin.InTransit.Sign() != 0 || total.Ethereum.InTransit.Sign() != 0 {
			t.Fatal("wrong public conversion totals after BTC M to ETH M")
		}
	}
	verify()
	r.dir = t.TempDir()
	r.reopenNative(t)
	verify()
	t.Logf("BTC 146:1 and 147:0 confirmed together at S=%d, ETH E=%d, spent both at %d with %d T GAS, 3 birch in ETH and 2 native", n.tip().Height, due-1, due, ethPairFee)
}

// Recover each remote item using only its recipient, publish both
// through the Indexer and spend the ETH receipt in the first legal block.
func checkBTCBasketArrival(t *testing.T, r *planChainRun, alice, id, ticker string, recipient *xap.HostWallet) {
	t.Helper()
	ctx, n, g := t.Context(), r.native, r.g
	for n.node.BestSnapshot().Height+1 < n.node.ChainParams().POSV2Height {
		n.confirm(t, r.replay(t))
	}
	r.replay(t)
	from, err := r.c.BTCExportHistory(ctx, alice, nil, indexapi.MaxItems)
	planOK(t, err)
	if from.Next != nil || len(from.Rows) != 1 || from.Rows[0].Event.TxID != id ||
		!slices.Equal(from.Rows[0].Unregistered(), []uint32{0, 1}) {
		t.Fatal("BTC sender did not recover both remote items")
	}
	a, err := r.c.ETHTDeposits(ctx, g.payer, nil, 1)
	planOK(t, err)
	b, err := r.c.NativeTDeposits(ctx, r.f.addr, nil, 1)
	planOK(t, err)
	for i, page := range []xap.BTCDepositPage{a, b} {
		if page.Total != 1 || page.Next != nil || len(page.Rows) != 1 || page.Rows[0].Index != uint32(i) ||
			page.Rows[0].Event.TxID != id || page.Rows[0].XAPTxID != from.Rows[0].XAPTxID ||
			!page.Rows[0].Mature || page.Rows[0].Successors != 6 || page.Rows[0].Delivered() {
			t.Fatalf("wrong BTC basket deposit at ordinal %d", i)
		}
	}
	gas, _, err := r.c.AccountSupply(ctx, "gas")
	planOK(t, err)
	birch, _, err := r.c.AccountSupply(ctx, ticker)
	planOK(t, err)
	if gas.Bitcoin.InTransit.Cmp(acctGas(20)) != 0 || birch.Bitcoin.InTransit.Cmp(big.NewInt(2)) != 0 {
		t.Fatal("wrong BTC basket in transit")
	}
	toEth, err := a.Rows[0].Anchor(0)
	planOK(t, err)
	toNative, err := b.Rows[0].Anchor(1)
	planOK(t, err)
	second := sendPlanAnchor(t, r, toNative, false)
	first := sendPlanAnchor(t, r, toEth, false)
	n.accept(t, r.replay(t), n.templates(t, n.pool)(toNative, toEth))
	n.pool.RemoveTransaction(second, false)
	n.pool.RemoveTransaction(first, false)
	r.replay(t)
	pending, err := r.c.TrackBTCExport(ctx, id, 0)
	planOK(t, err)
	if pending.Registration == nil || pending.Delivered() || pending.FirstSpend != pending.Heads.Ethereum.Height+129 ||
		len(pending.Receipts) != 2 || len(pending.Unregistered()) != 0 {
		t.Fatal("wrong ETH boundary after combined registration")
	}
	r.ethThrough(t, pending.FirstSpend-1)
	r.replay(t)
	address, err := recipient.EthereumAddress()
	planOK(t, err)
	dest := eth.HexToAddress(address)
	op := accounteth.Instruction{Operation: envelope.Transfer, Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: acctGasPrec, Amount: acctGas(5)}}, GasFee: acctGas(15)}
	signed, err := r.f.host.SignETHAccount(ctx, r.c, g.network, envelope.Context{Universe: r.x.Universe, Chain: accounteth.Chain}, dest, op, ethMBudget(0))
	planOK(t, err)
	r.sendETHM(t, signed, pending.FirstSpend, 15, true)
	check := func() {
		t.Helper()
		ethRow, err := r.c.TrackBTCExport(ctx, id, 0)
		planOK(t, err)
		native, err := r.c.TrackBTCExport(ctx, id, 1)
		planOK(t, err)
		if ethRow.Ethereum == nil || ethRow.Ethereum.Height+1 != pending.FirstSpend || native.Native == nil ||
			ethRow.Registration == nil || native.Registration == nil || ethRow.Registration.Native != native.Registration.Native ||
			ethRow.Registration.TxID == native.Registration.TxID {
			t.Fatal("independent registrations changed on replay")
		}
		balance, err := r.c.ETHBalance(ctx, dest, "gas")
		planOK(t, err)
		gas, _, err := r.c.AccountSupply(ctx, "gas")
		planOK(t, err)
		birch, _, err := r.c.AccountSupply(ctx, ticker)
		planOK(t, err)
		if balance.Spendable.Cmp(acctGas(5)) != 0 || gas.Ethereum.Spendable.Cmp(acctGas(5)) != 0 ||
			gas.Ethereum.CollectedFees().Cmp(acctGas(15)) != 0 || gas.Bitcoin.InTransit.Sign() != 0 || gas.Bitcoin.NetToM.Cmp(acctGas(31)) != 0 ||
			birch.Bitcoin.NetToM.Sign() != 0 || birch.Bitcoin.InTransit.Sign() != 0 || birch.Native.Cmp(big.NewInt(2)) != 0 || birch.Bitcoin.Spendable.Cmp(big.NewInt(3)) != 0 {
			t.Fatal("BTC source, native arrival or ETH re-spend failed to reconcile")
		}
	}
	check()
	r.dir = t.TempDir()
	r.reopenNative(t)
	check()
	t.Logf("BTC basket at 138, ETH 20 GAS spent as 5 plus 15 fee at %d, native 2 birch, BTC change 10 GAS and 3 birch spent from vout 0", pending.FirstSpend)
}
