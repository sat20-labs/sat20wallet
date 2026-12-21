//go:build ignore

// Browser side of the local BTC acceptance flow. Only public receiving
// instructions, transaction IDs and aggregate timings cross the test bridge.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"runtime/debug"
	"syscall/js"
	"time"

	"github.com/btcsuite/btcd/btcutil/psbt"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/consensys/gnark/logger"
	"github.com/rs/zerolog"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	"github.com/sat20-labs/xaplib/txcore"
	"github.com/tyler-smith/go-bip39"
)

var env = js.Global()
var stage = "init"

func check(e error) {
	if e != nil {
		panic(e)
	}
}
func need(b bool) {
	if !b {
		panic("unexpected browser payment result")
	}
}
func ms(t time.Time) float64 { return float64(time.Since(t).Microseconds()) / 1000 }
func emit(v any)             { b, e := json.Marshal(v); check(e); env.Call("report", string(b)) }

var next = make(chan string, 1)

func step(s string) { stage = s; need(<-next == s) }

var signMS, proveMS, solveMS float64
var signed int

type metrics struct{}

func (metrics) Write(b []byte) (int, error) {
	var l struct {
		Message string
		Took    float64
	}
	if json.Unmarshal(b, &l) == nil {
		switch l.Message {
		case "prover done":
			proveMS += l.Took
		case "constraint system solver done", "solver done":
			solveMS += l.Took
		}
	}
	return len(b), nil
}

type hd struct {
	common.Wallet
	common.XAPKeySource
}

func track(w common.Wallet) *hd    { return &hd{w, w.(common.XAPKeySource)} }
func (h *hd) Clone() common.Wallet { return track(h.Wallet.Clone()) }
func (h *hd) SignPsbt(p *psbt.Packet) error {
	start := time.Now()
	err := h.Wallet.SignPsbt(p)
	signMS = ms(start)
	signed++
	return err
}
func newHD() string {
	b, e := bip39.NewEntropy(128)
	check(e)
	s, e := bip39.NewMnemonic(b)
	clear(b)
	check(e)
	return s
}
func walletAt(s string) *xap.HostWallet {
	root := wallet.NewInternalWalletWithMnemonic(s, "", &chaincfg.RegressionNetParams)
	h, e := xap.NewHostWallet(track(root), 0)
	check(e)
	return h
}
func main() {
	// Isolated benchmark process. Never change GC policy in a running wallet.
	if env.Get("compactHeap").Bool() {
		debug.SetGCPercent(25)
	}
	logger.Set(zerolog.New(metrics{}))
	defer func() {
		if x := recover(); x != nil {
			emit(map[string]any{"step": "error", "at": stage, "reason": fmt.Sprintf("%T", x)})
		}
	}()
	advance := js.FuncOf(func(_ js.Value, v []js.Value) any { next <- v[0].String(); return nil })
	defer advance.Release()
	env.Set("advance", advance)
	ctx := context.Background()
	files := verifierFiles{}
	check(json.Unmarshal([]byte(env.Get("catalog").String()), &files))
	pin := sha256.Sum256(files["parameters.json"])
	client := func() *xap.IndexClient {
		c, e := xap.NewIndexClient("http://127.0.0.1:18088", env.Get("instanceID").String(), nil)
		check(e)
		return c
	}
	c := client()
	base, k, e := c.WithPlanKeys(ctx, files, pin, false)
	check(e)
	s, e := base.AccountStatus(ctx)
	check(e)
	btc := s.Rules.Bitcoin
	need(s.Ready && btc.Chain == 2)
	a, b := newHD(), newHD()
	payer, to := walletAt(a), walletAt(b)
	inv, e := payer.BTCMInvoice(btc)
	check(e)
	full, e := payer.AccountFRecipient(btc)
	check(e)
	emit(map[string]any{"step": "fund", "M": inv, "F": full})
	restore := func(c *xap.IndexClient, seed, mode string, count int, n int64) xap.BasketWallet {
		var x xap.BasketWallet
		var err error
		if mode == "M" {
			x, err = c.RestoreBTCBaskets(ctx, walletAt(seed), 1)
		} else {
			x, err = c.RestoreAccountF(ctx, walletAt(seed), btc.Chain, 1)
		}
		check(err)
		need(len(x.Outputs) == count && len(x.Frozen) == 0 && len(x.Immature) == 0 && len(x.Spendable) == 1 && x.Spendable["gas"].Cmp(big.NewInt(n*100)) == 0 && x.Available["gas"].Cmp(big.NewInt(n*100)) == 0)
		return x
	}
	for _, mode := range []string{"M", "F"} {
		if env.Get("showHoldings").Type() == js.TypeFunction {
			step("assets" + mode)
			tier := txcore.TierAssetHidden
			if mode == "F" {
				tier = txcore.TierFullyHidden
			}
			start := time.Now()
			items, err := base.RecoverPlan(ctx, payer, k, btc.Chain, tier, "")
			check(err)
			need(len(items) == 1 && items[0].Ticker == "gas" && items[0].Spendable.Cmp(big.NewInt(10000)) == 0)
			row, err := wallet.DevHolding(items[0])
			check(err)
			raw, err := json.Marshal(row)
			check(err)
			env.Call("showHoldings", mode, string(raw), ms(start))
		}
		step("prepare" + mode)
		var plain map[string]int64
		check(json.Unmarshal([]byte(env.Get("plain").String()), &plain))
		start := time.Now()
		coins := restore(base, a, mode, 2, 100)
		pts := []wire.OutPoint{coins.Outputs[0].Point, coins.Outputs[1].Point}
		need(pts[0] != pts[1])
		tier := txcore.TierAssetHidden
		outputs := 2
		physical := pts
		out := xap.BTCBasketRecipient{Assets: []txcore.TieredPublicAsset{{Ticker: "gas", Precision: 2, Amount: big.NewInt(7500)}}}
		req := xap.BTCBasketRequest{Budget: xap.BitcoinFeeBudget{FeeSat: 2000, MaxFeeSat: 2000}}
		if mode == "M" {
			req.GasFee = big.NewInt(15000)
			i, e := to.BTCMInvoice(btc)
			check(e)
			out.ToM = &i
			req.Points = pts
		} else {
			req.GasFee = big.NewInt(30000)
			i, e := to.AccountFRecipient(btc)
			check(e)
			out.ToF = &i
			req.FPoints = pts
			tier = txcore.TierFullyHidden
			outputs = 0
			physical = nil
		}
		req.Outputs = []xap.BTCBasketRecipient{out}
		req.Funding, _, _, e = base.PlanBTCFees(ctx, payer, coins.Heads, plain, 2000, outputs, physical...)
		check(e)
		need(len(req.Funding) == 1)
		row := txcore.BasketRow{Tier: tier, Entries: 1}
		rows := []txcore.BasketRow{row, row}
		name := txcore.PaymentSemiLayout(rows, rows...).Relation()
		if mode == "F" {
			name = (txcore.BasketLayout{Inputs: rows, Outputs: rows}).AccountRelation()
		}
		name = k.TransferRelation(name)
		need(k.HasRelation(name))
		emit(map[string]any{"step": "key", "mode": mode, "name": name, "select": ms(start)})
		step("load" + mode)
		start = time.Now()
		source, e := files.withProof(env.Get("webKey"))
		check(e)
		cl, keys, e := c.WithPlanKeys(ctx, source, pin, true, name)
		check(e)
		need(keys.HasRelation(name))
		loaded := ms(start)
		emit(map[string]any{"step": "review", "mode": mode, "load": loaded, "fee": req.GasFee.Int64() / 100, "amount": 75, "change": 25})
		step("confirm" + mode)
		signMS, proveMS, solveMS, signed = 0, 0, 0, 0
		start = time.Now()
		tx, e := cl.SignBTCBasket(ctx, payer, keys.Set, req)
		check(e)
		build := ms(start)
		need(tx.FeeSat() == 2000 && signed == 1 && solveMS > 0 && proveMS > 0)
		emit(map[string]any{"step": "signed", "mode": mode, "build": build, "sign": signMS, "prove": proveMS, "solve": solveMS})
		step("submit" + mode)
		start = time.Now()
		ack, e := cl.BroadcastBTCAccount(ctx, tx)
		check(e)
		need(ack.Result == "submitted" && ack.HostTxID == tx.HostTxID())
		emit(map[string]any{"step": "sent", "mode": mode, "txid": tx.HostTxID(), "bytes": len(tx.Bytes()), "submit": ms(start)})
		step("settle" + mode)
		fresh, _, e := client().WithPlanKeys(ctx, files, pin, false)
		check(e)
		change := restore(fresh, a, mode, 1, 25)
		paid := restore(fresh, b, mode, 1, 75)
		need(change.Heads == paid.Heads && paid.Outputs[0].Point != change.Outputs[0].Point)
		for _, p := range pts {
			need(change.Outputs[0].Point != p && paid.Outputs[0].Point != p)
		}
		emit(map[string]any{"step": "verified", "mode": mode})
	}
	step("replay")
	fresh, _, e := client().WithPlanKeys(ctx, files, pin, false)
	check(e)
	for _, mode := range []string{"M", "F"} {
		restore(fresh, a, mode, 1, 25)
		restore(fresh, b, mode, 1, 75)
	}
	emit(map[string]any{"step": "done"})
}
