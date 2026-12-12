package wallet

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

var errSTPRGBPlanningOnly = errors.New("RGB query planning cannot establish Bitcoin facts")

// This resolver is used only to enumerate dependencies from embedded proofs.
// The RPC source is not consulted. All witness lookups record a dependency
// and return unavailable; RGB core can read the embedded prepared material.
// No planner result, including local chain configuration, is proof of a fact.
type stpRGBPlanningEvidence struct {
	genesis  string
	witness  map[string]bool
	material *stpRGBReservationEvidence
}

func (r *stpRGBPlanningEvidence) GetGenesisHash() (string, error) { return r.genesis, nil }
func (r *stpRGBPlanningEvidence) GetRawTx(id string) ([]byte, error) {
	r.witness[id] = true
	if r.material != nil {
		if raw := r.material.rawTxs[id]; raw.err == nil && len(raw.raw) != 0 {
			return bytes.Clone(raw.raw), nil
		}
	}
	return nil, errSTPRGBPlanningOnly
}
func (r *stpRGBPlanningEvidence) GetTxStatus(id string) (*rgb11wallet.BitcoinTxStatus, error) {
	if r.material != nil {
		if fact := r.material.statuses[id]; fact.err == nil && fact.value != nil {
			status := *fact.value
			return &status, nil
		}
	}
	return nil, errSTPRGBPlanningOnly
}
func (*stpRGBPlanningEvidence) GetOutspend(string) (*rgb11wallet.BitcoinOutspend, error) {
	return nil, errSTPRGBPlanningOnly
}
func (*stpRGBPlanningEvidence) GetUTXO(string) (*rgb11wallet.BitcoinUTXO, error) {
	return nil, errSTPRGBPlanningOnly
}
func (*stpRGBPlanningEvidence) GetTip() (*rgb11wallet.BitcoinTip, error) {
	return nil, errSTPRGBPlanningOnly
}
func (*stpRGBPlanningEvidence) Broadcast([]byte) (string, error) {
	return "", errSTPRGBPlanningOnly
}

// querySTPRGBEvidenceBatch returns used=false only when planning needs the
// legacy resolver (for example a txid-only witness) or the endpoint does not
// support batching. This phase does not mutate business state. Wrong-chain,
// incomplete and malformed responses never get a second chance via scalar RPC.
func querySTPRGBEvidenceBatch(f *stpRGBReservationEvidence, materials []stpRGBMaterial, sources []string,
	batch rgb11BitcoinBatchRPC, genesis string) (used bool, err error) {
	planner := &stpRGBPlanningEvidence{
		genesis: genesis, witness: make(map[string]bool),
	}
	keys, err := stpRGBDiscoverEvidence(materials, sources, planner, nil)
	if err != nil {
		return false, nil
	}
	// Capture every lookup made by RGB core, not just the witnesses
	// retained in the SDK report's selected allocation/consumer graph.
	maps.Copy(keys.txids, planner.witness)
	for id := range keys.txids {
		_, hasRaw := f.rawTxs[id]
		_, hasStatus := f.statuses[id]
		if hasRaw && hasStatus {
			delete(keys.txids, id)
		}
	}
	for point := range keys.points {
		_, hasSpend := f.outspends[point]
		_, hasUTXO := f.utxos[point]
		if hasSpend && hasUTXO {
			delete(keys.points, point)
		}
	}
	points := slices.Sorted(maps.Keys(keys.points))
	ids := slices.Sorted(maps.Keys(keys.txids))
	err = fillSTPRGBEvidenceBatch(f, batch, points, ids, genesis)
	if errors.Is(err, errRGB11BulkUnsupported) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	return true, verifySTPRGBEvidence(f, materials, sources, true)
}

type stpRGBBatchRows struct {
	raw       map[string]*indexerwire.BitcoinRawTx
	statuses  map[string]*indexerwire.BitcoinTxStatus
	outspends map[string]*indexerwire.BitcoinOutspend
	utxos     map[string]*indexerwire.BitcoinUTXOStatus
}

// The combined endpoints are optional. Older indexers and embedded clients
// retain the separate lanes, but malformed combined evidence is never retried.
type stpRGBCombinedBatchRPC interface {
	GetBitcoinTxEvidence([]string) (map[string]*indexerwire.BitcoinTxEvidence, error)
	GetBitcoinOutpointEvidence([]string) (map[string]*indexerwire.BitcoinOutpointEvidence, error)
}

func (r *stpRGBBatchRows) fillCombined(batch stpRGBCombinedBatchRPC, ids, points []string) error {
	var txErr, pointErr error
	var waves sync.WaitGroup
	if len(ids) > 0 {
		runSTPRGBBatchLane(&waves, func() {
			var items map[string]*indexerwire.BitcoinTxEvidence
			items, txErr = batch.GetBitcoinTxEvidence(ids)
			if txErr != nil {
				return
			}
			r.raw = make(map[string]*indexerwire.BitcoinRawTx, len(items))
			r.statuses = make(map[string]*indexerwire.BitcoinTxStatus, len(items))
			for id, item := range items {
				if item == nil {
					txErr = fmt.Errorf("missing combined Bitcoin transaction row for %s", id)
					return
				}
				raw := &indexerwire.BitcoinRawTx{TxID: item.TxID, RawTx: item.RawTx}
				if item.RawTx == "" {
					raw.Error = item.Error
				}
				r.raw[id], r.statuses[id] = raw, &item.BitcoinTxStatus
			}
		})
	}
	if len(points) > 0 {
		runSTPRGBBatchLane(&waves, func() {
			var items map[string]*indexerwire.BitcoinOutpointEvidence
			items, pointErr = batch.GetBitcoinOutpointEvidence(points)
			if pointErr != nil {
				return
			}
			r.utxos = make(map[string]*indexerwire.BitcoinUTXOStatus, len(items))
			r.outspends = make(map[string]*indexerwire.BitcoinOutspend, len(items))
			for point, item := range items {
				if item == nil {
					pointErr = fmt.Errorf("missing combined Bitcoin outpoint row for %s", point)
					return
				}
				outspend := &indexerwire.BitcoinOutspend{
					Outpoint: item.Outpoint, Exists: item.Exists, Spent: item.Exists && !item.Unspent,
					SpendingTx: item.SpendingTx, Error: item.Error,
				}
				if !outspend.Spent && (item.SpendingTx != "" || item.SpendError != "") ||
					item.SpendingTx != "" && (item.Error != "" || item.SpendError != "") {
					pointErr = fmt.Errorf("contradictory combined Bitcoin outpoint evidence for %s", point)
					return
				}
				if outspend.Error == "" {
					outspend.Error = item.SpendError
				}
				r.utxos[point], r.outspends[point] = &item.BitcoinUTXOStatus, outspend
			}
		})
	}
	waves.Wait()
	err := stpRGBBatchErrors(txErr, pointErr)
	if errors.Is(err, errRGB11BulkUnsupported) &&
		(len(ids) > 0 && txErr == nil || len(points) > 0 && pointErr == nil) {
		return fmt.Errorf("indexer only supports one combined Bitcoin evidence route")
	}
	return err
}

func runSTPRGBBatchLane(waves *sync.WaitGroup, read func()) {
	waves.Add(1)
	go func() {
		defer waves.Done()
		read()
	}()
}

func stpRGBBatchErrors(errs ...error) error {
	var unsupported bool
	for _, err := range errs {
		if err != nil && !errors.Is(err, errRGB11BulkUnsupported) {
			return err
		}
		unsupported = unsupported || err != nil
	}
	if unsupported {
		return errRGB11BulkUnsupported
	}
	return nil
}

func readSTPRGBEvidenceBatch(batch rgb11BitcoinBatchRPC, points, ids []string) (stpRGBBatchRows, error) {
	var rows stpRGBBatchRows
	if combined, ok := batch.(stpRGBCombinedBatchRPC); ok {
		if err := rows.fillCombined(combined, ids, points); !errors.Is(err, errRGB11BulkUnsupported) {
			return rows, err
		}
		// Fetch both sets again through the old API; do not mix generations.
		rows = stpRGBBatchRows{}
	}
	var rawErr, statusErr, outspendErr, utxoErr error
	var waves sync.WaitGroup
	if len(ids) != 0 {
		runSTPRGBBatchLane(&waves, func() { rows.raw, rawErr = batch.GetBitcoinRawTxs(ids) })
		runSTPRGBBatchLane(&waves, func() { rows.statuses, statusErr = batch.GetBitcoinTxStatuses(ids) })
	}
	if len(points) != 0 {
		runSTPRGBBatchLane(&waves, func() { rows.outspends, outspendErr = batch.GetBitcoinOutspends(points) })
		runSTPRGBBatchLane(&waves, func() { rows.utxos, utxoErr = batch.GetBitcoinUTXOStatuses(points) })
	}
	waves.Wait()
	return rows, stpRGBBatchErrors(rawErr, statusErr, outspendErr, utxoErr)
}

func fillSTPRGBEvidenceBatch(f *stpRGBReservationEvidence, batch rgb11BitcoinBatchRPC,
	points, ids []string, genesis string) error {
	rows, err := readSTPRGBEvidenceBatch(batch, points, ids)
	if err != nil {
		return err
	}
	if len(rows.raw) != len(ids) || len(rows.statuses) != len(ids) ||
		len(rows.outspends) != len(points) || len(rows.utxos) != len(points) {
		return fmt.Errorf("%w: incomplete Bitcoin batch", errSTPRGBEvidenceMissing)
	}
	rawFacts := make(map[string]stpRGBRawFact, len(ids))
	statusFacts := make(map[string]stpRGBStatusFact, len(ids))
	outspendFacts := make(map[string]stpRGBOutspendFact, len(points))
	utxoFacts := make(map[string]stpRGBUTXOFact, len(points))
	for _, id := range ids {
		raw, err := decodeSTPRGBBatchRaw(id, rows.raw[id])
		if err != nil {
			return err
		}
		status, err := decodeSTPRGBBatchStatus(id, rows.statuses[id])
		if err != nil {
			return err
		}
		if status.value != nil && (status.value.Confirmed || status.value.InMempool) && raw.err != nil {
			return fmt.Errorf("%w: observed transaction %s has no raw evidence", errSTPRGBEvidenceMissing, id)
		}
		rawFacts[id], statusFacts[id] = raw, status
	}
	for _, point := range points {
		outspend, err := decodeSTPRGBBatchOutspend(point, rows.outspends[point])
		if err != nil {
			return err
		}
		utxo, err := decodeRGB11BatchUTXO(point, rows.utxos[point])
		if err != nil {
			return err
		}
		// Separate RPC lanes can observe a spend in between reads. Never
		// present contradictory positive facts as one usable reservation.
		if outspend.err == nil && outspend.value != nil && utxo.err == nil &&
			outspend.value.Spent == (utxo.value != nil) {
			return fmt.Errorf("%w: contradictory Bitcoin observation for %s", errSTPRGBEvidenceMissing, point)
		}
		outspendFacts[point], utxoFacts[point] = outspend, utxo
	}
	maps.Copy(f.rawTxs, rawFacts)
	maps.Copy(f.statuses, statusFacts)
	maps.Copy(f.outspends, outspendFacts)
	maps.Copy(f.utxos, utxoFacts)
	f.genesisHash = genesis
	return nil
}

func decodeSTPRGBBatchRaw(id string, item *indexerwire.BitcoinRawTx) (stpRGBRawFact, error) {
	if item == nil || item.TxID != id {
		return stpRGBRawFact{}, fmt.Errorf("invalid Bitcoin raw evidence key %q", id)
	}
	if item.Error != "" {
		if item.RawTx != "" {
			return stpRGBRawFact{}, fmt.Errorf("contradictory Bitcoin raw evidence for %s", id)
		}
		return stpRGBRawFact{err: errors.New(item.Error)}, nil
	}
	raw, err := hex.DecodeString(item.RawTx)
	reader := bytes.NewReader(raw)
	tx := wire.NewMsgTx(wire.TxVersion)
	if err != nil || tx.Deserialize(reader) != nil || reader.Len() != 0 || tx.TxID() != id {
		return stpRGBRawFact{}, fmt.Errorf("invalid Bitcoin raw evidence for %s", id)
	}
	return stpRGBRawFact{raw: raw}, nil
}

func decodeSTPRGBBatchStatus(id string, item *indexerwire.BitcoinTxStatus) (stpRGBStatusFact, error) {
	if item == nil || item.TxID != id {
		return stpRGBStatusFact{}, fmt.Errorf("invalid Bitcoin transaction status key %q", id)
	}
	if item.Error != "" {
		// An observed transaction with a partial or failed metadata fetch
		// (such as a mined transaction whose header was not retrieved) may
		// not be downgraded to a locally Prepared witness.
		if item.Exists || item.Confirmed || item.InMempool || item.Confirmations != 0 || item.BlockHash != "" {
			return stpRGBStatusFact{}, fmt.Errorf("incomplete observed Bitcoin transaction status for %s: %s", id, item.Error)
		}
		// The wire uses this same error field for a missing transaction
		// and transport failure. Do not treat either as proven absence.
		return stpRGBStatusFact{err: errors.New(item.Error)}, nil
	}
	if item.Confirmed {
		if !item.Exists || item.InMempool || item.BlockHeight < 0 ||
			item.Confirmations <= 0 || !validSTPRGBBatchHash(item.BlockHash) {
			return stpRGBStatusFact{}, fmt.Errorf("invalid confirmed Bitcoin status for %s", id)
		}
	} else if item.InMempool {
		if !item.Exists || item.Confirmations != 0 || item.BlockHash != "" {
			return stpRGBStatusFact{}, fmt.Errorf("invalid pending Bitcoin status for %s", id)
		}
	} else {
		if item.Exists || item.Confirmations != 0 || item.BlockHash != "" {
			return stpRGBStatusFact{}, fmt.Errorf("inconsistent Bitcoin transaction status for %s", id)
		}
		return stpRGBStatusFact{err: fmt.Errorf("Bitcoin transaction %s was not observed", id)}, nil
	}
	return stpRGBStatusFact{value: &rgb11wallet.BitcoinTxStatus{
		TxID: id, InMempool: item.InMempool, Confirmed: item.Confirmed,
		BlockHeight: item.BlockHeight, BlockHash: item.BlockHash, Confirmations: item.Confirmations,
	}}, nil
}

func decodeSTPRGBBatchOutspend(point string, item *indexerwire.BitcoinOutspend) (stpRGBOutspendFact, error) {
	if item == nil || item.Outpoint != point {
		return stpRGBOutspendFact{}, fmt.Errorf("invalid Bitcoin outspend key %q", point)
	}
	if item.Error != "" {
		return stpRGBOutspendFact{err: errors.New(item.Error)}, nil
	}
	if item.Spent && !item.Exists || item.SpendingTx != "" && (!item.Spent || !validSTPRGBBatchHash(item.SpendingTx)) {
		return stpRGBOutspendFact{}, fmt.Errorf("invalid Bitcoin outspend evidence for %s", point)
	}
	if !item.Exists {
		return stpRGBOutspendFact{err: fmt.Errorf("Bitcoin outpoint %s does not exist", point)}, nil
	}
	return stpRGBOutspendFact{value: &rgb11wallet.BitcoinOutspend{
		Spent: item.Spent, SpendingTx: item.SpendingTx, Vin: item.Vin,
	}}, nil
}

func validSTPRGBBatchHash(id string) bool {
	hash, err := chainhash.NewHashFromStr(id)
	return err == nil && hash.String() == id
}
