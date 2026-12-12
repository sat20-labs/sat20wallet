package wallet

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/btcsuite/btcd/wire"
	indexerwire "github.com/sat20-labs/indexer/rpcserver/wire"
	"github.com/sat20-labs/rgb11/seals"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
)

type rgbSpliceBatchTestHTTP struct {
	HttpClient
	observed *stpRGBReservationEvidence
	mu       sync.Mutex
	calls    map[string]int
	scenario string
}

func (h *rgbSpliceBatchTestHTTP) SendPostRequest(url *URL, body []byte) ([]byte, error) {
	h.mu.Lock()
	h.calls[url.Path]++
	h.mu.Unlock()
	return h.fixtureResponse(url.Path, body)
}

func (h *rgbSpliceBatchTestHTTP) fixtureResponse(path string, body []byte) ([]byte, error) {
	var keys struct {
		TxIDs  []string `json:"txids"`
		Points []string `json:"outpoints"`
	}
	if err := json.Unmarshal(body, &keys); err != nil {
		return nil, err
	}
	switch {
	case strings.HasSuffix(path, "/tx/evidence/batch"):
		if h.scenario == "older indexer" {
			return nil, &HTTPResponseError{StatusCode: http.StatusNotFound}
		}
		var raw indexerwire.BitcoinRawTxResp
		var statuses indexerwire.BitcoinTxStatusResp
		if err := h.decodeFixture("/rawtx/batch", body, &raw); err != nil {
			return nil, err
		}
		if err := h.decodeFixture("/tx/status/batch", body, &statuses); err != nil {
			return nil, err
		}
		var combined indexerwire.BitcoinTxEvidenceResp
		for i, status := range statuses.Data {
			combined.Data = append(combined.Data, &indexerwire.BitcoinTxEvidence{BitcoinTxStatus: *status, RawTx: raw.Data[i].RawTx})
		}
		return json.Marshal(&combined)
	case strings.HasSuffix(path, "/outpoints/evidence/batch"):
		if h.scenario == "older indexer" {
			return nil, &HTTPResponseError{StatusCode: http.StatusNotFound}
		}
		var utxos indexerwire.BitcoinUTXOStatusResp
		var spends indexerwire.BitcoinOutspendsResp
		if err := h.decodeFixture("/utxos/status", body, &utxos); err != nil {
			return nil, err
		}
		if err := h.decodeFixture("/outspends/batch", body, &spends); err != nil {
			return nil, err
		}
		var combined indexerwire.BitcoinOutpointEvidenceResp
		for i, utxo := range utxos.Data {
			item := &indexerwire.BitcoinOutpointEvidence{BitcoinUTXOStatus: *utxo, SpendingTx: spends.Data[i].SpendingTx}
			if h.scenario == "contradictory spend" && item.Unspent {
				item.SpendingTx = strings.Repeat("1", 64)
			}
			combined.Data = append(combined.Data, item)
		}
		return json.Marshal(&combined)
	case strings.HasSuffix(path, "/utxos/status"):
		var result indexerwire.BitcoinUTXOStatusResp
		for _, point := range keys.Points {
			item := &indexerwire.BitcoinUTXOStatus{Outpoint: point}
			if known := h.observed.utxos[point].value; known != nil {
				item.Exists, item.Unspent, item.Value = true, true, known.Value
				item.PkScript, item.Confirmations = hex.EncodeToString(known.PkScript), known.Confirmations
			} else {
				item.Error = "fixture output unavailable"
			}
			result.Data = append(result.Data, item)
		}
		if h.scenario == "wrong key" && len(result.Data) != 0 {
			result.Data[0].Outpoint = fmt.Sprintf("%064d:0", 99)
		}
		return json.Marshal(&result)
	case strings.HasSuffix(path, "/outspends/batch"):
		var result indexerwire.BitcoinOutspendsResp
		for _, point := range keys.Points {
			item := &indexerwire.BitcoinOutspend{Outpoint: point}
			if known := h.observed.outspends[point].value; known != nil {
				item.Exists, item.Spent, item.SpendingTx = true, known.Spent, known.SpendingTx
				if h.scenario == "contradictory spend" {
					item.Spent = true
				}
			} else {
				item.Error = "fixture outspend unavailable"
			}
			result.Data = append(result.Data, item)
		}
		return json.Marshal(&result)
	case strings.HasSuffix(path, "/rawtx/batch"):
		var result indexerwire.BitcoinRawTxResp
		for _, id := range keys.TxIDs {
			item := &indexerwire.BitcoinRawTx{TxID: id}
			if raw := h.observed.rawTxs[id].raw; len(raw) != 0 {
				item.RawTx = hex.EncodeToString(raw)
			} else {
				item.Error = "fixture transaction unavailable"
			}
			result.Data = append(result.Data, item)
		}
		return json.Marshal(&result)
	case strings.HasSuffix(path, "/tx/status/batch"):
		var result indexerwire.BitcoinTxStatusResp
		for _, id := range keys.TxIDs {
			item := &indexerwire.BitcoinTxStatus{TxID: id}
			if known := h.observed.statuses[id].value; known != nil {
				item.Exists, item.Confirmed, item.InMempool = true, known.Confirmed, known.InMempool
				item.BlockHash, item.BlockHeight, item.Confirmations = known.BlockHash, known.BlockHeight, known.Confirmations
				if h.scenario == "conflicted transaction" {
					item.Confirmed, item.InMempool, item.Confirmations = false, true, -1
				}
			} else if h.scenario == "mined header unavailable" || h.scenario == "observed raw unavailable" {
				item.Exists, item.Confirmed, item.Confirmations = true, true, 1
				item.BlockHash = strings.Repeat("1", 64)
				if h.scenario == "mined header unavailable" {
					item.Error = "block header unavailable"
				}
			} else {
				item.Error = "fixture status unavailable"
			}
			result.Data = append(result.Data, item)
		}
		return json.Marshal(&result)
	default:
		return nil, fmt.Errorf("unexpected test route %s", path)
	}
}

func (h *rgbSpliceBatchTestHTTP) decodeFixture(path string, req []byte, response any) error {
	data, err := h.fixtureResponse(path, req)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, response)
}

func TestSTPRGBBatchPlannerDoesNotSupplyPreparedProof(t *testing.T) {
	oldChain := _chain
	_chain = "regtest"
	t.Cleanup(func() { _chain = oldChain })
	observed, _, main, proof := rgb11ResvEvidenceFixture(t)
	materials, sources, err := stpRGBEvidenceMaterials(nil, [][]byte{proof})
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"exact local construction", "older indexer", "unknown peer witness", "wrong key", "contradictory spend", "conflicted transaction", "mined header unavailable", "observed raw unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			transport := &rgbSpliceBatchTestHTTP{
				observed: observed, calls: make(map[string]int), scenario: scenario,
			}
			batch := NewIndexerClient("http", "unused", "btc/regtest", transport)
			f := newSTPRGBReservationEvidence()
			f.channelID, f.network, f.height, f.entropy = observed.channelID, observed.network, observed.height, observed.entropy
			if scenario != "unknown peer witness" {
				f.prepared = make(map[string][]byte)
				if err := f.captureConstructedProof(main, proof, false); err != nil {
					t.Fatal(err)
				}
			}
			used, err := querySTPRGBEvidenceBatch(f, materials, sources, batch, GetChainParam().GenesisHash.String())
			if !used {
				t.Fatal("valid embedded RGB graph did not use the batch planner")
			}
			switch scenario {
			case "exact local construction", "older indexer":
				if err != nil {
					t.Fatalf("locally constructed reservation should succeed with keyed batch: %v", err)
				}
				if f.genesisHash != GetChainParam().GenesisHash.String() {
					t.Fatal("expected configured genesis without a network read")
				}
				if f.rawTxs[main.TxID()].err == nil || f.statuses[main.TxID()].err == nil {
					t.Fatal("ambiguous per-row error was converted to observed absence or a positive fact")
				}
			case "unknown peer witness":
				if !errors.Is(err, errSTPRGBEvidenceMissing) {
					t.Fatalf("planner should not make an unknown externally supplied witness valid: %v", err)
				}
			case "wrong key", "contradictory spend", "conflicted transaction", "mined header unavailable", "observed raw unavailable":
				if err == nil || errors.Is(err, errRGB11BulkUnsupported) {
					t.Fatalf("malformed response was accepted or allowed to fallback: %v", err)
				}
				if len(f.rawTxs)+len(f.statuses)+len(f.outspends)+len(f.utxos) != 0 {
					t.Fatal("malformed collection published partial facts")
				}
			}
			want := 2
			if scenario == "older indexer" {
				want = 6 // two explicit 404s, then the four legacy routes
			}
			if len(transport.calls) != want {
				t.Fatalf("transport calls = %v, want %d", transport.calls, want)
			}
			for path, count := range transport.calls {
				if count != 1 {
					t.Errorf("%s queried %d times, want one batch for this phase", path, count)
				}
			}
		})
	}
}

func TestRGB11BatchKeysDedupAndChunk(t *testing.T) {
	type row struct{ key string }
	points := make([]string, 502)
	for i := 0; i < 501; i++ {
		points[i] = fmt.Sprintf("%064x:0", i+1)
	}
	points[501] = points[500]
	for _, malformedLaterChunk := range []bool{false, true} {
		var counts []int
		got, err := readRGB11Batch(points, func(item *row) string { return item.key },
			func(chunk []string) ([]*row, error) {
				counts = append(counts, len(chunk))
				items := make([]*row, 0, len(chunk))
				for i := len(chunk) - 1; i >= 0; i-- {
					k := chunk[i]
					if len(counts) == 2 && malformedLaterChunk {
						k = points[0]
					}
					items = append(items, &row{k})
				}
				return items, nil
			})
		if len(counts) != 2 || counts[0] != 500 || counts[1] != 1 {
			t.Fatalf("wrong packet sizes: %v", counts)
		}
		if malformedLaterChunk {
			if got != nil || err == nil {
				t.Fatal("partial keys from preceding chunks escaped malformed result")
			}
		} else if err != nil || len(got) != 501 {
			t.Fatalf("failed to collect deduplicated and reordered keys: rows=%d err=%v", len(got), err)
		}
	}
}

func TestSTPRGBEvidenceMaterialsRejectSplitReveal(t *testing.T) {
	_, sources, _, _ := rgb11ResvEvidenceFixture(t)
	reveal, err := seals.NewWitnessBlindSeal(1, 22).StrictBytes()
	if err != nil {
		t.Fatal(err)
	}
	whole := sources[0]
	whole.Reveals = [][]byte{reveal}
	first, err := rgb11wallet.EncodeChannelInventory([]rgb11wallet.ChannelFunding{whole})
	if err != nil {
		t.Fatal(err)
	}
	split := whole
	split.Reveals = [][]byte{reveal[:1], reveal[1:]}
	second, err := rgb11wallet.EncodeChannelInventory([]rgb11wallet.ChannelFunding{split})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := stpRGBEvidenceMaterials([][]byte{first, second}, nil); !errors.Is(err, seals.ErrInvalidGraphSeal) {
		t.Fatalf("same concatenated reveal bytes bypassed strict per-field decoding: %v", err)
	}
}

type stpRGBScalarGenesisCounter struct {
	rgb11wallet.BitcoinEvidenceProvider
	calls int
}

func (p *stpRGBScalarGenesisCounter) GetGenesisHash() (string, error) {
	p.calls++
	return "", errors.New("genesis transport must not be used")
}

func TestSTPRGBFundingUsesConfiguredGenesis(t *testing.T) {
	provider := &stpRGBScalarGenesisCounter{}
	manager := &Manager{rgbManager: &rgb11Manager{evidence: provider}}
	facts := newSTPRGBReservationEvidence()
	if err := manager.querySTPRGBFunding(facts, nil, nil); err != nil ||
		facts.genesisHash != GetChainParam().GenesisHash.String() || provider.calls != 0 {
		t.Fatalf("scalar RGB splice must take genesis from config: %q, calls=%d, err=%v", facts.genesisHash, provider.calls, err)
	}
}

func TestSTPRGBPlainChannelNeedsNoBitcoinEvidence(t *testing.T) {
	manager := &Manager{}
	channel := &Channel{}
	facts, err := manager.PrepareChannelSplicingEvidence(channel, nil, nil, nil, []byte("plain commit"), nil)
	if err != nil || facts != nil {
		t.Fatalf("plain channel reached RGB evidence preparation: facts=%v err=%v", facts, err)
	}
}

func TestSTPNewRGBFundingUsesBatches(t *testing.T) {
	oldChain := _chain
	_chain = "regtest"
	t.Cleanup(func() { _chain = oldChain })
	observed, sources, main, proof := rgb11ResvEvidenceFixture(t)
	transport := &rgbSpliceBatchTestHTTP{observed: observed, calls: make(map[string]int)}
	indexer := NewIndexerClient("http", "unused", "btc/regtest", transport)
	manager := &Manager{db: newMemoryKVDB(), rgbManager: &rgb11Manager{evidence: newIndexerBitcoinEvidenceProvider(indexer)}}
	facts := newSTPRGBReservationEvidence()
	facts.channelID, facts.network, facts.height, facts.entropy = observed.channelID, observed.network, observed.height, observed.entropy
	facts.channel = &Channel{}
	facts.prepared = make(map[string][]byte)
	if err := facts.captureConstructedProof(main, proof, false); err != nil {
		t.Fatal(err)
	}
	if err := manager.querySTPRGBFunding(facts, nil, [][]byte{proof}); err != nil {
		t.Fatal(err)
	}
	id := strings.SplitN(sources[0].OutPoint, ":", 2)[0]
	if manager.storedSTPRGBPaymentWitness(facts, id) != nil {
		t.Fatal("unaccepted peer input was archived during preparation")
	}
	if err := manager.archiveSTPAdmission(facts.useView()); err != nil {
		t.Fatal(err)
	}
	if !manager.storedSTPRGBPaymentWitness(facts, id).valid(id) {
		t.Fatal("confirmed funding material was not archived at admission")
	}
	if len(transport.calls) != 2 {
		t.Fatalf("new RGB funding proof requested scalar evidence: %v", transport.calls)
	}
	for route, count := range transport.calls {
		if !strings.HasSuffix(route, "/batch") || count != 1 {
			t.Fatalf("new RGB funding proof repeated query %s (%d)", route, count)
		}
	}
}

func TestSTPRGBConfirmedHistoryRequiresLocalChainAnchor(t *testing.T) {
	channel := &Channel{}
	tip := RGB11L1ChainPoint{Height: 10, Hash: strings.Repeat("a", 64)}
	parentHash := strings.Repeat("b", 64)
	manager := &Manager{status: &Status{SyncHeightL1: 10, BlockHashMapL1: map[int]string{9: parentHash, 10: tip.Hash}}}
	facts := newSTPRGBReservationEvidence()
	facts.channel = channel
	spent := wire.OutPoint{Index: 1}
	unspent := wire.OutPoint{Index: 2}
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(wire.NewTxIn(&spent, nil, nil))
	tx.AddTxOut(wire.NewTxOut(1000, []byte{0x51}))
	var raw bytes.Buffer
	if err := tx.Serialize(&raw); err != nil {
		t.Fatal(err)
	}
	id := tx.TxID()
	facts.rawTxs[id] = stpRGBRawFact{raw: raw.Bytes()}
	facts.statuses[id] = stpRGBStatusFact{value: &rgb11wallet.BitcoinTxStatus{TxID: id, Confirmed: true, BlockHeight: 9, BlockHash: parentHash, Confirmations: 2}}
	facts.outspends[spent.String()] = stpRGBOutspendFact{value: &rgb11wallet.BitcoinOutspend{Spent: true, SpendingTx: id}}
	facts.utxos[spent.String()] = stpRGBUTXOFact{}
	facts.outspends[unspent.String()] = stpRGBOutspendFact{value: &rgb11wallet.BitcoinOutspend{Spent: false}}
	facts.utxos[unspent.String()] = stpRGBUTXOFact{value: &rgb11wallet.BitcoinUTXO{OutPoint: unspent.String()}}
	manager.saveRGBConfirmedHistory(facts, tip)

	reused := newSTPRGBReservationEvidence()
	reused.channel = channel
	manager.reuseRGBConfirmedHistory(reused, tip)
	if len(reused.rawTxs) != 1 || len(reused.statuses) != 1 || len(reused.outspends) != 1 || len(reused.utxos) != 1 ||
		reused.outspends[spent.String()].value == nil {
		t.Fatalf("expected only the anchored transaction and confirmed spend: %+v", reused)
	}
	reorged := newSTPRGBReservationEvidence()
	reorged.channel = channel
	manager.reuseRGBConfirmedHistory(reorged, RGB11L1ChainPoint{Height: tip.Height, Hash: strings.Repeat("c", 64)})
	if len(reorged.rawTxs)+len(reorged.statuses)+len(reorged.outspends)+len(reorged.utxos) != 0 {
		t.Fatalf("retained facts across a tip reorg: %+v", reorged)
	}
	facts.statuses[id] = stpRGBStatusFact{value: &rgb11wallet.BitcoinTxStatus{TxID: id, Confirmed: true, BlockHeight: 9, BlockHash: strings.Repeat("d", 64)}}
	manager.saveRGBConfirmedHistory(facts, tip)
	reused = newSTPRGBReservationEvidence()
	reused.channel = channel
	manager.reuseRGBConfirmedHistory(reused, tip)
	if len(reused.rawTxs)+len(reused.outspends) != 0 {
		t.Fatalf("retained an observation not on the locally known chain: %+v", reused)
	}
}
