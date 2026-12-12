package wallet

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"

	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

var errRGB11BulkUnsupported = errors.New("Bitcoin evidence batches are unsupported")

// Match the existing Indexer RPC limit. Calls remain optional for embedders
// providing the older scalar interface.
const rgb11BitcoinBatchLimit = 500

type rgb11BatchRequestFailure struct{ err error }

func (e *rgb11BatchRequestFailure) Error() string { return e.err.Error() }
func (e *rgb11BatchRequestFailure) Unwrap() error { return e.err }

// Only structurally verified batches can return these exact-row failures.
type rgb11UnavailableUTXORows struct {
	points map[string]error
	first  error
}

func (e *rgb11UnavailableUTXORows) Error() string { return e.first.Error() }
func (e *rgb11UnavailableUTXORows) Unwrap() error { return e.first }

type rgb11BitcoinBatchRPC interface {
	GetBitcoinUTXOStatuses([]string) (map[string]*indexerwire.BitcoinUTXOStatus, error)
	GetBitcoinTxStatuses([]string) (map[string]*indexerwire.BitcoinTxStatus, error)
	GetBitcoinRawTxs([]string) (map[string]*indexerwire.BitcoinRawTx, error)
	GetBitcoinOutspends([]string) (map[string]*indexerwire.BitcoinOutspend, error)
}

func (p *indexerBitcoinEvidenceProvider) bitcoinBatchRPC() (rgb11BitcoinBatchRPC, bool) {
	if p == nil {
		return nil, false
	}
	client := p.client
	if manager, ok := client.(*IndexerRPCClientMgr); ok {
		client = manager.getActiveIndexer()
	}
	batch, ok := client.(rgb11BitcoinBatchRPC)
	return batch, ok
}

// readRGB11Batch discards the entire result on malformed transport or
// identity (including missing, duplicate, null, or cross-chunk rows). A
// structurally valid result can still contain individual unavailable facts.
func readRGB11Batch[T any](keys []string, keyOf func(*T) string,
	fetch func([]string) ([]*T, error)) (map[string]*T, error) {
	ordered := make([]string, 0, len(keys))
	out := make(map[string]*T, len(keys))
	for _, key := range keys {
		if key == "" {
			return nil, fmt.Errorf("empty Bitcoin evidence key")
		}
		if _, seen := out[key]; !seen {
			out[key] = nil
			ordered = append(ordered, key)
		}
	}
	sort.Strings(ordered)
	for offset := 0; offset < len(ordered); offset += rgb11BitcoinBatchLimit {
		chunk := ordered[offset:min(offset+rgb11BitcoinBatchLimit, len(ordered))]
		items, err := fetch(chunk)
		if err != nil {
			var responseError *HTTPResponseError
			if errors.As(err, &responseError) &&
				(responseError.StatusCode == http.StatusNotFound ||
					responseError.StatusCode == http.StatusMethodNotAllowed ||
					responseError.StatusCode == http.StatusNotImplemented) {
				return nil, fmt.Errorf("%w: %v", errRGB11BulkUnsupported, err)
			}
			return nil, &rgb11BatchRequestFailure{err}
		}
		if len(items) != len(chunk) {
			return nil, fmt.Errorf("incomplete Bitcoin evidence batch: got %d rows, want %d", len(items), len(chunk))
		}
		for _, item := range items {
			if item == nil {
				return nil, fmt.Errorf("nil Bitcoin evidence batch row")
			}
			key := keyOf(item)
			pos := sort.SearchStrings(chunk, key)
			if pos == len(chunk) || chunk[pos] != key || out[key] != nil {
				return nil, fmt.Errorf("unexpected or duplicate Bitcoin evidence batch key %q", key)
			}
			out[key] = item
		}
	}
	return out, nil
}

func (p *IndexerClient) GetBitcoinUTXOStatuses(points []string) (map[string]*indexerwire.BitcoinUTXOStatus, error) {
	return p.bitcoinUTXOStatusesCtx(nil, points)
}

func (p *IndexerClient) bitcoinUTXOStatusesCtx(ctx context.Context, points []string) (map[string]*indexerwire.BitcoinUTXOStatus, error) {
	return readRGB11Batch(points, func(item *indexerwire.BitcoinUTXOStatus) string { return item.Outpoint },
		func(chunk []string) ([]*indexerwire.BitcoinUTXOStatus, error) {
			var result indexerwire.BitcoinUTXOStatusResp
			err := p.postBitcoinEvidenceCtx(ctx, "/v3/bitcoin/utxos/status", &indexerwire.BitcoinOutpointsReq{Outpoints: chunk}, &result)
			return result.Data, err
		})
}

func (p *IndexerClient) GetBitcoinTxStatuses(ids []string) (map[string]*indexerwire.BitcoinTxStatus, error) {
	return readRGB11Batch(ids, func(item *indexerwire.BitcoinTxStatus) string { return item.TxID },
		func(chunk []string) ([]*indexerwire.BitcoinTxStatus, error) {
			var result indexerwire.BitcoinTxStatusResp
			err := p.postBitcoinEvidence("/v3/bitcoin/tx/status/batch", &indexerwire.BitcoinTxIDsReq{TxIDs: chunk}, &result)
			return result.Data, err
		})
}

func (p *IndexerClient) GetBitcoinRawTxs(ids []string) (map[string]*indexerwire.BitcoinRawTx, error) {
	return readRGB11Batch(ids, func(item *indexerwire.BitcoinRawTx) string { return item.TxID },
		func(chunk []string) ([]*indexerwire.BitcoinRawTx, error) {
			var result indexerwire.BitcoinRawTxResp
			err := p.postBitcoinEvidence("/v3/bitcoin/rawtx/batch", &indexerwire.BitcoinTxIDsReq{TxIDs: chunk}, &result)
			return result.Data, err
		})
}

func (p *IndexerClient) GetBitcoinOutspends(points []string) (map[string]*indexerwire.BitcoinOutspend, error) {
	return readRGB11Batch(points, func(item *indexerwire.BitcoinOutspend) string { return item.Outpoint },
		func(chunk []string) ([]*indexerwire.BitcoinOutspend, error) {
			var result indexerwire.BitcoinOutspendsResp
			err := p.postBitcoinEvidence("/v3/bitcoin/outspends/batch", &indexerwire.BitcoinOutpointsReq{Outpoints: chunk}, &result)
			return result.Data, err
		})
}

func (p *IndexerClient) GetBitcoinTxEvidence(ids []string) (map[string]*indexerwire.BitcoinTxEvidence, error) {
	return readRGB11Batch(ids, func(item *indexerwire.BitcoinTxEvidence) string { return item.TxID },
		func(chunk []string) ([]*indexerwire.BitcoinTxEvidence, error) {
			var result indexerwire.BitcoinTxEvidenceResp
			err := p.postBitcoinEvidence("/v3/bitcoin/tx/evidence/batch", &indexerwire.BitcoinTxIDsReq{TxIDs: chunk}, &result)
			return result.Data, err
		})
}

// The fork path uses the already pinned source. A split or unavailable
// response cannot supply a different witness for the observed confirmation.
func (p *indexerBitcoinEvidenceProvider) readRGB11TxPair(id string) (*rgb11wallet.BitcoinTxStatus, []byte) {
	reader, ok := p.client.(interface {
		GetBitcoinTxEvidence([]string) (map[string]*indexerwire.BitcoinTxEvidence, error)
	})
	if !ok {
		return nil, nil
	}
	rows, err := reader.GetBitcoinTxEvidence([]string{id})
	row := rows[id]
	if err != nil || len(rows) != 1 || row == nil || row.Error != "" || row.TxID != id || !row.Exists {
		return nil, nil
	}
	raw, err := hex.DecodeString(row.RawTx)
	if err != nil || len(raw) == 0 {
		return nil, nil
	}
	return &rgb11wallet.BitcoinTxStatus{TxID: id, Confirmed: row.Confirmed, InMempool: row.InMempool,
		BlockHeight: row.BlockHeight, BlockHash: row.BlockHash, Confirmations: row.Confirmations}, raw
}

func (p *IndexerClient) GetBitcoinOutpointEvidence(points []string) (map[string]*indexerwire.BitcoinOutpointEvidence, error) {
	return readRGB11Batch(points, func(item *indexerwire.BitcoinOutpointEvidence) string { return item.Outpoint },
		func(chunk []string) ([]*indexerwire.BitcoinOutpointEvidence, error) {
			var result indexerwire.BitcoinOutpointEvidenceResp
			err := p.postBitcoinEvidence("/v3/bitcoin/outpoints/evidence/batch", &indexerwire.BitcoinOutpointsReq{Outpoints: chunk}, &result)
			return result.Data, err
		})
}

func decodeRGB11BatchUTXO(point string, status *indexerwire.BitcoinUTXOStatus) (stpRGBUTXOFact, error) {
	if status == nil || status.Outpoint != point {
		return stpRGBUTXOFact{}, fmt.Errorf("invalid Bitcoin UTXO evidence key %q", point)
	}
	if status.Error != "" {
		return stpRGBUTXOFact{err: fmt.Errorf("Bitcoin UTXO evidence unavailable for %s: %s", point, status.Error)}, nil
	}
	if status.Unspent && !status.Exists {
		return stpRGBUTXOFact{}, fmt.Errorf("inconsistent Bitcoin UTXO evidence for %s", point)
	}
	if !status.Unspent {
		return stpRGBUTXOFact{}, nil
	}
	pkScript, err := hex.DecodeString(status.PkScript)
	if err != nil || status.Value < 0 || status.Confirmations < 0 {
		return stpRGBUTXOFact{}, fmt.Errorf("invalid Bitcoin UTXO evidence for %s", point)
	}
	return stpRGBUTXOFact{value: &rgb11wallet.BitcoinUTXO{
		OutPoint: point, Value: status.Value, PkScript: pkScript, Confirmations: status.Confirmations,
	}}, nil
}

// GetUTXOs is the optional send recovery lookup. Positive siblings survive
// per-row service errors; an unavailable row is not an observation of absence.
// A malformed or incomplete batch has no usable rows.
func (p *indexerBitcoinEvidenceProvider) GetUTXOs(points []string) (map[string]*rgb11wallet.BitcoinUTXO, error) {
	return p.getUTXOsCtx(nil, points)
}

func (p *indexerBitcoinEvidenceProvider) getUTXOsCtx(ctx context.Context, points []string) (map[string]*rgb11wallet.BitcoinUTXO, error) {
	client, ok := p.bitcoinBatchRPC()
	if !ok {
		return nil, errRGB11BulkUnsupported
	}
	read := func(source rgb11BitcoinBatchRPC) (map[string]*indexerwire.BitcoinUTXOStatus, error) {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if supported, ok := source.(interface {
				bitcoinUTXOStatusesCtx(context.Context, []string) (map[string]*indexerwire.BitcoinUTXOStatus, error)
			}); ok {
				return supported.bitcoinUTXOStatusesCtx(ctx, points)
			}
		}
		return source.GetBitcoinUTXOStatuses(points)
	}
	items, err := read(client)
	// Ordinary send historically retries on a backend failover. Re-read
	// the whole list from its selected endpoint, never blend results. STP
	// instead uses the pinned client directly for all evidence batches.
	var requestErr *rgb11BatchRequestFailure
	if manager, unscoped := p.client.(*IndexerRPCClientMgr); unscoped &&
		errors.As(err, &requestErr) && shouldSwitchIndexer(requestErr.err) {
		if next := manager.selector(); next != nil {
			if bulk, supported := next.(rgb11BitcoinBatchRPC); supported {
				items, err = read(bulk)
			} else {
				return nil, errRGB11BulkUnsupported
			}
		}
	}
	if err != nil {
		return nil, err
	}
	out := make(map[string]*rgb11wallet.BitcoinUTXO, len(items))
	unavailable := &rgb11UnavailableUTXORows{points: make(map[string]error)}
	for _, point := range points {
		fact, err := decodeRGB11BatchUTXO(point, items[point])
		if err != nil {
			return nil, err
		}
		if fact.err != nil {
			unavailable.points[point] = fact.err
			if unavailable.first == nil {
				unavailable.first = fact.err
			}
			continue
		}
		out[point] = fact.value
	}
	if unavailable.first != nil {
		return out, unavailable
	}
	return out, nil
}
