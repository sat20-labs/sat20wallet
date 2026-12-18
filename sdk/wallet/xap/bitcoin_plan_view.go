//go:build xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"encoding/hex"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// BTCMMovement is one verified allocation for this account only. Amount is
// positive in the asset's smallest units. A self-payment has both directions.
type BTCMMovement struct {
	Block      indexapi.Frontier
	Position   uint32
	TxID       string
	Mode       account.MMode
	Incoming   bool
	Ordinal    uint32 // zero-based for this owner and direction in this transaction
	DeployID   string
	Ticker     string
	Precision  uint8
	Amount     *big.Int
	MatureAt   uint64 // only direct issuance has a maturity delay
	FromNative bool   // block, position and ID refer to the original native D3
	ETHAt      uint64 // receipt at the end of this ETH block
	BTCAt      uint64 // receipt at the end of this BTC block
}

// BTCMStatement is a local read result. The view identifies the live scan,
// while ProofBlock can be earlier. No witness, wallet or signing method is
// retained. The T fee payer has no M movement solely for paying that fee.
type BTCMStatement struct {
	View       indexapi.View
	ProofBlock indexapi.TransactionBlock
	ProofRef   string
	Binding    account.MState
	Holdings   []BTCMHolding  `json:"-"`
	Movements  []BTCMMovement `json:"-"`
}

// ViewBTCM needs only the bound payment script, Universe and viewing key.
// The descriptor of each received payment is checked against its original
// host transaction. No current invoice or spending wallet is required.
func (c *IndexClient) ViewBTCM(ctx context.Context, keys *PersonalKeys, sys *m.SnapshotSystem) (*BTCMStatement, error) {
	return c.viewBTCM(ctx, keys, sys, nil)
}

func (c *IndexClient) viewBTCM(ctx context.Context, keys *PersonalKeys, sys *m.SnapshotSystem, pick *btcMSelection) (*BTCMStatement, error) {
	if keys == nil || keys.bitcoinPayment == ([34]byte{}) || keys.ViewSecret == ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	s, err := c.AccountStatus(ctx)
	if err != nil {
		return nil, err
	}
	if !s.Ready {
		return nil, indexapi.ErrNotReady
	}
	if keys.Universe != s.Rules.Bitcoin.Universe {
		return nil, indexapi.ErrInstance
	}
	view := &PersonalKeys{Universe: keys.Universe, ViewSecret: keys.ViewSecret}
	defer view.Clear()
	report := new(BTCMStatement)
	read := btcPlanRead{owner: hex.EncodeToString(keys.bitcoinPayment[:]), confirmed: btcPlanConfirmed, report: report, pick: pick}
	a, err := c.replayBTCM(ctx, s, sys, view, read)
	if err != nil {
		return nil, err
	}
	report.Holdings, err = a.Holdings()
	if err != nil {
		return nil, err
	}
	report.Binding, report.ProofBlock, report.ProofRef = a.state, a.refBlock, a.ProofRef()
	return report, nil
}

func (r *btcPlanReplay) movement(e indexapi.AccountEvent, b *planBalance, incoming bool, n *big.Int) {
	if r.report == nil {
		return
	}
	var ordinal uint32
	if rows := r.report.Movements; len(rows) > 0 {
		last := rows[len(rows)-1]
		if last.TxID == e.TxID && last.Incoming == incoming {
			ordinal = last.Ordinal + 1
		}
	}
	r.report.Movements = append(r.report.Movements, BTCMMovement{
		Block: e.Block, Position: e.Position, TxID: e.TxID, Mode: e.Result.Private.Statement.Intent.Mode,
		Incoming: incoming, Ordinal: ordinal, DeployID: b.asset.TxID, Ticker: b.asset.Terms.Ticker,
		Precision: b.asset.Terms.Precision, Amount: new(big.Int).Set(n),
	})
}
