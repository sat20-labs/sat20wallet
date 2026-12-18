//go:build xap_m_account_research && (!xap_account_regtest || !xap_m_compact || !xap_m_plan_a)

package xap

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
)

// Private balances and openings are not exported over the index protocol.
type BTCMAccount struct {
	instance, owner string
	state           account.MState
	book            *m.SnapshotBook
	opening         m.Opening
	assets          []account.Asset
}

func (a *BTCMAccount) Balance(deployID string) *big.Int {
	for j, asset := range a.assets {
		if asset.TxID == deployID {
			return new(big.Int).Set(a.opening.Balances[j])
		}
	}
	return new(big.Int)
}

func (c *IndexClient) restoreBTCM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, s indexapi.AccountStatus, k *PersonalKeys) (*BTCMAccount, error) {
	if !s.Ready || sys == nil || sys.Profile() != s.Rules.MProfile || s.Genesis != chaincfg.RegressionNetParams.GenesisHash.String() {
		return nil, indexapi.ErrInstance
	}
	script, err := btcWalletScript(w, &chaincfg.RegressionNetParams)
	if err != nil {
		return nil, err
	}
	owner := hex.EncodeToString(script)
	assets, err := c.accountRegistry(ctx, s)
	if err != nil {
		return nil, err
	}
	book, err := m.NewSnapshotBook(s.Rules.Bitcoin, assets)
	if err != nil {
		return nil, err
	}
	state, err := c.accountMState(ctx, s, owner)
	if err != nil {
		return nil, err
	}
	a := &BTCMAccount{instance: s.Instance, owner: owner, book: book, opening: book.Empty(), assets: assets}
	if state.Ref == "" {
		return a, nil
	}
	q := indexapi.AccountQuery{HostQuery: s.HostQuery, Head: s.Head, Owner: owner, Limit: indexapi.MaxItems}
	var priorHeight int64 = -1
	var priorPos uint32
	receipts := make(map[string]account.MState)
	for {
		page, err := c.AccountRead(ctx, indexapi.AccountHistoryPath, q)
		if err != nil {
			return nil, err
		}
		for _, e := range page.Events {
			if e.Block.Height < priorHeight || e.Block.Height == priorHeight && e.Position <= priorPos {
				return nil, indexapi.ErrChanged
			}
			priorHeight, priorPos = e.Block.Height, e.Position
			effect := e.Result.Private
			after := effect.State(owner)
			if after == nil {
				continue
			}
			st := effect.Statement
			req := st.Intent
			if e.Operation != envelope.Transfer || !e.Result.Accepted() || st.Context != s.Rules.Bitcoin ||
				st.Fee == nil || e.Result.Fee == nil || e.Result.Fee.Cmp(st.Fee) != 0 || e.FeePayer != st.FeePayer || after.Ref != e.TxID ||
				req.InvalidRecipient || !req.ValidShape() {
				return nil, indexapi.ErrRequest
			}
			debit := req.Mode != account.ToM && req.From == owner
			credit := req.Mode != account.ToT && req.To == owner
			if !debit && !credit {
				return nil, indexapi.ErrRequest
			}
			if debit {
				ref, ok := receipts[req.Ref]
				if !ok || ref != st.Reference || ref.Version != a.state.Version {
					return nil, indexapi.ErrChanged
				}
			}
			d, err := sys.RecoverM(st, book, k.ViewSecret, !debit)
			if err != nil {
				return nil, err
			}
			if debit {
				a.opening, err = book.Apply(a.opening, d, false)
				if err != nil {
					return nil, err
				}
				a.state.Version++
				clear(receipts)
			}
			if credit {
				a.opening, err = book.Apply(a.opening, d, true)
				if err != nil {
					return nil, err
				}
			}
			if debit && credit && req.Sender != req.Recipient {
				return nil, indexapi.ErrRequest
			}
			a.state.Ref = e.TxID
			a.state.View = req.Sender
			if credit {
				a.state.View = req.Recipient
			}
			a.state.Sum, err = book.Commit(a.opening)
			if err != nil || a.state != *after {
				return nil, errors.New("M history does not reconstruct the published state")
			}
			receipts[e.TxID] = a.state
		}
		if page.Next == "" {
			break
		}
		if len(page.Events) == 0 {
			return nil, indexapi.ErrRequest
		}
		q.After = page.Next
	}
	if a.state != state {
		return nil, errors.New("incomplete M account history")
	}
	return a, nil
}

func (a *BTCMAccount) proveBTCM(ctx context.Context, sys *m.SnapshotSystem, k *PersonalKeys,
	st account.MStatement, r BTCMRequest) (account.MIntent, account.MVerifier, error) {
	var z account.MIntent
	pos := btcMDeployment(a.assets, r.DeployID)
	if pos < 0 {
		return z, nil, indexapi.ErrNotFound
	}
	if a.state.Ref == "" || a.opening.Balances[pos].Cmp(r.Amount) < 0 {
		return z, nil, ErrBTCAccountPreflight
	}
	st.Intent.Count = uint64(len(a.assets))
	st.Intent.Ref, st.Reference = a.state.Ref, a.state
	if r.Mode == account.ToT {
		st.Intent.Index, st.Intent.Amount = uint32(pos), new(big.Int).Set(r.Amount)
	}
	if err := ctx.Err(); err != nil {
		return z, nil, err
	}
	intent, err := sys.ProveM(st, a.book, a.opening, k.ViewSecret, pos, r.Amount)
	return intent, sys, err
}
