package wallet

import (
	"errors"
	"fmt"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
)

// 同一合约的订单、来源索引、用户统计与运行进度共用一次提交。
// 只在持有合约锁时修改。失败时保留本次写集，下次扫块前先重试提交。
type orderWrites struct {
	rollbackErr error
	values      map[string]any
	raw         map[string][]byte
	deposits    []*InvokeItem
}

func (p *ContractRuntimeBase) beginOrders() {
	p.writes = &orderWrites{values: make(map[string]any), raw: make(map[string][]byte)}
}

func (p *ContractRuntimeBase) writeOrder(item *InvokeItem) {
	if p.writes == nil {
		if err := SaveContractInvokeHistoryItem(p.db, p.URL(), item); err != nil {
			Log.Errorf("save order %d: %v", item.Id, err)
		}
		return
	}
	p.writes.values[GetContractInvokeHistoryKey(p.URL(), item.GetKey())] = item
	p.writes.raw[GetContractInvokeHistoryKey2(p.URL(), item.InUtxo)] = []byte(item.GetKey())
}

func (p *ContractRuntimeBase) writeTrader(trader InvokerStatus) {
	if p.writes == nil {
		if err := saveContractInvokerStatus(p.db, p.URL(), trader); err != nil {
			Log.Errorf("save trader: %v", err)
		}
		return
	}
	p.writes.values[GetContractInvokerStatusKey(p.URL(), trader.GetKey())] = trader
}

func (p *ContractRuntimeBase) flushOrders() error {
	w := p.writes
	if w == nil {
		return nil
	}
	// 回滚未完成时内存索引尚未重建，不能把中间态当作一次完整提交。
	if w.rollbackErr != nil {
		return w.rollbackErr
	}
	if len(w.values) == 0 && len(w.raw) == 0 {
		p.writes = nil
		return nil
	}
	if len(w.deposits) != 0 {
		p.CheckPoint = p.InvokeCount
		p.AssetMerkleRoot = p.CurrAssetMerkleRoot
	}
	appender, ok := p.stp.(rgb11ContractStateAppender)
	if !ok {
		return fmt.Errorf("contract state transaction unavailable")
	}
	batch, err := NewAtomicWriteBatch(p.db)
	if err != nil {
		return err
	}
	defer batch.Close()
	w.values[GetContractRuntimeKey(p.URL())] = p.runtime
	for k, v := range w.values {
		buf, err := EncodeToBytes(v)
		if err != nil {
			return err
		}
		if err = batch.Put([]byte(k), buf); err != nil {
			return err
		}
	}
	for k, v := range w.raw {
		if v == nil {
			err = batch.Delete([]byte(k))
		} else {
			err = batch.Put([]byte(k), v)
		}
		if err != nil {
			return err
		}
	}
	if err = appender.AppendContractState(batch, p.resv, p.runtime); err != nil {
		return err
	}
	if err = batch.Flush(); err != nil {
		return err
	}
	if len(w.deposits) > 0 {
		locker := p.stp.GetWalletMgr().utxoLockerL1
		locks, err := locker.lockedUtxoSnapshot(false)
		if err != nil {
			return err
		}
		for _, item := range w.deposits {
			if row := locks[item.InUtxo]; row != nil && row.Reason == common.UtxoLockContractDeposit {
				if err := locker.UnlockUtxo(item.InUtxo); err != nil {
					return fmt.Errorf("unlock deposit %s: %w", item.InUtxo, err)
				}
			}
		}
	}
	p.writes = nil
	return nil
}

// 重启后已完成的订单不在 history 中。按原始输入查持久索引，不能用新编号覆盖它。
func (p *ContractRuntimeBase) checkOrderSource(tx *InvokeTx_SatsNet, height int) error {
	point := fmt.Sprintf("%s:%d", tx.Tx.TxID(), tx.InvokeVout)
	key, err := p.db.Read([]byte(GetContractInvokeHistoryKey2(p.URL(), point)))
	if errors.Is(err, indexer.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	row, err := loadContractInvokeHistoryItem(p.db, p.URL(), string(key))
	if err != nil {
		return err
	}
	if row == nil || !row.FromSatsNet() || row.GetInvokeUtxo() != point || row.GetKey() != string(key) ||
		row.GetId() < 0 || row.GetId() >= p.InvokeCount || row.GetInvokeUtxoId() != indexer.ToUtxoId(height, tx.TxIndex, tx.InvokeVout) {
		return fmt.Errorf("conflicting persisted order for %s at %d", point, height)
	}
	tx.Handled = true
	return nil
}
