package wallet

import (
	"fmt"
	"testing"

	btcwire "github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	"github.com/stretchr/testify/require"
)

type luckyRewardRPC struct {
	IndexerRPCClient
	raw           string
	output        *TxOutput
	confirmations uint64
	ascend        *sindexer.AscendData
	spent         bool
	backing       *TxOutput
	blockHash     string
	rawByID       map[string]string
	rawErr        error
	outputs       map[string]*TxOutput
	ascends       map[string]*sindexer.AscendData
	ascendErrs    map[string]error
	ledger        []*sindexer.ChannelLedgerEntry
	ledgerErr     error
}

func (r *luckyRewardRPC) GetBlockHash(int) (string, error) {
	if r.blockHash != "" {
		return r.blockHash, nil
	}
	return fmt.Sprintf("%064x", 1), nil
}

func (r *luckyRewardRPC) GetRawTx(id string) (string, error) {
	if r.rawErr != nil {
		return "", r.rawErr
	}
	if r.rawByID != nil {
		if raw, ok := r.rawByID[id]; ok {
			return raw, nil
		}
		return "", fmt.Errorf("unknown transaction")
	}
	return r.raw, nil
}
func (r *luckyRewardRPC) GetTxOutput(point string) (*TxOutput, error) {
	if r.outputs != nil {
		if output := r.outputs[point]; output != nil {
			return output, nil
		}
		return nil, fmt.Errorf("unknown output %s", point)
	}
	if r.backing != nil && point == r.backing.OutPointStr {
		return r.backing, nil
	}
	if r.spent {
		return nil, fmt.Errorf("output already spent")
	}
	return r.output, nil
}
func (r *luckyRewardRPC) GetTxInfo(txid string) (*indexerwire.TxSimpleInfo, error) {
	hash, err := r.GetBlockHash(1)
	if err != nil {
		return nil, err
	}
	return &indexerwire.TxSimpleInfo{TxID: txid, BlockHash: hash, Confirmations: r.confirmations, BlockHeight: 1}, nil
}
func (r *luckyRewardRPC) GetAscendData(point string) (*sindexer.AscendData, error) {
	if err := r.ascendErrs[point]; err != nil {
		return nil, err
	}
	if r.ascends != nil {
		if ascend := r.ascends[point]; ascend != nil {
			return ascend, nil
		}
		return nil, indexer.ErrKeyNotFound
	}
	if r.ascend == nil {
		return nil, indexer.ErrKeyNotFound
	}
	return r.ascend, nil
}
func (r *luckyRewardRPC) GetExistingUtxos(points []string) ([]string, error) {
	if r.spent {
		return nil, nil
	}
	return points, nil
}
func (r *luckyRewardRPC) GetSyncHeight() int   { return 10 }
func (r *luckyRewardRPC) GetBestHeight() int64 { return 10 }
func (r *luckyRewardRPC) GetUtxosWithAddress(string) (map[string]*btcwire.TxOut, error) {
	if r.outputs != nil {
		result := make(map[string]*btcwire.TxOut)
		for point, out := range r.outputs {
			result[point] = &out.OutValue
		}
		return result, nil
	}
	if r.backing != nil {
		return map[string]*btcwire.TxOut{r.backing.OutPointStr: &r.backing.OutValue}, nil
	}
	if r.spent {
		return map[string]*btcwire.TxOut{}, nil
	}
	return map[string]*btcwire.TxOut{r.output.OutPointStr: &r.output.OutValue}, nil
}
func (r *luckyRewardRPC) GetChannelLedger(channel string) ([]*sindexer.ChannelLedgerEntry, error) {
	if r.ledgerErr != nil || r.ledger != nil {
		return r.ledger, r.ledgerErr
	}
	if r.ascend == nil {
		return nil, nil
	}
	return []*sindexer.ChannelLedgerEntry{{ChannelId: channel, Direction: "ascending", L2TxId: r.ascend.AnchorTxId, L1Outpoints: []string{r.ascend.FundingUtxo}, L2Height: 1, Value: r.ascend.Value, Assets: r.ascend.Assets}}, nil
}

func (r *luckyRewardRPC) GetChannelStateEvents(string) ([]*sindexer.ChannelStateEvent, error) {
	return nil, nil
}

func TestBTCLuckyRewardMaturity(t *testing.T) {
	for _, tc := range []struct {
		confirmations, maturity uint64
		mature                  bool
	}{
		{9, 10, false}, {10, 10, true}, {11, 10, true},
		{99, 100, false}, {100, 100, true}, {10, 0, false},
	} {
		err := CheckBTCLuckyMaturity(tc.confirmations, tc.maturity)
		require.Equal(t, tc.mature, err == nil, "%+v", tc)
	}
}
