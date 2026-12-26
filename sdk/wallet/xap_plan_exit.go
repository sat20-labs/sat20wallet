//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"math/big"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/wallet/xap"
	sncommon "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/sat20-labs/satoshinet/txscript"
	"github.com/sat20-labs/satoshinet/wire"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

func devExitRoute(q XAPTRequest) ([]byte, error) {
	var script []byte
	var err error
	switch q.Destination {
	case uint32(sncommon.DevXAPBTCChain):
		script, err = planPayScript(q.To)
	case accounteth.Chain:
		to, e := ethRecipient(q.To)
		if e != nil {
			return nil, e
		}
		script, err = txcore.EncodeEthereumEOACondition(accounteth.Chain, to)
	default:
		return nil, indexapi.ErrRequest
	}
	if err != nil {
		return nil, err
	}
	return sncommon.EncodeDescendD3(sncommon.DescendD3Payload{
		Destination: uint16(q.Destination), Kind: sncommon.DescendD3XAP, PayScript: script,
	})
}

// Only source UTXOs are selected. Neither account destination needs
// a funded outpoint. The signer returns other assets to the same lock.
func (p *Manager) PreviewDevExit(ctx context.Context, q XAPTRequest, files fs.FS, proofs string) (DevPaymentView, *DevApproval, error) {
	var z DevPaymentView
	if q.Source != uint32(sncommon.DevXAPSNChain) {
		return z, nil, indexapi.ErrRequest
	}
	route, err := devExitRoute(q)
	if err != nil {
		return z, nil, err
	}
	holdings, s, c, err := p.nativePublicView(ctx, q.Instance, files, proofs, false)
	if err != nil {
		return z, nil, err
	}
	if !holdings.Ready || q.Destination == accounteth.Chain && holdings.Heads.Genesis != q.Genesis {
		return z, nil, indexapi.ErrNotReady
	}
	d := xap.NativeTExitRequest{Heads: holdings.Heads, Route: route, Ticker: q.Ticker}
	for _, row := range holdings.Assets {
		if row.DeployID == q.DeployID && row.Ticker == q.Ticker {
			d.Amount, err = parseUnits(q.Amount, int(row.Precision))
			break
		}
	}
	if err != nil || d.Amount == nil || d.Amount.BitLen() > 128 {
		return z, nil, indexapi.ErrRequest
	}
	from := holdings.Address
	p.mutex.RLock()
	locker := p.utxoLockerL2
	p.mutex.RUnlock()
	if locker == nil || locker.Reload(from) != nil {
		return z, nil, indexapi.ErrNotReady
	}
	var cursor *xap.NativeTCursor
	total := new(big.Int)
	for total.Cmp(d.Amount) < 0 {
		page, err := c.NativeTOutputs(ctx, from, cursor, indexapi.MaxItems)
		if err != nil {
			return z, nil, err
		}
		if page.Heads != d.Heads {
			return z, nil, indexapi.ErrChanged
		}
		for _, coin := range page.Coins {
			if !coin.Spendable || locker.IsLocked(coin.OutPoint.String()) {
				continue
			}
			for _, item := range coin.Previous.Output.Assets {
				if item.Name.Ticker == q.Ticker && coin.Previous.Assets[item.Name].Deployment.HostTxID == q.DeployID {
					d.Inputs = append(d.Inputs, coin.OutPoint)
					total.Add(total, item.Amount.Value)
					break
				}
			}
			if total.Cmp(d.Amount) >= 0 {
				break
			}
		}
		cursor = page.Next
		if cursor == nil {
			break
		}
	}
	if total.Cmp(d.Amount) < 0 {
		return z, nil, errors.New("insufficient unlocked native XAP balance")
	}
	if err := p.checkXAPScope(s); err != nil {
		return z, nil, err
	}
	expires := time.Now().Add(2 * time.Minute)
	approval := &DevApproval{scope: s, from: from, expires: expires}
	approval.submit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
		return m.submitNative(ctx, s, c, from, d.Inputs, expires, func(host *xap.HostWallet) (*wire.NativeXAPFrame, error) {
			return c.SignNativeTExit(ctx, host, d)
		})
	}
	return DevPaymentView{Address: from, To: q.To, Amount: q.Amount, GasFee: "0"}, approval, nil
}

func (p *Manager) PreviewDevNative(ctx context.Context, q XAPTRequest, files fs.FS, proofs string, merge bool) (DevPaymentView, *DevApproval, error) {
	var z DevPaymentView
	if q.Source != uint32(sncommon.DevXAPSNChain) || q.Destination != q.Source {
		return z, nil, indexapi.ErrRequest
	}
	h, s, c, err := p.nativePublicView(ctx, q.Instance, files, proofs, !merge)
	if err != nil {
		return z, nil, err
	}
	item, err := devPublicItem(h, q)
	if err != nil {
		return z, nil, err
	}
	p.mutex.RLock()
	locker := p.utxoLockerL2
	p.mutex.RUnlock()
	if locker == nil || locker.Reload(h.Address) != nil {
		return z, nil, indexapi.ErrNotReady
	}
	count := 0
	if merge {
		if q.To != h.Address {
			return z, nil, indexapi.ErrRequest
		}
		coins, e := nativePublicCoins(ctx, c, h, DevPrivatePay{Ticker: q.Ticker, DeployID: q.DeployID})
		if e != nil {
			return z, nil, e
		}
		sum := new(big.Int)
		for _, coin := range coins.Outputs {
			if locker.IsLocked(coin.Point.String()) {
				continue
			}
			for _, asset := range coin.Assets {
				if asset.Name.Ticker == q.Ticker {
					sum.Add(sum, asset.Amount)
					count++
					break
				}
			}
		}
		if count < 2 || sum.Cmp(item.Amount) > 0 {
			return z, nil, indexapi.ErrNotReady
		}
		item.Amount = sum
		q.Amount, e = xapDecimal(sum.String(), item.Precision)
		if e != nil {
			return z, nil, e
		}
	}
	d, err := c.PlanNativePay(ctx, h.Address, q.To, h.Heads, item, func(id string) bool { return !locker.IsLocked(id) })
	if err != nil {
		return z, nil, err
	}
	gas, sats := d.Fees()
	fee, err := xapDecimal(gas.String(), d.Precision)
	if err != nil {
		return z, nil, err
	}
	if err = p.checkXAPScope(s); err != nil {
		return z, nil, err
	}
	expires := time.Now().Add(2 * time.Minute)
	approval := &DevApproval{scope: s, from: h.Address, expires: expires}
	approval.submit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
		return m.submitNative(ctx, s, c, h.Address, d.Points(), expires, func(host *xap.HostWallet) (*wire.NativeXAPFrame, error) {
			return c.SignNativePay(ctx, host, d)
		})
	}
	return DevPaymentView{InputCount: count, Address: h.Address, To: q.To, Amount: q.Amount, GasFee: fee, SatFee: sats}, approval, nil
}

func (p *Manager) submitNative(ctx context.Context, s *xapSession, c *xap.IndexClient, from string, points []wire.OutPoint, expires time.Time, sign func(*xap.HostWallet) (*wire.NativeXAPFrame, error)) (DevPaymentView, error) {
	var z DevPaymentView
	w, err := p.xapWallet(s)
	if err != nil {
		return z, err
	}
	host, err := xap.NewHostWallet(w, s.scope.Account)
	if err != nil || host.Address() != from {
		return z, ErrXAPScopeChanged
	}
	check := func() error {
		if err := p.checkXAPScope(s); err != nil {
			return err
		}
		p.mutex.RLock()
		locker := p.utxoLockerL2
		p.mutex.RUnlock()
		if locker == nil || locker.Reload(from) != nil || time.Now().After(expires) {
			return indexapi.ErrNotReady
		}
		for _, id := range points {
			if locker.IsLocked(id.String()) {
				return indexapi.ErrChanged
			}
		}
		return ctx.Err()
	}
	if err := check(); err != nil {
		return z, err
	}
	signed, err := sign(host)
	if err != nil {
		return z, err
	}
	if err := check(); err != nil {
		return z, err
	}
	ack, err := c.BroadcastNativeT(ctx, signed)
	return devSubmitted(from, signed.TxID().String(), ack, err)
}

func (p *Manager) TrackDevExit(ctx context.Context, instance string, chain uint32, id string) (DevPaymentView, error) {
	return p.TrackDevNative(ctx, instance, chain, id, nil, "")
}

func (p *Manager) TrackDevNative(ctx context.Context, instance string, chain uint32, id string, files fs.FS, proofs string) (DevPaymentView, error) {
	var z DevPaymentView
	if chain != uint32(sncommon.DevXAPSNChain) {
		return z, indexapi.ErrRequest
	}
	s, err := p.planSession(instance)
	if err != nil {
		return z, err
	}
	w, err := p.xapWallet(s)
	if err != nil {
		return z, err
	}
	host, err := xap.NewHostWallet(w, s.scope.Account)
	if err != nil {
		return z, err
	}
	client, err := devPlanClient(ctx, s, files, proofs)
	if err != nil {
		return z, err
	}
	progress, err := client.TrackNativeT(ctx, id)
	if err != nil {
		return z, err
	}
	out := DevPaymentView{Address: host.Address(), TxID: id, State: progress.State}
	if r := progress.Confirmed; r != nil {
		lock, err := planPayScript(host.Address())
		if err != nil || len(r.Inputs) == 0 || r.BTCAt > 0 && r.ETHAt > 0 || r.Registration != nil {
			return z, indexapi.ErrChanged
		}
		hasAssets, private, paid := false, false, false
		exit := r.BTCAt != 0 || r.ETHAt != 0
		for op, prev := range r.Inputs {
			if prev.Full != nil {
				if err := client.OwnNativeFInput(ctx, host, r.Heads, op); err != nil {
					return z, err
				}
				private = true
				continue
			}
			if prev.Output == nil || !bytes.Equal(prev.Output.PkScript, lock) {
				return z, indexapi.ErrChanged
			}
			private = private || prev.Output.SAssets != nil
			paid = paid || txscript.PlanSat(prev.Output)
			hasAssets = hasAssets || len(prev.Output.Assets) > 0
		}
		for _, dest := range r.Outputs {
			private = private || dest.Full != nil || dest.Output != nil && dest.Output.SAssets != nil
		}
		if exit {
			if paid || r.PrivateBurn || len(r.Burned) > 0 || r.SatFee != 0 || r.GasFee != nil && r.GasFee.Sign() != 0 || !private && !hasAssets {
				return z, indexapi.ErrChanged
			}
			out.State = "exiting"
			if r.InvalidTarget {
				out.State = "invalidTarget"
			} else if r.BTCAt > 0 && r.BTCAt <= r.Heads.Bitcoin.Height || r.ETHAt > 0 && r.ETHAt <= r.Heads.Ethereum.Height {
				out.State = "delivered"
			}
			return out, p.checkXAPScope(s)
		}
		if private || r.MarketState != "" {
			// TrackNativeT has verified both fee deltas against the original
			// prevouts. This wallet only funds local fees from public inputs.
			if r.PrivateBurn || len(r.Burned) > 0 || r.SatFee < 0 || r.MarketState == "" && paid != (r.SatFee > 0) || r.GasFee == nil || r.GasFee.Sign() < 0 ||
				r.SatFee == 0 && r.GasFee.Sign() == 0 || r.GasFee.Sign() > 0 && !hasAssets {
				return z, indexapi.ErrChanged
			}
			status, e := client.AccountStatus(ctx)
			if e != nil {
				return z, e
			}
			if !status.Ready || status.Instance != instance {
				return z, indexapi.ErrChanged
			}
			out.GasFee, e = xapDecimal(r.GasFee.String(), status.Rules.GasPrecision)
			if e != nil {
				return z, e
			}
			out.SatFee = r.SatFee
			out.State = "settled"
			if r.MarketState != "" {
				// The contract deposit is an output. It is not a network fee.
				out.State = r.MarketState
			}
			return out, p.checkXAPScope(s)
		}
		if !hasAssets {
			return z, indexapi.ErrChanged
		}
		u, err := indexapi.ParseID(s.scope.Universe)
		if err != nil {
			return z, err
		}
		native := wire.NativeXAPContext{Universe: u, ExecChain: [2]byte{envelope.SatoshiNet, envelope.PlanNetwork}}
		tx, _, err := wire.ParseNativeXAPTransparentFull(r.Original, native, wire.TxVersion, indexapi.MaxSignedTransactionBytes)
		if err != nil {
			return z, err
		}
		if !txscript.PlanLocalT(tx) || txscript.NativeTBurn(tx) || !txscript.PlanTOutputs(tx) {
			return z, indexapi.ErrUnsupported
		}
		out.State = "settled"
	}
	return out, p.checkXAPScope(s)
}

func devPlanClient(ctx context.Context, s *xapSession, files fs.FS, proofs string) (*xap.IndexClient, error) {
	return bindDevClient(ctx, s.client, files, proofs)
}

func bindDevClient(ctx context.Context, base *xap.IndexClient, files fs.FS, proofs string) (*xap.IndexClient, error) {
	if proofs == "" {
		return base, nil
	}
	pin, e := indexapi.ParseID(proofs)
	if e != nil {
		return nil, e
	}
	client, _, e := base.WithPlanKeys(ctx, files, pin, false)
	return client, e
}

func (p *Manager) TrackDevETH(ctx context.Context, instance, genesis, id string, register bool, files fs.FS, proofs string) (DevPaymentView, error) {
	s, e := p.planSession(instance)
	if e != nil {
		return DevPaymentView{}, e
	}
	c, e := devPlanClient(ctx, s, files, proofs)
	if e != nil {
		return DevPaymentView{}, e
	}
	return p.trackXAPETH(ctx, s, c, genesis, id, register, nil)
}

// Transparent receipts and sat change can have a C, M or F parent.
// Keep its verifiers local to this request and reuse them when signing.
func (p *Manager) nativePublicView(ctx context.Context, instance string, files fs.FS, proofs string, payment bool) (XAPTAccount, *xapSession, *xap.IndexClient, error) {
	s, e := p.planSession(instance)
	if e != nil {
		return XAPTAccount{}, nil, nil, e
	}
	base := s.client
	if payment {
		base, e = base.ForPayment(ctx)
		if e != nil {
			return XAPTAccount{}, nil, nil, e
		}
	}
	c, e := bindDevClient(ctx, base, files, proofs)
	if e != nil {
		return XAPTAccount{}, nil, nil, e
	}
	h, e := p.readTHoldings(ctx, uint32(sncommon.DevXAPSNChain), s, c)
	return h, s, c, e
}

func (p *Manager) DevPublicHoldings(ctx context.Context, chain uint32, instance string, files fs.FS, proofs string) (XAPTAccount, error) {
	if !devChain(chain) {
		return XAPTAccount{}, indexapi.ErrRequest
	}
	s, err := p.planSession(instance)
	if err != nil {
		return XAPTAccount{}, err
	}
	c, err := devPlanClient(ctx, s, files, proofs)
	if err != nil {
		return XAPTAccount{}, err
	}
	return p.balanceView(ctx, chain, s, c)
}
