package wallet

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

// Bitcoin consensus/network is the one controlled boundary. RGB11
// validation and transaction construction/signatures are not replaced.
type coreE2EChain struct {
	mu          sync.Mutex
	genesisHash string // Captured with the controlled chain, not the later UI selection.
	sequence    int
	outputs     map[string]*TxOutput
	raw         map[string][]byte
	status      map[string]rgb11wallet.BitcoinTxStatus
	spent       map[string]string
	broadcasts  int
	tipError    error // Controlled indexer outage for the existing lifecycle E2E.
	// Optional test observation only; the real backend validation is unchanged.
	observeBroadcast func([]byte)
	tipHash          string
	probePoint       string
	pointReads       int
}

func newCoreE2EChain() *coreE2EChain {
	return &coreE2EChain{genesisHash: GetChainParam().GenesisHash.String(), outputs: map[string]*TxOutput{}, raw: map[string][]byte{}, status: map[string]rgb11wallet.BitcoinTxStatus{}, spent: map[string]string{}}
}
func (c *coreE2EChain) GetGenesisHash() (string, error) { return c.genesisHash, nil }
func (c *coreE2EChain) fund(t *testing.T, address string, count int) {
	t.Helper()
	script, err := AddrToPkScript(address, GetChainParam())
	coreRequire(t, "fund controlled Bitcoin output", err)
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := 0; i < count; i++ {
		c.sequence++
		tx := wire.NewMsgTx(2)
		tx.AddTxIn(wire.NewTxIn(&wire.OutPoint{Index: 0xffffffff}, []byte(fmt.Sprintf("core-e2e-%d", c.sequence)), nil))
		tx.AddTxOut(wire.NewTxOut(100000, script))
		var raw bytes.Buffer
		coreRequire(t, "serialize controlled funding", tx.Serialize(&raw))
		id := tx.TxID()
		point := id + ":0"
		output := indexer.NewTxOutput(100000)
		output.UtxoId = indexer.ToUtxoId(95, int(c.sequence), 0)
		output.OutPointStr = point
		output.OutValue.PkScript = append([]byte(nil), script...)
		c.outputs[point] = output
		c.raw[id] = raw.Bytes()
		c.status[id] = rgb11wallet.BitcoinTxStatus{TxID: id, Confirmed: true, Confirmations: 6}
	}
}
func (c *coreE2EChain) GetUTXO(point string) (*rgb11wallet.BitcoinUTXO, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if point == c.probePoint {
		c.pointReads++
	}
	id := strings.Split(point, ":")[0]
	output := c.outputs[point]
	if output == nil {
		if status, known := c.status[id]; known && !status.Confirmed && !status.InMempool {
			// The controlled reorg explicitly proved this witness/output absent.
			// Other missing points remain unknown evidence, not known absence.
			return nil, nil
		}
		return nil, fmt.Errorf("controlled UTXO not found")
	}
	return &rgb11wallet.BitcoinUTXO{OutPoint: point, Value: output.OutValue.Value, PkScript: append([]byte(nil), output.OutValue.PkScript...), Confirmations: c.status[id].Confirmations}, nil
}
func (c *coreE2EChain) GetRawTx(id string) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.HasPrefix(c.probePoint, id+":") {
		c.pointReads++
	}
	value := c.raw[id]
	if len(value) == 0 {
		return nil, fmt.Errorf("controlled transaction not found")
	}
	return append([]byte(nil), value...), nil
}
func (c *coreE2EChain) GetTxStatus(id string) (*rgb11wallet.BitcoinTxStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if strings.HasPrefix(c.probePoint, id+":") {
		c.pointReads++
	}
	value, ok := c.status[id]
	if !ok {
		value = rgb11wallet.BitcoinTxStatus{TxID: id}
	}
	return &value, nil
}
func (c *coreE2EChain) GetOutspend(point string) (*rgb11wallet.BitcoinOutspend, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if point == c.probePoint {
		c.pointReads++
	}
	spender := c.spent[point]
	outspend := &rgb11wallet.BitcoinOutspend{Spent: spender != ""}
	// The real indexer exposes spender identity only while it is in mempool.
	// Keep the complete spent ledger internally for double-spend validation.
	if status := c.status[spender]; status.InMempool && !status.Confirmed {
		outspend.SpendingTx = spender
	}
	return outspend, nil
}
func (c *coreE2EChain) GetTip() (*rgb11wallet.BitcoinTip, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tipError != nil {
		return nil, c.tipError
	}
	hash := c.tipHash
	if hash == "" {
		hash = strings.Repeat("1", 64)
	}
	return &rgb11wallet.BitcoinTip{Height: 100, BlockHash: hash}, nil
}
func (c *coreE2EChain) Broadcast(raw []byte) (string, error) {
	tx := wire.NewMsgTx(2)
	if err := tx.Deserialize(bytes.NewReader(raw)); err != nil {
		return "", err
	}
	c.mu.Lock()
	observe := c.observeBroadcast
	c.mu.Unlock()
	if observe != nil {
		observe(raw)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.broadcasts++
	id := tx.TxID()
	if len(c.raw[id]) != 0 {
		return id, nil
	}
	prev := make(map[wire.OutPoint]*wire.TxOut)
	var input, output int64
	for _, in := range tx.TxIn {
		point := in.PreviousOutPoint.String()
		value := c.outputs[point]
		if value == nil || c.spent[point] != "" {
			return "", fmt.Errorf("controlled input missing or spent")
		}
		v := value.OutValue
		prev[in.PreviousOutPoint] = &v
		input += v.Value
	}
	for _, out := range tx.TxOut {
		if out.Value < 0 {
			return "", fmt.Errorf("negative output")
		}
		output += out.Value
	}
	if output > input {
		return "", fmt.Errorf("Bitcoin value was created")
	}
	if err := VerifySignedTx(tx, txscript.NewMultiPrevOutFetcher(prev)); err != nil {
		return "", fmt.Errorf("verify actual Bitcoin signatures: %w", err)
	}
	c.raw[id] = append([]byte(nil), raw...)
	c.status[id] = rgb11wallet.BitcoinTxStatus{TxID: id, InMempool: true}
	for _, in := range tx.TxIn {
		c.spent[in.PreviousOutPoint.String()] = id
	}
	for i, out := range tx.TxOut {
		point := fmt.Sprintf("%s:%d", id, i)
		value := indexer.NewTxOutput(out.Value)
		value.OutPointStr = point
		value.OutValue.PkScript = append([]byte(nil), out.PkScript...)
		c.outputs[point] = value
	}
	return id, nil
}
func (c *coreE2EChain) confirm(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status[id] = rgb11wallet.BitcoinTxStatus{TxID: id, Confirmed: true, Confirmations: 6}
	// Mirror the confirmed transaction in the indexer view, not just in the
	// transaction status response. Mint input selection reads both views.
	c.sequence++
	for point, output := range c.outputs {
		outpoint, err := wire.NewOutPointFromString(point)
		if err == nil && outpoint.Hash.String() == id {
			output.UtxoId = indexer.ToUtxoId(95, c.sequence, int(outpoint.Index))
		}
	}
}
func (c *coreE2EChain) broadcastCount() int { c.mu.Lock(); defer c.mu.Unlock(); return c.broadcasts }

type coreE2EL1Indexer struct {
	IndexerRPCClient
	chain *coreE2EChain
}

func (p *coreE2EL1Indexer) GetTxOutput(point string) (*TxOutput, error) {
	p.chain.mu.Lock()
	defer p.chain.mu.Unlock()
	if value := p.chain.outputs[point]; value != nil {
		return value.Clone(), nil
	}
	return nil, fmt.Errorf("controlled indexer output missing")
}
func (p *coreE2EL1Indexer) GetUtxoListWithTicker(address string, _ *indexer.AssetName) []*indexerwire.TxOutputInfo {
	script, err := AddrToPkScript(address, GetChainParam())
	if err != nil {
		return nil
	}
	p.chain.mu.Lock()
	defer p.chain.mu.Unlock()
	var result []*indexerwire.TxOutputInfo
	for point, value := range p.chain.outputs {
		if p.chain.spent[point] == "" && bytes.Equal(value.OutValue.PkScript, script) {
			result = append(result, &indexerwire.TxOutputInfo{OutPoint: point, Value: value.OutValue.Value, PkScript: append([]byte(nil), script...)})
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].OutPoint < result[j].OutPoint })
	return result
}
func (*coreE2EL1Indexer) GetSyncHeight() int { return 100 }

func (p *coreE2EL1Indexer) GetBlockHash(height int) (string, error) {
	if height == 0 {
		return p.chain.GetGenesisHash()
	}
	tip, err := p.chain.GetTip()
	if err != nil {
		return "", err
	}
	if height < 0 || int64(height) > int64(tip.Height) {
		return "", fmt.Errorf("controlled Bitcoin height out of range: %d", height)
	}
	if int64(height) == int64(tip.Height) {
		return tip.BlockHash, nil
	}
	return fmt.Sprintf("%064x", height), nil
}

// This endpoint is used only during the physical database reopen's cold
// check. The real adapter pins its batch to the same source as the tip.
type coreColdL1Indexer struct {
	*coreE2EL1Indexer
	batches atomic.Int32
}

func (*coreColdL1Indexer) Host() string { return "core-e2e-cold-bitcoin" }

func (p *coreColdL1Indexer) Ping() error {
	_, err := p.chain.GetTip()
	return err
}

func (p *coreColdL1Indexer) GetBitcoinUTXOStatuses(points []string) (map[string]*indexerwire.BitcoinUTXOStatus, error) {
	p.batches.Add(1)
	p.chain.mu.Lock()
	defer p.chain.mu.Unlock()
	rows := make(map[string]*indexerwire.BitcoinUTXOStatus, len(points))
	for _, point := range points {
		rows[point] = p.utxoStatusLocked(point)
	}
	return rows, nil
}

// Only a transaction explicitly removed by the fixture proves absence.
// Unknown or missing rows for active transactions are not spend evidence.
func (p *coreColdL1Indexer) utxoStatusLocked(point string) *indexerwire.BitcoinUTXOStatus {
	row := &indexerwire.BitcoinUTXOStatus{Outpoint: point}
	outpoint, err := wire.NewOutPointFromString(point)
	if err != nil {
		row.Error = "invalid controlled Bitcoin outpoint"
		return row
	}
	status, known := p.chain.status[outpoint.Hash.String()]
	if known && !status.Confirmed && !status.InMempool {
		return row
	}
	output := p.chain.outputs[point]
	if !known || output == nil {
		row.Error = "controlled Bitcoin output unavailable"
		return row
	}
	row.Exists = true
	row.Unspent = p.chain.spent[point] == ""
	row.Value = output.OutValue.Value
	row.PkScript = hex.EncodeToString(output.OutValue.PkScript)
	row.Confirmations = status.Confirmations
	row.BlockHash = status.BlockHash
	return row
}

func (p *coreColdL1Indexer) GetBitcoinUTXOStatus(point string) (*indexerwire.BitcoinUTXOStatus, error) {
	p.chain.mu.Lock()
	defer p.chain.mu.Unlock()
	row := p.utxoStatusLocked(point)
	if row.Error != "" {
		return nil, errors.New(row.Error)
	}
	return row, nil
}

func (p *coreColdL1Indexer) GetBitcoinRawTx(id string) (*indexerwire.BitcoinRawTx, error) {
	raw, err := p.chain.GetRawTx(id)
	if err != nil {
		return nil, err
	}
	return &indexerwire.BitcoinRawTx{TxID: id, RawTx: hex.EncodeToString(raw)}, nil
}

func (p *coreColdL1Indexer) GetBitcoinTxStatus(id string) (*indexerwire.BitcoinTxStatus, error) {
	status, err := p.chain.GetTxStatus(id)
	if err != nil {
		return nil, err
	}
	return &indexerwire.BitcoinTxStatus{TxID: id, Exists: status.Confirmed || status.InMempool,
		InMempool: status.InMempool, Confirmed: status.Confirmed, BlockHeight: status.BlockHeight,
		BlockHash: status.BlockHash, Confirmations: status.Confirmations}, nil
}

func (p *coreColdL1Indexer) GetBitcoinOutspend(point string) (*indexerwire.BitcoinOutspend, error) {
	p.chain.mu.Lock()
	defer p.chain.mu.Unlock()
	row := p.utxoStatusLocked(point)
	if row.Error != "" {
		return nil, errors.New(row.Error)
	}
	spend := &indexerwire.BitcoinOutspend{Outpoint: point, Exists: row.Exists, Spent: row.Exists && !row.Unspent}
	if spender := p.chain.spent[point]; spend.Spent && p.chain.status[spender].InMempool {
		spend.SpendingTx = spender
	}
	return spend, nil
}

func (p *coreColdL1Indexer) GetBitcoinTip() (*indexerwire.BitcoinTip, error) {
	tip, err := p.chain.GetTip()
	if err != nil {
		return nil, err
	}
	return &indexerwire.BitcoinTip{Height: tip.Height, BlockHash: tip.BlockHash}, nil
}

func (p *coreColdL1Indexer) BroadcastBitcoinTx(raw []byte) (string, error) {
	return p.chain.Broadcast(raw)
}

func (*coreColdL1Indexer) GetBitcoinTxStatuses([]string) (map[string]*indexerwire.BitcoinTxStatus, error) {
	return nil, errRGB11BulkUnsupported
}

func (*coreColdL1Indexer) GetBitcoinRawTxs([]string) (map[string]*indexerwire.BitcoinRawTx, error) {
	return nil, errRGB11BulkUnsupported
}

func (*coreColdL1Indexer) GetBitcoinOutspends([]string) (map[string]*indexerwire.BitcoinOutspend, error) {
	return nil, errRGB11BulkUnsupported
}
