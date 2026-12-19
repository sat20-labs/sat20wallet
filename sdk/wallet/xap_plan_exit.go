//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package wallet

import (
	"bytes"
	"context"
	"errors"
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
func (p *Manager) PreviewDevExit(ctx context.Context, q XAPTRequest) (DevPaymentView, *DevApproval, error) {
	var z DevPaymentView
	if q.Source != uint32(sncommon.DevXAPSNChain) {
		return z, nil, indexapi.ErrRequest
	}
	route, err := devExitRoute(q)
	if err != nil {
		return z, nil, err
	}
	s, err := p.planSession(q.Instance)
	if err != nil {
		return z, nil, err
	}
	holdings, err := p.XAPTHoldings(ctx, q.Source, q.Instance)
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
		page, err := s.client.NativeTOutputs(ctx, from, cursor, indexapi.MaxItems)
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
	approval.exit = func(ctx context.Context, m *Manager) (DevPaymentView, error) {
		return m.submitDevExit(ctx, s, from, d, expires)
	}
	return DevPaymentView{Address: from, To: q.To, Amount: q.Amount, GasFee: "0"}, approval, nil
}

func (p *Manager) submitDevExit(ctx context.Context, s *xapSession, from string, d xap.NativeTExitRequest, expires time.Time) (DevPaymentView, error) {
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
		for _, id := range d.Inputs {
			if locker.IsLocked(id.String()) {
				return indexapi.ErrChanged
			}
		}
		return ctx.Err()
	}
	if err := check(); err != nil {
		return z, err
	}
	signed, err := s.client.SignNativeTExit(ctx, host, d)
	if err != nil {
		return z, err
	}
	if err := check(); err != nil {
		return z, err
	}
	out := DevPaymentView{Address: from, TxID: signed.TxID().String(), State: "unknown"}
	ack, err := s.client.BroadcastNativeT(ctx, signed)
	if err != nil && !errors.Is(err, xap.ErrBroadcastUnknown) {
		return z, err
	}
	if err == nil && ack.HostTxID == out.TxID {
		out.State = ack.Result
	}
	return out, nil
}

func (p *Manager) TrackDevExit(ctx context.Context, instance string, chain uint32, id string) (DevPaymentView, error) {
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
	progress, err := s.client.TrackNativeT(ctx, id)
	if err != nil {
		return z, err
	}
	out := DevPaymentView{Address: host.Address(), TxID: id, State: progress.State}
	if r := progress.Confirmed; r != nil {
		lock, err := planPayScript(host.Address())
		if err != nil || len(r.Inputs) == 0 || (r.BTCAt == 0) == (r.ETHAt == 0) || r.Registration != nil {
			return z, indexapi.ErrChanged
		}
		for _, prev := range r.Inputs {
			if prev.Output == nil || !bytes.Equal(prev.Output.PkScript, lock) || len(prev.Output.Assets) == 0 {
				return z, indexapi.ErrChanged
			}
		}
		u, err := indexapi.ParseID(s.scope.Universe)
		if err != nil {
			return z, err
		}
		native := wire.NativeXAPContext{Universe: u, ExecChain: [2]byte{envelope.SatoshiNet, envelope.Regtest}}
		tx, _, err := wire.ParseNativeXAPTransparentFull(r.Original, native, wire.TxVersion, indexapi.MaxSignedTransactionBytes)
		if err != nil || !txscript.NativeTransparentD3(tx) {
			return z, indexapi.ErrUnsupported
		}
		out.State = "exiting"
		if r.BTCAt > 0 && r.BTCAt <= r.Heads.Bitcoin.Height || r.ETHAt > 0 && r.ETHAt <= r.Heads.Ethereum.Height {
			out.State = "delivered"
		}
	}
	return out, p.checkXAPScope(s)
}
