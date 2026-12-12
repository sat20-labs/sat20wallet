package wallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"slices"

	"github.com/btcsuite/btcd/btcutil"
	btcwire "github.com/btcsuite/btcd/wire"
	"github.com/sat20-labs/xaplib/indexapi"
)

// XAPPrepareBTCTarget reserves an existing confirmed output owned by this
// account. When no suitable output exists and createSats is positive, it
// signs and broadcasts an ordinary self-payment after reserving its exact
// new outpoint. The return draft checks the target's confirmation separately.
// A broadcast error can return the reserved point so the caller can check
// whether the native transaction was submitted.
func (p *Manager) XAPPrepareBTCTarget(ctx context.Context, config XAPConfig, minSats, createSats, feeRate int64) (btcwire.OutPoint, error) {
	var zero btcwire.OutPoint
	if minSats < 0 || minSats > btcutil.MaxSatoshi || createSats < 0 || createSats > btcutil.MaxSatoshi ||
		createSats != 0 && createSats < minSats || feeRate < 0 {
		return zero, indexapi.ErrRequest
	}
	plan, err := p.xapBTCReturn(ctx, config, nil)
	if err != nil {
		return zero, err
	}
	wallet, err := p.xapWallet(plan.session)
	if err != nil {
		return zero, err
	}
	release, err := p.beginL1Send(wallet)
	if err != nil {
		return zero, err
	}
	defer release()
	p.l1SendMu.Lock()
	defer p.l1SendMu.Unlock()
	if err := p.checkXAPScope(plan.session); err != nil {
		return zero, err
	}
	coins, err := plan.l1.GetUtxosWithAddress(plan.address)
	if err != nil {
		return zero, err
	}
	excluded, err := plan.targetExclusions(ctx, coins)
	if err != nil {
		return zero, err
	}
	locked, err := plan.locker.GetLockedUtxoListV2()
	if err != nil {
		return zero, err
	}
	candidates := make([]string, 0, len(coins))
	for point, out := range coins {
		if out != nil && out.Value >= minSats && !locked[point] && !excluded[point] {
			candidates = append(candidates, point)
		}
	}
	slices.Sort(candidates)
	for _, point := range candidates {
		target, err := indexapi.ParseOutPoint(point)
		if err != nil {
			return zero, err
		}
		err = plan.confirmedTarget(ctx, target, coins[point])
		if errors.Is(err, indexapi.ErrNotReady) {
			continue
		}
		if err != nil {
			return zero, err
		}
		if err := p.lockXAPBTCTargets(plan, []string{point}); err != nil {
			return zero, err
		}
		return target, nil
	}
	if createSats == 0 {
		return zero, indexapi.ErrNotFound
	}
	if feeRate == 0 {
		feeRate = p.GetFeeRate()
	}
	tx, prev, _, err := p.BuildBatchSendTx_btc(plan.address, plan.address, createSats, 1, excluded, feeRate, nil, false)
	if err != nil {
		return zero, err
	}
	for _, in := range tx.TxIn {
		point := in.PreviousOutPoint.String()
		if coins[point] == nil || excluded[point] {
			return zero, indexapi.ErrChanged
		}
	}
	tx, err = SignTxWithWallet(wallet, tx, prev)
	if err != nil {
		return zero, err
	}
	if len(tx.TxOut) == 0 || tx.TxOut[0].Value != createSats {
		return zero, indexapi.ErrChanged
	}
	target := btcwire.OutPoint{Hash: tx.TxHash(), Index: 0}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if err := p.lockXAPBTCTargets(plan, []string{target.String()}); err != nil {
		return zero, err
	}
	host, err := p.BroadcastTx(tx)
	if err == nil && host != target.Hash.String() {
		err = indexapi.ErrChanged
	}
	return target, err
}

// Target selection and ordinary self-payments both require outpoints free of
// accepted or pending XAP. Read direct holdings and D3 claims at the same view.
func (plan *xapBTCReturnPlan) targetExclusions(ctx context.Context, coins map[string]*btcwire.TxOut) (map[string]bool, error) {
	points := make([]string, 0, len(coins))
	for point, coin := range coins {
		if coin != nil {
			points = append(points, point)
		}
	}
	slices.Sort(points)
	excluded := make(map[string]bool)
	q := indexapi.Query{Scope: indexapi.Live, ExpectedView: &plan.view}
	for batch := range slices.Chunk(points, indexapi.MaxItems) {
		rows, err := plan.session.client.SUTXOs(ctx, indexapi.IDsRequest{Query: q, IDs: batch})
		if err != nil {
			return nil, err
		}
		for _, row := range rows.Items {
			if row.Error == nil || row.Error.Code != indexapi.ErrNotFound.Code {
				excluded[row.ID] = true
			}
		}
		spent, err := plan.session.client.Spent(ctx, indexapi.SpentRequest{Query: q,
			Chain: uint32(plan.context.ExecChain[1]), IDs: batch, ResolveBTCD3: true})
		if err != nil {
			return nil, err
		}
		for _, row := range spent.Items {
			if row.Spent || row.RegistrationPending || len(row.BTCD3) != 0 {
				excluded[row.ID] = true
			}
		}
	}
	return excluded, nil
}

func (plan *xapBTCReturnPlan) confirmedTarget(ctx context.Context, target btcwire.OutPoint, coin *btcwire.TxOut) error {
	if coin == nil {
		return indexapi.ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	host := target.Hash.String()
	info, err := plan.l1.GetBitcoinTxStatus(host)
	if err != nil {
		return err
	}
	if info == nil || info.Error != "" || !info.Exists || !info.Confirmed || info.Confirmations <= 0 || info.BlockHeight < 0 {
		return indexapi.ErrNotReady
	}
	tip, ok := plan.view.Tip(uint32(plan.context.ExecChain[1]))
	if !ok || info.BlockHeight > tip.Height {
		return indexapi.ErrNotReady
	}
	block, err := plan.l1.GetBlockHash(int(info.BlockHeight))
	if err != nil {
		return err
	}
	if block == "" || block != info.BlockHash || info.TxID != host || info.BlockHeight == tip.Height && block != tip.Hash {
		return indexapi.ErrChanged
	}
	encoded, err := plan.l1.GetRawTxContext(ctx, host)
	if err != nil {
		return err
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return err
	}
	r := bytes.NewReader(raw)
	var tx btcwire.MsgTx
	if err := tx.Deserialize(r); err != nil {
		return err
	}
	if r.Len() != 0 || tx.TxHash() != target.Hash || uint64(target.Index) >= uint64(len(tx.TxOut)) {
		return indexapi.ErrChanged
	}
	actual := tx.TxOut[target.Index]
	if actual.Value != coin.Value || !bytes.Equal(actual.PkScript, coin.PkScript) {
		return indexapi.ErrChanged
	}
	return nil
}
