//go:build xap_plan_chain && xap_account_regtest && xap_m_account_research && xap_m_compact && xap_m_plan_a

package xap

import (
	"context"
	"encoding/hex"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sat20-labs/xaplib/account"
	"github.com/sat20-labs/xaplib/accounteth"
	"github.com/sat20-labs/xaplib/chainindex"
	"github.com/sat20-labs/xaplib/chainview"
	"github.com/sat20-labs/xaplib/envelope"
	"github.com/sat20-labs/xaplib/indexapi"
	m "github.com/sat20-labs/xaplib/research/maccountproto_20261211"
	"github.com/sat20-labs/xaplib/wire"
)

// The common single-item prover is private to this ETH recovery. Its
// domain, payment identities, debit state and references are ETH-only.
type ETHMAccount struct {
	local    BTCMAccount
	heads    accounteth.Heads
	bindings map[string]account.MState
}

func (a *ETHMAccount) Balance(id string) *big.Int            { return a.local.Balance(id) }
func (a *ETHMAccount) Spendable(id string) (*big.Int, error) { return a.local.Spendable(id) }
func (a *ETHMAccount) Holdings() ([]BTCMHolding, error)      { return a.local.Holdings() }
func (a *ETHMAccount) Heads() accounteth.Heads               { return a.heads }
func (a *ETHMAccount) ProofRef() string {
	if a.local.scan.view.Ref == ([32]byte{}) {
		return ""
	}
	return a.local.ProofRef()
}

// ProofPosition reports the selected ETH block end and the first native
// window that covered it. Both are zero when ProofRef is empty.
func (a *ETHMAccount) ProofPosition() (indexapi.TransactionBlock, chainview.Window) {
	return a.local.ProofPosition()
}

// The view-only read returns amounts and movements, never a signing
// capability, private credential or reusable opening.
type ETHMStatement struct {
	Heads      accounteth.Heads
	Owner      [20]byte
	ProofBlock indexapi.TransactionBlock
	ProofRef   string
	Holdings   []BTCMHolding  `json:"-"`
	Movements  []BTCMMovement `json:"-"`
}

func (c *IndexClient) ViewETHM(ctx context.Context, owner [20]byte, keys *PersonalKeys, sys *m.SnapshotSystem) (*ETHMStatement, error) {
	return c.viewETHM(ctx, owner, keys, sys, nil)
}

func (c *IndexClient) viewETHM(ctx context.Context, owner [20]byte, keys *PersonalKeys, sys *m.SnapshotSystem, pick *btcMSelection) (*ETHMStatement, error) {
	if owner == ([20]byte{}) || keys == nil || keys.ViewSecret == ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	k := &PersonalKeys{Universe: keys.Universe, ViewSecret: keys.ViewSecret}
	defer k.Clear()
	report := new(BTCMStatement)
	a, err := c.replayETHM(ctx, s, q, owner, k, sys, ethMRead{report: report, pick: pick})
	if err != nil {
		return nil, err
	}
	b, err := a.Holdings()
	if err != nil {
		return nil, err
	}
	return &ETHMStatement{Heads: a.heads, Owner: owner, ProofBlock: a.local.refBlock, ProofRef: a.ProofRef(),
		Holdings: b, Movements: report.Movements}, ctx.Err()
}

func (c *IndexClient) RestoreETHM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem) (*ETHMAccount, error) {
	return c.restoreETHM(ctx, w, sys, btcPlanTarget{})
}

// RestoreETHMAt selects an authenticated income prefix without sending
// the selected reference to the Indexer. Always recover through the tip.
func (c *IndexClient) RestoreETHMAt(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, ref string) (*ETHMAccount, error) {
	if id, err := indexapi.ParseID(ref); err != nil || id == ([32]byte{}) {
		return nil, indexapi.ErrRequest
	}
	return c.restoreETHM(ctx, w, sys, btcPlanTarget{ref: ref})
}

// RestoreETHMBlock selects a canonical block even if neither the address
// nor the entire chain had an M action in it. Never select by height alone.
func (c *IndexClient) RestoreETHMBlock(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, block indexapi.TransactionBlock) (*ETHMAccount, error) {
	if id, err := indexapi.ParseID(block.Hash); err != nil || id == ([32]byte{}) || block.Height == 0 || block.Height > chainindex.MaxHeight {
		return nil, indexapi.ErrRequest
	}
	return c.restoreETHM(ctx, w, sys, btcPlanTarget{block: block})
}

func (c *IndexClient) restoreETHM(ctx context.Context, w *HostWallet, sys *m.SnapshotSystem, target btcPlanTarget) (*ETHMAccount, error) {
	addr, err := w.EthereumAddress()
	if err != nil {
		return nil, err
	}
	s, q, err := c.planRead(ctx)
	if err != nil {
		return nil, err
	}
	k, err := btcMKeys(w, s.Rules.Bitcoin)
	if err != nil {
		return nil, err
	}
	defer k.Clear()
	return c.replayETHM(ctx, s, q, common.HexToAddress(addr), k, sys, ethMRead{target: target})
}

type ethMRead struct {
	target  btcPlanTarget
	recheck bool // a previously recovered or prepared reference must still exist
	markers [][32]byte
	report  *BTCMStatement
	pick    *btcMSelection
}

func (c *IndexClient) replayETHM(ctx context.Context, s indexapi.AccountStatus, q indexapi.PlanViewRequest,
	id [20]byte, k *PersonalKeys, sys *m.SnapshotSystem, read ethMRead) (*ETHMAccount, error) {
	if sys == nil || sys.PlanSystem() == nil || sys.Profile() != s.Rules.MProfile || k.Universe != s.Rules.Bitcoin.Universe {
		return nil, indexapi.ErrInstance
	}
	h, heads, err := c.nativeFrames(ctx, s, q.ReplayEpoch)
	if err != nil {
		return nil, err
	}
	if read.target.block.Height > heads.Ethereum.Height {
		return nil, indexapi.ErrNotReady
	}
	domain, err := accounteth.HistoryDomain(s.Instance, heads.Genesis)
	if err != nil {
		return nil, indexapi.ErrInstance
	}
	assets, err := c.publicMRegistry(ctx, s, heads)
	if err != nil {
		return nil, err
	}
	owner := hex.EncodeToString(id[:])
	r, err := newBTCPlanReplay(s, owner, k, assets, sys.PlanSystem(), sys)
	if err != nil {
		return nil, err
	}
	// Check every public ETH M issuance series, including zero batches.
	// The BTC registry itself keeps its original zero issue counter.
	issued := make(map[uint32]*big.Int)
	r.issued = make(map[uint32]*big.Int)
	r.due = make(map[uint64][]planMintCredit)
	for j, asset := range assets {
		if asset.Terms.MintOutputTier() != wire.TierAssetHidden {
			continue
		}
		chain, err := asset.Terms.MintChainFor(s.Chain)
		if err != nil {
			return nil, errPlanRows
		}
		if chain != accounteth.Chain {
			continue
		}
		supply, tip, err := c.accountSupply(ctx, s, q, asset.Terms.Ticker)
		if err != nil {
			return nil, err
		}
		if tip != heads || supply.Asset.TxID != asset.TxID || asset.Issued == nil || asset.Issued.Sign() != 0 {
			return nil, indexapi.ErrChanged
		}
		r.issued[uint32(j)] = new(big.Int)
		issued[uint32(j)] = supply.Asset.Issued
	}
	r.execution = envelope.Context{Universe: s.Rules.Bitcoin.Universe, Chain: accounteth.Chain}
	r.ledger.Domain, r.report, r.pick = domain, read.report, read.pick
	a := &ETHMAccount{heads: heads, bindings: make(map[string]account.MState),
		local: BTCMAccount{instance: s.Instance, owner: owner, sys: sys.PlanSystem(), registry: assets}}
	if err := c.scanETHM(ctx, q, h, a, r, k, read.target); err != nil {
		return nil, err
	}
	for j, total := range issued {
		if r.issued[j].Cmp(total) != 0 {
			return nil, errPlanRows
		}
	}
	a.local.state = a.bindings[owner]
	if a.local.state.Ref != "" && a.local.state.View != r.viewKey {
		return nil, errPlanRows
	}
	for _, marker := range read.markers {
		if r.ledger.PlanMarkerUsed(marker) {
			return nil, ErrETHMPreflight
		}
	}
	if read.target.ref != "" && r.selected.Ref == ([32]byte{}) {
		if read.recheck {
			return nil, indexapi.ErrChanged
		}
		return nil, indexapi.ErrNotFound
	}
	if read.target.block.Hash != "" && r.selected.Ref == ([32]byte{}) {
		return nil, indexapi.ErrNotReady
	}
	a.local.scan = r.result
	return a, ctx.Err()
}

// The address stream alone misses other users' positions and empty block
// ends. Cross-check it against the independently paged global stream.
func (c *IndexClient) scanETHM(ctx context.Context, q indexapi.PlanViewRequest, h *chainview.History,
	a *ETHMAccount, r *btcPlanReplay, k *PersonalKeys, target btcPlanTarget) error {
	latest := target == (btcPlanTarget{})
	var replaced bool
	q.ETHM, q.Limit = true, indexapi.MaxItems
	var local []string
	var hash string
	var position uint32
	height := r.status.Rules.ETHStart
	if height == 0 || height > a.heads.Ethereum.Height {
		return indexapi.ErrChanged
	}
	parent := a.heads.Genesis
	if height > 1 {
		// The previous block predates the XAP stream.
		parent = ""
	}
	seen := make(map[string]bool)
	var previous indexapi.PlanReceipt
	arrived := make(map[indexapi.BTCDepositRef]indexapi.PlanReceipt)
	var nativeRows []indexapi.PlanReceipt
	var atEnd bool
	for {
		p, err := c.readPlanView(ctx, q, &a.heads)
		if err != nil {
			return err
		}
		for _, row := range p.ETHM {
			if row.Height != height || height > a.heads.Ethereum.Height {
				return indexapi.ErrChanged
			}
			var window chainview.Window
			if h.Observed(accounteth.Chain) {
				window, err = h.Cover(accounteth.Chain, height)
				if err != nil {
					return err
				}
			}
			covered := window.Covers(height)
			eligible := covered && r.selected.Ref == ([32]byte{})
			if hash == "" && !atEnd {
				if _, err := r.matureIncome(ctx, height, eligible); err != nil {
					return err
				}
			}
			if receipt := row.Arrival; receipt != nil {
				if receipt.ETHAt != height || !validMSource(*receipt, r.status.Chain, r.status.Rules.NativeM) ||
					row.TxID != "" || row.Hash != "" || row.Parent != "" || row.Ref != "" ||
					previous.TxID != "" && !earlierReceipt(previous, *receipt) {
					return errPlanRows
				}
				mine, err := c.receiveBTCM(ctx, h, a, r, k, *receipt, eligible)
				if err != nil {
					return err
				}
				if mine {
					if receipt.Source == "" {
						nativeRows = append(nativeRows, *receipt)
					} else {
						ref := indexapi.BTCDepositRef{Source: receipt.Source, Index: receipt.Index}
						if _, ok := arrived[ref]; ok {
							return errPlanRows
						}
						arrived[ref] = *receipt
					}
				}
				atEnd, previous = true, *receipt
				continue
			}
			if row.TxID != "" {
				if atEnd || !chainindex.ValidHash(row.TxID) || seen[row.TxID] || row.Hash != "" || row.Ref != "" || row.Parent != "" {
					return errPlanRows
				}
				status, tx, err := c.ethTransaction(ctx, r.status, q.ReplayEpoch, row.TxID, &a.heads)
				if err != nil {
					return err
				}
				e := status.Event
				if tx == nil || tx.Private == nil || e == nil || e.Result.Private == nil || e.Height != height ||
					hash != "" && (hash != e.BlockHash || position >= e.Position) {
					return errPlanRows
				}
				seen[row.TxID] = true
				hash, position = e.BlockHash, e.Position
				if e.Involves(r.owner) {
					local = append(local, row.TxID)
				}
				i := tx.Private
				if i.Mode.CreditOnly() {
					if i.Count > uint64(len(r.assets)) || uint64(i.Index) >= i.Count {
						return errPlanRows
					}
					r.next = max(r.next, int(i.Count))
				}
				if i.Mode.IsMint() {
					pos := e.Result.MintPosition(r.assets)
					if pos < 0 {
						return errPlanRows
					}
					r.next = max(r.next, pos+1)
					prior := r.assets[pos]
					prior.Issued = r.issued[uint32(pos)]
					if !e.Result.MatchesMint(*tx, r.status.Rules, prior, h) {
						return errPlanRows
					}
				}
				event := indexapi.AccountEvent{Block: indexapi.Frontier{Height: int64(height), Hash: hash},
					TxID: e.TxID, Position: e.Position, FeePayer: e.From, Operation: e.Operation, Result: e.Result}
				// Later credits do not enlarge the chosen income set. A
				// later debit still prevents reuse of the previous version.
				if err := r.payment(event, eligible, k); err != nil {
					return err
				}
				effect := e.Result.Private
				if i.Joint != nil {
					effect.ApplyJointBindings(a.bindings)
				} else {
					for _, owner := range []string{i.From, i.To} {
						if b := effect.State(owner); b != nil {
							a.bindings[owner] = *b
						}
					}
				}
				continue
			}
			if !chainindex.ValidHash(row.Hash) || !chainindex.ValidHash(row.Parent) || parent != "" && row.Parent != parent || hash != "" && hash != row.Hash ||
				(row.Ref != "") != (covered && r.next != 0) {
				return indexapi.ErrChanged
			}
			// Complete the same global and address reads on every selection,
			// including a missing reference or a block replaced by a fork.
			atBlock := target.block.Height == height
			if atBlock && target.block.Hash != row.Hash {
				replaced = true
			}
			if row.Ref != "" {
				block, err := indexapi.ParseID(row.Hash)
				if err != nil {
					return err
				}
				prefix, err := r.book.PlanRegistry(uint64(r.next))
				if err != nil {
					return err
				}
				cov := m.PlanWindow{Window: window}.Coverage(height, height, block, block)
				v, err := r.ledger.Certify(cov, prefix)
				if err != nil || indexapi.Hex(v.Ref) != row.Ref {
					return errPlanRows
				}
				if latest || target.ref == row.Ref || atBlock && !replaced {
					r.result.view = v
					a.local.refBlock = indexapi.TransactionBlock{Height: height, Hash: row.Hash}
					a.local.refWindow = window
					if !latest {
						r.selected = v
					}
				}
			}
			height, parent, hash, atEnd = height+1, row.Hash, "", false
		}
		if !p.More {
			break
		}
		q.Offset += uint64(len(p.ETHM))
	}
	if height != a.heads.Ethereum.Height+1 || parent != indexapi.Hex(a.heads.Ethereum.Hash) {
		return indexapi.ErrChanged
	}
	if err := c.checkNativeIncome(ctx, nativeIncomeView(r.status, h, a.heads), r, nativeRows); err != nil {
		return err
	}
	if err := c.checkETHMDeposits(ctx, a, arrived); err != nil {
		return err
	}
	q.ETHM, q.Offset, q.Owner = false, 0, r.owner
	var ids []string
	for {
		page, err := c.readETHHistory(ctx, r.status, q, "", nil)
		if err != nil {
			return err
		}
		if page.Heads != a.heads {
			return indexapi.ErrChanged
		}
		for _, e := range page.Events {
			if e.Result.Private != nil {
				ids = append(ids, e.TxID)
			}
		}
		if page.Next == nil {
			break
		}
		q.After = page.Next
	}
	if !slices.Equal(local, ids) {
		return errPlanRows
	}
	if replaced {
		return indexapi.ErrChanged
	}
	return ctx.Err()
}
