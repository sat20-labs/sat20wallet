//go:build xapnative && xap_plan_chain && xap_account_regtest && xap_rules_20261216

package xap

import (
	"context"
	"math/big"

	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/encryption"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	"github.com/sat20-labs/xaplib/txcore"
)

// More on an ordinary C request adds account payments to the same
// instruction. Amounts are in the asset's smallest units.
type BTCCPayment struct {
	Input                  *account.CInput
	Ticker                 string
	Amount                 *big.Int `json:"-"`
	FromC                  bool
	ToC                    *BTCMInvoice
	ToM                    *BTCMInvoice
	ToT                    string
	ToETH                  [20]byte
	ToETHC                 *ETHMInvoice
	ToETHM                 *ETHMInvoice
	ToF, ToETHF, ToNativeF *PersonalRecipient
	ToNative               []byte
	ToNativeC              *NativeMInvoice
	ToNativeM              *NativeMInvoice
}

type ETHCPayment struct {
	Input                  *account.CInput
	Ticker                 string
	Amount                 *big.Int `json:"-"`
	FromC                  bool
	ToC                    *ETHMInvoice
	ToM                    *ETHMInvoice
	ToT                    [20]byte
	ToBTCC                 *BTCMInvoice
	ToBTCM                 *BTCBasketDestination
	ToF, ToBTCF, ToNativeF *PersonalRecipient
	ToNativeC              *NativeMInvoice
	ToNativeM              *NativeMInvoice
	Target                 uint32
	PkScript               []byte
}

func (BTCCPayment) String() string   { return "<XAP C payment>" }
func (BTCCPayment) GoString() string { return "<XAP C payment>" }
func (ETHCPayment) String() string   { return "<XAP C payment>" }
func (ETHCPayment) GoString() string { return "<XAP C payment>" }

// Owners is indexed only by actual basket inputs. BTC authenticates
// each M vin. An ETH M source must always belong to from.
func cPaymentTeam(wallets []*HostWallet, heads accounteth.Heads, inputs []*account.CInput, owners, accounts []int, eth bool) (*basketTeam, error) {
	if len(owners)+len(accounts) == 0 || len(owners) > len(inputs) ||
		len(accounts) > 0 && (eth || len(inputs) < 2 || len(owners)+len(accounts) != len(inputs)) {
		return nil, indexapi.ErrRequest
	}
	team := basketTeam{heads: heads, wallets: wallets, parts: make([]AccountBasketPart, len(wallets)), byPoint: make(map[envelope.OutPoint]int)}
	for _, in := range inputs {
		if in == nil {
			continue
		}
		j := len(team.byPoint)
		if _, dup := team.byPoint[in.Point]; dup || j >= len(owners) {
			return nil, indexapi.ErrRequest
		}
		n := owners[j]
		if n < 0 || n >= len(wallets) || eth && !in.Full && n != len(wallets)-1 {
			return nil, indexapi.ErrRequest
		}
		team.byPoint[in.Point] = n
		part := &team.parts[n]
		if in.Full {
			part.FPoints = append(part.FPoints, in.Point)
		} else {
			part.Points = append(part.Points, in.Point)
		}
	}
	if len(team.byPoint) != len(owners) {
		return nil, indexapi.ErrRequest
	}
	last := len(wallets) - 1
	authorized := make([]bool, len(wallets))
	for _, n := range accounts {
		if n < 0 || n >= len(wallets) {
			return nil, indexapi.ErrRequest
		}
		authorized[n] = true
	}
	for i, part := range team.parts[:last] {
		if len(part.Points)+len(part.FPoints) == 0 && !authorized[i] {
			return nil, indexapi.ErrRequest
		}
	}

	return &team, nil
}

// The receiver capability is used only by the prover. Never put it
// into the transaction, account effects or public address queries.
type cProofItem struct {
	amount *big.Int
	full   *PersonalRecipient
}

func cFullTarget(local, foreign, native *PersonalRecipient, chain uint32, conflict bool) (*PersonalRecipient, uint32, error) {
	if local == nil && foreign == nil && native == nil {
		return nil, 0, nil
	}
	if conflict || local != nil && (foreign != nil || native != nil) || foreign != nil && native != nil {
		return nil, 0, indexapi.ErrRequest
	}
	if foreign != nil {
		return foreign, chain, nil
	}
	if native != nil {
		return native, account.PlanNativeChain, nil
	}
	return local, 0, nil
}

func addCItem(t *account.Transaction, c account.CTransfer, ticker string, q *big.Int) error {
	if q == nil || q.Sign() <= 0 || q.BitLen() > 128 || c.Input != nil && (c.FromC || !c.ToC) {
		return indexapi.ErrRequest
	}
	c.Funding, c.From = t.Confidential.Funding, t.Confidential.From
	if c.Input == nil && (!c.FromC || !c.ToC && !c.ToF && !c.MOutput) {
		c.Public = new(big.Int).Set(q)
	}
	t.CMore = append(t.CMore, account.CItem{Ticker: ticker, Transfer: c})
	return nil
}

// The prover and the ledger start from the same pinned snapshot. Keep the
// intermediate opening local even when a ticker occurs more than once.
// Advance only the debit side. No output, even to this signer, can
// fund a later input of the same transaction.
func proveCList(ctx context.Context, t account.Transaction, state account.StateView, genesis string, prover *txcore.CProver, keys *PersonalKeys, items []cProofItem, spends []cSpend, load func(owner, name string) (cReplay, error)) error {
	if len(items) != len(t.CMore)+1 || len(spends) != len(items) {
		return indexapi.ErrRequest
	}
	last := make(map[account.Holding]int)
	for i := range items {
		part := t.CPart(i)
		if part.Confidential.FromC {
			h := account.Holding{Owner: part.Confidential.From, DeployID: state.Assets[part.Ticker].TxID}
			last[h] = i
		}
	}
	cursors := make(map[account.Holding]cReplay)
	current := func(h account.Holding, name string) (cReplay, error) {
		if cursor, ok := cursors[h]; ok {
			return cursor, nil
		}
		cursor, err := load(h.Owner, name)
		if err != nil {
			return cReplay{}, err
		}
		if err = cursor.mature(t.Height); err != nil {
			return cReplay{}, err
		}
		state.Commitments[h] = cursor.point
		cursors[h] = cursor
		return cursor, nil
	}
	for i, item := range items {
		q := item.amount
		if err := ctx.Err(); err != nil {
			return err
		}
		part := t.CPart(i)
		row, name := part.Confidential, part.Ticker
		a, ok := state.Assets[name]
		if !ok {
			return indexapi.ErrChanged
		}
		if row.Transparent() {
			if item.full != nil || spends[i].coin != nil || row.Input != nil || row.Public == nil || q == nil || row.Public.Cmp(q) != 0 {
				return indexapi.ErrRequest
			}
			continue
		}
		from := account.Holding{Owner: row.From, DeployID: a.TxID}
		src := newCReplay()
		var err error
		if row.FromC {
			src, err = current(from, name)
			if err != nil {
				return err
			}
		}
		if row.FromC && src.opening.Amount.Cmp(q) < 0 {
			if t.Context.Chain == uint32(envelope.Regtest) {
				return ErrBTCAccountPreflight
			}
			return indexapi.ErrRequest
		}
		spend := &spends[i]
		if (row.Input != nil) != (spend.coin != nil) {
			return indexapi.ErrRequest
		}
		st, err := part.CStatement(state.CDomain, genesis, a, src.point, spend.coin)
		if err != nil {
			return err
		}
		if row.ToF != (item.full != nil) {
			return indexapi.ErrRequest
		}
		row.Receipt, err = spend.prove(prover, st, src.opening, q, keys, item.full)
		if err != nil {
			return err
		}
		if !row.FromC || last[from] <= i {
			continue
		}
		delta, err := prover.Open(st, row.Receipt, spend.signer(keys).SenderRecovery, false)
		if err != nil {
			return err
		}
		change, err := st.Commitment(delta)
		if err != nil {
			return err
		}
		point, err := encryption.SubCommitments(src.point, change)
		if err != nil {
			return err
		}
		src.opening, err = st.Advance(src.opening, delta, false, point)
		if err != nil {
			return err
		}
		src.point = point
		cursors[from] = src
	}
	return nil
}

// The C request always involves C. Its optional basket input and
// non-C private invoice fields represent direct private conversions.
func (q BTCCRequest) supportedModes() bool {
	if q.Input != nil || q.ToM != nil || q.ToETHM != nil || q.ToNativeM != nil ||
		q.ToF != nil || q.ToETHF != nil || q.ToNativeF != nil {
		return false
	}
	for _, item := range q.More {
		if item.Input != nil || item.ToM != nil || item.ToETHM != nil || item.ToNativeM != nil ||
			item.ToF != nil || item.ToETHF != nil || item.ToNativeF != nil {
			return false
		}
	}
	return true
}

func (q ETHCRequest) supportedModes() bool {
	if q.Input != nil || q.ToM != nil || q.ToBTCM != nil || q.ToNativeM != nil ||
		q.ToF != nil || q.ToBTCF != nil || q.ToNativeF != nil {
		return false
	}
	for _, item := range q.More {
		if item.Input != nil || item.ToM != nil || item.ToBTCM != nil || item.ToNativeM != nil ||
			item.ToF != nil || item.ToBTCF != nil || item.ToNativeF != nil {
			return false
		}
	}
	return true
}
