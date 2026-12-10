//go:build pwa

package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/satoshinet/btcutil"
	"github.com/sat20-labs/satoshinet/chaincfg/chainhash"
	"github.com/sat20-labs/satoshinet/txscript"
	swire "github.com/sat20-labs/satoshinet/wire"
	"github.com/stretchr/testify/require"
)

const crossBrowserRoot = "TestSDKPWARealRegtestRGBCrossLayerBrowser"
const crossExpandRoot = "TestSDKPWARealRegtestRGBExpand"

var crossExpandArg = flag.String("sat20-cross-expand", "", "owned CrossLayer to RGBExpand test evidence")
var crossTokenRE = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
var crossHashRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

type crossExpandRequest struct {
	Token string
	Probe bool
	Hash  string
	path  string
	owned bool
}

func readCrossExpandRequest(t *testing.T) *crossExpandRequest {
	t.Helper()
	if *crossExpandArg == "" || t.Name() != crossBrowserRoot && t.Name() != crossExpandRoot {
		return nil
	}
	parts := strings.Split(*crossExpandArg, ":")
	require.GreaterOrEqual(t, len(parts), 2)
	require.True(t, crossTokenRE.MatchString(parts[1]))
	require.Equal(t, "1", os.Getenv("SAT20_E2E_LOCAL_REAL"))
	require.Empty(t, os.Getenv("SAT20_REAL_SATOSHINET_ATTACH"))
	require.Empty(t, os.Getenv("SAT20_REAL_SDK_WALLET_DIR"))
	require.Empty(t, os.Getenv("SAT20_REAL_PWA_EXISTING_URL"))
	require.NotEqual(t, "1", os.Getenv("SAT20_REAL_RGB_REORG"))
	dir := os.Getenv("SAT20_REAL_REGTEST_RUNTIME")
	require.True(t, filepath.IsAbs(dir))
	info, err := os.Lstat(dir)
	require.NoError(t, err)
	require.True(t, info.IsDir() && info.Mode().Perm() == 0o700)
	request := &crossExpandRequest{Token: parts[1], path: filepath.Join(dir, "cross-expand-"+parts[1]+".json"), owned: true}
	if t.Name() == crossBrowserRoot {
		require.Len(t, parts, 2)
		require.Contains(t, []string{"observe", "probe"}, parts[0])
		request.Probe = parts[0] == "probe"
	} else {
		require.Len(t, parts, 3)
		require.Equal(t, "resume", parts[0])
		require.True(t, crossHashRE.MatchString(parts[2]))
		request.Hash = parts[2]
	}
	return request
}

type crossExpandTip struct {
	Height int64
	Hash   string
}

type crossExpandStake struct {
	ReservationID   int64
	TxID, BlockHash string
}

func crossExpandStakeFrom(evidence map[string]string) crossExpandStake {
	id, err := strconv.ParseInt(evidence["action_reservation_id"], 10, 64)
	if err != nil || evidence["asset"] != "ordx:f:dogcoin" || evidence["amount"] != "1000" {
		return crossExpandStake{}
	}
	return crossExpandStake{ReservationID: id, TxID: evidence["stake_txid"], BlockHash: evidence["l1_block_hash"]}
}

func (s crossExpandStake) valid() bool {
	return s.ReservationID > 0 && crossHashRE.MatchString(s.TxID) && crossHashRE.MatchString(s.BlockHash)
}

// The private receipt binds the wallet and channel digests, the public tips,
// and the precise settled fixture stake (not the reservation payload).
type crossExpandBaseline struct {
	Token, Runtime        string
	ExpandWallet, Browser string
	BrowserChannel        string
	BrowserCommit         int
	Bitcoin, SatsNet      crossExpandTip
	Stake                 crossExpandStake
}

func crossExpandRead(ctx context.Context, base, path string, result any, strict ...bool) error {
	target, err := url.Parse(base)
	if err != nil || target.Scheme != "http" || target.User != nil || target.Port() == "" ||
		target.RawQuery != "" || target.Fragment != "" || !net.ParseIP(target.Hostname()).IsLoopback() {
		return errors.New("expected an owned loopback evidence endpoint")
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+path, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("owned evidence HTTP status %d", response.StatusCode)
	}
	if text, ok := result.(*string); ok {
		raw, err := io.ReadAll(io.LimitReader(response.Body, 128))
		*text = strings.TrimSpace(string(raw))
		return err
	}
	body := &io.LimitedReader{R: response.Body, N: 2 << 20}
	decoder := json.NewDecoder(body)
	if err := decoder.Decode(result); err != nil {
		return err
	}
	if len(strict) != 0 && strict[0] {
		var extra json.RawMessage
		if decoder.Decode(&extra) != io.EOF || body.N == 0 {
			return errors.New("owned evidence was not one complete JSON response")
		}
	}
	return nil
}

func crossExpandCoreTip(ctx context.Context) (crossExpandTip, error) {
	var tip crossExpandTip
	raw, err := crossExpandBitcoinRPC(ctx, "getblockchaininfo")
	if err != nil {
		return tip, err
	}
	var info struct {
		Chain                string
		Blocks               int64
		BestBlockHash        string
		InitialBlockDownload bool
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.Chain != "regtest" || info.InitialBlockDownload ||
		info.Blocks <= 0 || !crossHashRE.MatchString(info.BestBlockHash) {
		return tip, errors.New("Bitcoin Core did not attest a non-genesis Regtest tip")
	}
	return crossExpandTip{info.Blocks, info.BestBlockHash}, nil
}

func crossExpandBitcoinRPC(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return runRegtestCLI(ctx, os.Getenv("SAT20_REAL_BITCOIN_CLI"), os.Getenv("SAT20_REAL_BITCOIN_DATADIR"),
		os.Getenv("SAT20_REAL_BITCOIN_RPC_PORT"), args...)
}

func crossExpandIndexHeight(ctx context.Context, base string, tip crossExpandTip) error {
	var height struct {
		Code *int
		Data *struct{ Height int64 }
	}
	if err := crossExpandRead(ctx, base, "/bestheight", &height); err != nil {
		return err
	}
	if height.Code == nil || *height.Code != 0 || height.Data == nil || height.Data.Height != tip.Height {
		return errors.New("owned indexer height differs from the node tip")
	}
	return nil
}

func crossExpandBitcoinHash(ctx context.Context, height int64) (string, error) {
	raw, err := crossExpandBitcoinRPC(ctx, "getblockhash", strconv.FormatInt(height, 10))
	return strings.TrimSpace(string(raw)), err
}

func crossExpandBitcoinAnchor(ctx context.Context, base string, tip crossExpandTip) error {
	var status struct {
		Network string
		Ready   bool `json:"data_ready"`
		Anchor  struct {
			Height int64
			Hash   string `json:"block_hash"`
		} `json:"base_anchor"`
	}
	if err := crossExpandRead(ctx, base, "/v1/sp/status", &status); err != nil {
		return err
	}
	if !status.Ready || status.Network != "regtest" || status.Anchor.Height <= 0 || status.Anchor.Height > tip.Height ||
		!crossHashRE.MatchString(status.Anchor.Hash) {
		return errors.New("Bitcoin indexer has no usable committed Base anchor")
	}
	// This anchor is owned by the index database and may lag its live height.
	hash, err := crossExpandBitcoinHash(ctx, status.Anchor.Height)
	if err != nil || hash != status.Anchor.Hash {
		return errors.New("Bitcoin indexer committed Base anchor is not canonical")
	}
	return nil
}

type crossExpandWalletView struct {
	Address, Local, Remote string
	ChannelID, PlainBlock  string
	Wallet                 int64
	Absent                 bool
	Peer                   *wallet.ChannelInfo
	Plain                  []crossExpandUtxo
}

func crossExpandLog(role, reason string) {
	fmt.Printf("cross_expand_sample role=%s reason=%s\n", role, reason)
}

func crossExpandLocalAbsence(manager *wallet.Manager, id string) string {
	local, err := manager.LoadChannelInDB(id)
	switch {
	case local != nil || err == nil:
		return "absent-durable-present"
	case !errors.Is(err, indexer.ErrKeyNotFound):
		return "durable-read"
	case manager.GetChannel(id) != nil:
		return "absent-runtime-present"
	}
	// Reservation records can own a channel ID before they have a Channel.
	for _, resv := range manager.GetFundingReservations() {
		if resv != nil && resv.ChannelId == id {
			return "absent-funding-reservation"
		}
	}
	for _, resv := range manager.GetClosingReservations() {
		if resv != nil && resv.ChannelId == id {
			return "absent-closing-reservation"
		}
	}
	for _, resv := range manager.GetPaymentReservations() {
		if resv != nil && resv.ChannelId == id {
			return "absent-payment-reservation"
		}
	}
	for _, resv := range manager.GetSplicingReservations() {
		if resv != nil && resv.ChannelId == id {
			return "absent-splicing-reservation"
		}
	}
	return ""
}

func crossExpandWallet(ctx context.Context, node *testHarness, manager *wallet.Manager, expand bool) (*crossExpandWalletView, error) {
	role := "B0"
	if expand {
		role = "A0"
	}
	// The handoff may discard the error. Emit only the fixed role and
	// first failed predicate to the test JSON stream, never the raw error.
	fail := func(reason string, err error) (*crossExpandWalletView, error) {
		crossExpandLog(role, reason)
		return nil, err
	}
	owner := manager.GetWallet()
	coreKey, err := hex.DecodeString(node.nodePubKey)
	if err != nil || len(coreKey) != 33 || owner == nil || manager.GetCurrentAccountId() != 0 {
		return fail("identity-unavailable", errors.New("fixed wallet or channel identity is unavailable"))
	}
	id, err := wallet.GetP2WSHaddress(coreKey, owner.GetPaymentPubKey().SerializeCompressed())
	if err != nil || id == "" {
		return fail("channel-derive-failed", errors.New("cannot derive the original Core channel"))
	}
	var peer struct {
		Code    *int
		Msg     json.RawMessage
		Channel *wallet.ChannelInfo
	}
	if err := crossExpandRead(ctx, "http://"+node.stpAddr+"/regtest", "/info/channel/"+url.PathEscape(id), &peer, expand); err != nil {
		return fail("peer-read", err)
	}
	remote := peer.Channel
	if expand && peer.Code != nil && *peer.Code == -1 && remote == nil {
		var message string
		if json.Unmarshal(peer.Msg, &message) == nil && message == "invalid channelId" {
			if reason := crossExpandLocalAbsence(manager, id); reason != "" {
				return fail(reason, errors.New("Expand local state does not attest an unopened channel"))
			}
			return &crossExpandWalletView{Address: owner.GetAddress(), Wallet: manager.GetCurrentWalletId(),
				ChannelID: id, Absent: true}, nil
		}
	}
	var reason string
	switch {
	case peer.Code == nil:
		reason = "peer-code-missing"
	case *peer.Code != 0:
		reason = "peer-code-nonzero"
	case remote == nil:
		reason = "peer-channel-missing"
	case remote.ChannelId != id:
		reason = "peer-id-mismatch"
	case remote.Status != int(wallet.CS_READY):
		reason = "peer-status-not-ready"
	case remote.ChanPoint == "":
		reason = "peer-point-missing"
	case remote.CommitHeight < 0:
		reason = "peer-commit-invalid"
	case remote.PendingSplicing != "":
		reason = "peer-splice-pending"
	case len(remote.PendingUtxos) != 0:
		reason = "peer-l1-pending"
	case len(remote.PendingUtxoL2) != 0:
		reason = "peer-l2-pending"
	}
	if reason != "" {
		return fail(reason, errors.New("peer channel is not READY and quiet"))
	}
	view := &crossExpandWalletView{Address: owner.GetAddress(), Wallet: manager.GetCurrentWalletId(), ChannelID: id, Peer: remote}
	// The browser operates the other wallet in IndexedDB. Its native fixture
	// only identifies the account; the Core reports its current channel.
	if expand {
		local, err := manager.LoadChannelInDB(id)
		switch {
		case errors.Is(err, indexer.ErrKeyNotFound), err == nil && local == nil:
			reason = "durable-missing"
		case err != nil:
			reason = "durable-read"
		case local.Status != wallet.CS_READY:
			reason = "durable-status-not-ready"
		case local.ChanPoint == nil:
			reason = "durable-point-missing"
		case local.ChanPoint.OutPointStr != remote.ChanPoint:
			reason = "durable-point-mismatch"
		case local.CommitHeight != remote.CommitHeight:
			reason = "durable-commit-mismatch"
		case len(local.PendingUtxos) != 0:
			reason = "durable-l1-pending"
		case len(local.PendingUtxosL2) != 0:
			reason = "durable-l2-pending"
		case local.LocalCommitment == nil || local.LocalCommitment.CommitTx == nil ||
			local.RemoteCommitment == nil || local.RemoteCommitment.CommitTx == nil:
			reason = "durable-proof-missing"
		}
		if reason != "" {
			return fail(reason, errors.New("Expand durable channel disagrees with the READY peer"))
		}
		current := manager.GetChannelInfo(manager.GetChannel(id))
		switch {
		case current == nil:
			reason = "runtime-missing"
		case !current.AssetActionsReady:
			reason = "runtime-actions-not-ready"
		case current.PendingSplicing != "":
			reason = "runtime-splice-pending"
		case current.ChanPoint != remote.ChanPoint:
			reason = "runtime-point-mismatch"
		case current.CommitHeight != remote.CommitHeight:
			reason = "runtime-commit-mismatch"
		}
		if reason != "" {
			return fail(reason, errors.New("Expand runtime channel disagrees with the READY peer"))
		}
		view.Local = local.LocalCommitment.CommitTx.TxID()
		view.Remote = local.RemoteCommitment.CommitTx.TxID()
	}
	// The peer's projections originate in maps. Normalize their presentation
	// before comparing the commitment and allocation snapshot across processes.
	slices.Sort(remote.FundingUtxos)
	slices.Sort(remote.StubUtxos)
	if slices.Contains(remote.UtxoL2, nil) {
		return fail("peer-output-incomplete", errors.New("peer channel output snapshot was incomplete"))
	}
	slices.SortFunc(remote.UtxoL2, func(a, b *wallet.TxOutput_SatsNet) int {
		return strings.Compare(a.OutPointStr, b.OutPointStr)
	})
	for _, assets := range [][]*wallet.DisplayAsset{remote.LocalBalance, remote.RemoteBalance} {
		if slices.Contains(assets, nil) {
			return fail("peer-balance-incomplete", errors.New("peer channel balance snapshot was incomplete"))
		}
		slices.SortFunc(assets, func(a, b *wallet.DisplayAsset) int {
			return strings.Compare(a.AssetName.String(), b.AssetName.String())
		})
	}
	return view, nil
}

func crossExpandPeerInventory(ctx context.Context, node *testHarness, expandID, browserID string) string {
	var inventory struct {
		Code     *int
		Channels []string
	}
	if err := crossExpandRead(ctx, "http://"+node.stpAddr+"/regtest", "/info/channels", &inventory, true); err != nil {
		return "absent-inventory-read"
	}
	if inventory.Code == nil || *inventory.Code != 0 {
		return "absent-inventory-code"
	}
	if slices.Contains(inventory.Channels, expandID) {
		return "absent-inventory-present"
	}
	if !slices.Contains(inventory.Channels, browserID) {
		return "absent-inventory-browser-missing"
	}
	return ""
}

func crossExpandStakeConfirmed(ctx context.Context, tip crossExpandTip, stake crossExpandStake) bool {
	var tx struct {
		TxID          string
		BlockHash     string
		Confirmations int64
	}
	raw, err := crossExpandBitcoinRPC(ctx, "getrawtransaction", stake.TxID, "true")
	if err != nil || json.Unmarshal(raw, &tx) != nil || tx.TxID != stake.TxID ||
		tx.BlockHash != stake.BlockHash || tx.Confirmations <= 0 || tx.Confirmations > tip.Height {
		return false
	}
	hash, err := crossExpandBitcoinHash(ctx, tip.Height-tx.Confirmations+1)
	return err == nil && hash == stake.BlockHash
}

func crossExpandStakeResv(ctx context.Context, base string, stake crossExpandStake, status int) string {
	var envelope struct {
		Code *int
		Msg  string
		Resv *string `json:"resvs"`
	}
	path := "/info/resv/" + strconv.FormatInt(stake.ReservationID, 10)
	if err := crossExpandRead(ctx, base, path, &envelope, true); err != nil {
		return "absent-core-stake-resv-read"
	}
	if envelope.Code == nil || *envelope.Code != 0 || envelope.Msg != "ok" || envelope.Resv == nil {
		return "absent-core-stake-resv-response"
	}
	// Do not deserialize or log the full SDK reservation: it contains other
	// operational data not needed to identify this confirmed fixture action.
	var resv struct {
		ID                  *int64 `json:"Id"`
		Status              *int
		Action              string
		IsInitiator         *bool
		SendTxInL1          *bool
		SendToBootstrapNode *bool
		FeeTxID             string `json:"FeeTxId"`
	}
	if json.Unmarshal([]byte(*envelope.Resv), &resv) != nil || resv.ID == nil || *resv.ID != stake.ReservationID ||
		resv.Status == nil || *resv.Status != status ||
		resv.Action != wallet.REMOTE_ACTION_ASCEND || resv.IsInitiator == nil || !*resv.IsInitiator ||
		resv.SendTxInL1 == nil || !*resv.SendTxInL1 || resv.SendToBootstrapNode == nil || !*resv.SendToBootstrapNode ||
		resv.FeeTxID != stake.TxID {
		return "absent-core-stake-resv-mismatch"
	}
	return ""
}

// Core's inventory can omit a pending reservation with no hydrated channel.
// Its general reservation endpoint does not depend on that channel pointer.
func crossExpandPeerQuiet(ctx context.Context, node *testHarness, stake crossExpandStake) string {
	var response struct {
		Code *int
		Msg  string
		Resv json.RawMessage `json:"resvs"`
	}
	base := "http://" + node.stpAddr + "/regtest"
	if err := crossExpandRead(ctx, base, "/info/resvs", &response, true); err != nil {
		return "absent-core-resv-read"
	}
	if response.Code == nil || *response.Code != 0 || response.Msg != "ok" {
		return "absent-core-resv-response"
	}
	// Core emits an explicit null instead of [] when its reservation map is empty.
	if bytes.Equal(bytes.TrimSpace(response.Resv), []byte("null")) {
		return ""
	}
	var rows []*struct {
		ID     *int64
		Type   *string
		Status *int
	}
	if err := json.Unmarshal(response.Resv, &rows); err != nil || rows == nil {
		return "absent-core-resv-payload"
	}
	seenStake := false
	for _, row := range rows {
		if row == nil || row.ID == nil || *row.ID <= 0 || row.Type == nil ||
			*row.Type == "" || strings.TrimSpace(*row.Type) != *row.Type || row.Status == nil {
			return "absent-core-resv-row"
		}
		if *row.ID == stake.ReservationID {
			if seenStake || *row.Type != wallet.RESV_TYPE_REMOTEACTION {
				return "absent-core-stake-resv-mismatch"
			}
			seenStake = true
			// A still-listed terminal row must also match the exact stake.
			if reason := crossExpandStakeResv(ctx, base, stake, *row.Status); reason != "" {
				return reason
			}
			switch *row.Status {
			case int(wallet.RS_CLOSED), int(wallet.RS_CONFIRMED), int(wallet.RS_PERFORM_ACTION_TX_BROADCASTED):
				continue
			default:
				return "absent-core-resv-channel-live"
			}
		}
		if *row.Status == int(wallet.RS_CLOSED) || *row.Status == int(wallet.RS_CONFIRMED) {
			continue
		}
		// Transcend keeps active deployed contracts in GetAllResv. Its
		// RS_DEPLOY_CONTRACT_RUNNING (0x2067) is not a channel handoff.
		if *row.Type == "deploycontract" && *row.Status == int(wallet.RS_DEPLOY_CONTRACT_RUNNING) {
			continue
		}
		switch *row.Type {
		case wallet.RESV_TYPE_OPEN, wallet.RESV_TYPE_CLOSE, wallet.RESV_TYPE_PAYMENT,
			wallet.RESV_TYPE_SPLICING, wallet.RESV_TYPE_LOCALACTION, wallet.RESV_TYPE_REMOTEACTION:
			return "absent-core-resv-channel-live"
		default:
			return "absent-core-resv-other-live"
		}
	}
	return ""
}

// This corroborates fresh chain state; it does not assert that Core's own
// durable channel database was read successfully.
func crossExpandEmptyLedger(ctx context.Context, base, channelID string) string {
	var response struct {
		Code *int
		Msg  string
		Data []json.RawMessage
	}
	if err := crossExpandRead(ctx, base, "/v3/channel/ledger/"+url.PathEscape(channelID), &response, true); err != nil {
		return "absent-ledger-read"
	}
	if response.Code == nil || *response.Code != 0 || response.Msg != "ok" || response.Data == nil {
		return "absent-ledger-response"
	}
	if len(response.Data) != 0 {
		return "absent-ledger-history"
	}
	return ""
}

type crossExpandUtxo struct {
	ID       uint64 `json:"UtxoId"`
	Outpoint string `json:"Outpoint"`
	Value    int64
	PkScript []byte
	Assets   []*indexer.DisplayAsset
}

func crossExpandIssueOutputs(ctx context.Context, base string, manager *wallet.Manager,
	tip crossExpandTip, view *crossExpandWalletView) error {
	var listed struct {
		Code  *int
		Start *int
		Total *int
		Data  []crossExpandUtxo
	}
	path := "/v3/address/asset/" + url.PathEscape(view.Address) + "/" + indexer.ASSET_PLAIN_SAT.String()
	if err := crossExpandRead(ctx, base, path, &listed); err != nil {
		return err
	}
	if listed.Code == nil || *listed.Code != 0 || listed.Start == nil || *listed.Start != 0 ||
		listed.Total == nil || *listed.Total != len(listed.Data) {
		return errors.New("Expand wallet's indexed plain UTXO list is incomplete")
	}
	script, err := wallet.AddrToPkScript(view.Address, wallet.GetChainParam())
	if err != nil {
		return err
	}
	locks, err := manager.GetLockedUtxoList(view.Address)
	if err != nil {
		return err
	}
	for _, output := range listed.Data {
		if output.Value >= 1660 && bytes.Equal(output.PkScript, script) && locks[output.Outpoint] == nil {
			view.Plain = append(view.Plain, output)
		}
	}
	slices.SortFunc(view.Plain, func(a, b crossExpandUtxo) int { return strings.Compare(a.Outpoint, b.Outpoint) })
	if len(view.Plain) == 0 {
		return errors.New("Expand wallet has no indexed plain funding candidate")
	}
	return crossExpandBitcoinOutput(ctx, base, view.Plain[0].Outpoint, tip, &view.Plain[0])
}

func crossExpandIndexedOutput(ctx context.Context, base, point string) (*crossExpandUtxo, error) {
	var result struct {
		Code *int
		Data *crossExpandUtxo
	}
	if err := crossExpandRead(ctx, base, "/v3/utxo/info/"+url.PathEscape(point), &result); err != nil {
		return nil, err
	}
	// A zero SatoshiNet ID comes from the raw-node fallback, never the
	// indexer UTXO row for a non-genesis block.
	if result.Code == nil || *result.Code != 0 || result.Data == nil || result.Data.ID == 0 ||
		result.Data.Outpoint != point || len(result.Data.PkScript) == 0 {
		return nil, errors.New("index did not attest the exact UTXO")
	}
	return result.Data, nil
}

func crossExpandBitcoinOutput(ctx context.Context, base, point string, tip crossExpandTip, listed *crossExpandUtxo) error {
	indexed, err := crossExpandIndexedOutput(ctx, base, point)
	if err != nil {
		return err
	}
	txid, vout, ok := strings.Cut(point, ":")
	if !ok || !crossHashRE.MatchString(txid) {
		return errors.New("invalid channel funding outpoint")
	}
	index, err := strconv.ParseUint(vout, 10, 32)
	if err != nil {
		return errors.New("invalid channel funding output index")
	}
	var core struct {
		BestBlock     string
		Confirmations int64
		Value         float64
		ScriptPubKey  struct{ Hex string }
	}
	raw, err := crossExpandBitcoinRPC(ctx, "gettxout", txid, vout, "false")
	if err != nil || json.Unmarshal(raw, &core) != nil {
		return errors.New("Bitcoin Core could not verify the channel funding output")
	}
	sats, err := btcutil.NewAmount(core.Value)
	height, _, outputIndex := indexer.FromUtxoId(indexed.ID)
	if err != nil || core.BestBlock != tip.Hash || core.Confirmations <= 0 || indexed.Value != int64(sats) ||
		int64(height) != tip.Height-core.Confirmations+1 || outputIndex != int(index) ||
		core.ScriptPubKey.Hex != hex.EncodeToString(indexed.PkScript) {
		return errors.New("Bitcoin index and canonical channel funding output disagree")
	}
	if listed != nil && (listed.Value != indexed.Value || !bytes.Equal(listed.PkScript, indexed.PkScript)) {
		return errors.New("Bitcoin index plain funding candidate changed during verification")
	}
	return nil
}

func crossExpandElectrsFunding(ctx context.Context, base string, tip crossExpandTip, output crossExpandUtxo) (string, error) {
	txid, vout, ok := strings.Cut(output.Outpoint, ":")
	index, err := strconv.ParseUint(vout, 10, 32)
	height, _, outputIndex := indexer.FromUtxoId(output.ID)
	if !ok || err != nil || !crossHashRE.MatchString(txid) || output.ID == 0 ||
		height <= 0 || int64(height) > tip.Height || outputIndex != int(index) {
		return "", errors.New("no eligible indexed funding output for unopened Expand")
	}
	path := "/tx/" + txid
	var tx struct {
		TxID   string
		Status struct {
			Confirmed bool
			Height    int64  `json:"block_height"`
			Hash      string `json:"block_hash"`
		}
		Vout []struct {
			Value  int64
			Script string `json:"scriptpubkey"`
		}
	}
	if err := crossExpandRead(ctx, base, path, &tx, true); err != nil || tx.TxID != txid ||
		!tx.Status.Confirmed || tx.Status.Height != int64(height) || !crossHashRE.MatchString(tx.Status.Hash) ||
		index >= uint64(len(tx.Vout)) || tx.Vout[index].Value != output.Value ||
		tx.Vout[index].Script != hex.EncodeToString(output.PkScript) {
		return "", errors.New("Electrs did not attest the exact confirmed Expand funding output")
	}
	var spend struct{ Spent *bool }
	if err := crossExpandRead(ctx, base, path+"/outspend/"+vout, &spend, true); err != nil ||
		spend.Spent == nil || *spend.Spent {
		return "", errors.New("Electrs did not attest the Expand funding output was unspent")
	}
	canonical, err := crossExpandBitcoinHash(ctx, tx.Status.Height)
	if err != nil || canonical != tx.Status.Hash {
		return "", errors.New("Electrs Expand funding block is not canonical")
	}
	return canonical, nil
}

func crossExpandSatsOutput(ctx context.Context, node *testHarness, base, point string, tip crossExpandTip,
	want *swire.TxOut) (*crossExpandUtxo, error) {
	indexed, err := crossExpandIndexedOutput(ctx, base, point)
	if err != nil {
		return nil, err
	}
	txid, vout, ok := strings.Cut(point, ":")
	if !ok || !crossHashRE.MatchString(txid) {
		return nil, errors.New("invalid SatoshiNet outpoint")
	}
	hash, err := chainhash.NewHashFromStr(txid)
	if err != nil {
		return nil, err
	}
	index, err := strconv.ParseUint(vout, 10, 32)
	if err != nil {
		return nil, err
	}
	core, err := node.Client.GetTxOut(hash, uint32(index), false)
	if err != nil || core == nil || core.BestBlock != tip.Hash || core.Confirmations <= 0 {
		return nil, errors.New("SatoshiNet node did not attest an unspent output at the sampled tip")
	}
	sats, err := btcutil.NewAmount(core.Value)
	height, _, outputIndex := indexer.FromUtxoId(indexed.ID)
	if err != nil || indexed.Value != int64(sats) || indexed.Value != want.Value || int64(height) != tip.Height-core.Confirmations+1 ||
		outputIndex != int(index) || core.ScriptPubKey.Hex != hex.EncodeToString(indexed.PkScript) ||
		!bytes.Equal(indexed.PkScript, want.PkScript) || len(core.Assets) != len(want.Assets) || len(indexed.Assets) != len(want.Assets) {
		return nil, errors.New("SatoshiNet index and canonical output disagree")
	}
	for i, asset := range want.Assets {
		indexedAsset, chainAsset := indexed.Assets[i], core.Assets[i]
		amount := asset.Amount.String()
		if indexedAsset == nil || chainAsset == nil || indexedAsset.AssetName != asset.Name || chainAsset.AssetName != asset.Name ||
			indexedAsset.Amount != amount || chainAsset.Amount != amount || indexedAsset.Precision != asset.Amount.Precision ||
			indexedAsset.BindingSat != int(asset.BindingSat) || chainAsset.BindingSat != asset.BindingSat {
			return nil, errors.New("SatoshiNet index and canonical output allocation disagree")
		}
	}
	return indexed, nil
}

func crossExpandSatsWitness(ctx context.Context, network *realSatoshiNet, tip crossExpandTip, expand *crossExpandWalletView) error {
	hash, err := chainhash.NewHashFromStr(tip.Hash)
	if err != nil {
		return err
	}
	block, err := network.Bootstrap.Client.GetBlock(hash)
	if err != nil || block == nil || len(block.Transactions) == 0 || block.BlockHash() != *hash {
		return errors.New("SatoshiNet canonical tip block is unavailable")
	}
	var bases [2]string
	for i, node := range network.Nodes {
		base, err := node.IndexerURL("regtest")
		if err != nil {
			return err
		}
		bases[i] = base
		if !expand.Absent {
			for _, output := range expand.Peer.UtxoL2 {
				if _, err := crossExpandSatsOutput(ctx, node, base, output.OutPointStr, tip, &output.OutValue); err != nil {
					return errors.New("SatoshiNet index did not prove an existing Expand channel output")
				}
			}
		}
	}
	spent := make(map[swire.OutPoint]bool)
	for _, tx := range block.Transactions[1:] {
		for _, input := range tx.TxIn {
			spent[input.PreviousOutPoint] = true
		}
	}
	// Prefer normal transaction and Anchor outputs. A spendable asset carrier
	// can have zero sats, and a fee-free tip may have no valuable coinbase.
	for i := 1; i <= len(block.Transactions); i++ {
		txIndex := i % len(block.Transactions) // visit the coinbase last
		tx := block.Transactions[txIndex]
		txID := tx.TxHash()
		for vout, output := range tx.TxOut {
			if err := ctx.Err(); err != nil {
				return err
			}
			point := swire.OutPoint{Hash: txID, Index: uint32(vout)}
			if output == nil || output.Value < 0 || spent[point] ||
				len(output.PkScript) == 0 || txscript.IsUnspendable(output.PkScript) {
				continue
			}
			// A full DeAnchor can leave a standard P2WSH output without sats or assets.
			if output.Value == 0 && len(output.Assets) == 0 &&
				(txIndex == 0 || !txscript.IsPayToWitnessScriptHash(output.PkScript)) {
				continue
			}
			id := indexer.ToUtxoId(int(tip.Height), txIndex, vout)
			matched := true
			for i, node := range network.Nodes {
				witness, err := crossExpandSatsOutput(ctx, node, bases[i], point.String(), tip, output)
				if err != nil || witness.ID != id {
					matched = false
					break
				}
			}
			if matched {
				return nil
			}
		}
	}
	return errors.New("both SatoshiNet nodes could not prove the same spendable output from the canonical tip")
}

func crossExpandCanFollow(ctx context.Context, network *realSatoshiNet, before, after *crossExpandBaseline) bool {
	if before.Stake != after.Stake || before.ExpandWallet != after.ExpandWallet || before.BrowserCommit > after.BrowserCommit ||
		before.Bitcoin.Height >= after.Bitcoin.Height || before.SatsNet.Height > after.SatsNet.Height {
		return false
	}
	hash, err := crossExpandBitcoinHash(ctx, before.Bitcoin.Height)
	if err != nil || hash != before.Bitcoin.Hash {
		return false
	}
	for _, node := range network.Nodes {
		hash, err := node.Client.GetBlockHash(before.SatsNet.Height)
		if err != nil || hash == nil || hash.String() != before.SatsNet.Hash {
			return false
		}
		current, height, err := node.Client.GetBestBlock()
		if err != nil || current == nil || current.String() != after.SatsNet.Hash || int64(height) != after.SatsNet.Height {
			return false
		}
	}
	latest, err := crossExpandCoreTip(ctx)
	return err == nil && latest == after.Bitcoin
}

func sampleCrossExpand(ctx context.Context, request *crossExpandRequest, network *realSatoshiNet,
	first, second *wallet.Manager, stake crossExpandStake) (*crossExpandBaseline, error) {
	if request == nil || !request.owned {
		return nil, errors.New("expected an owned Regtest handoff request")
	}
	if !stake.valid() {
		return nil, errors.New("missing the exact fixture stake witness")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	btc, err := crossExpandCoreTip(ctx)
	if err != nil {
		return nil, err
	}
	if !crossExpandStakeConfirmed(ctx, btc, stake) {
		crossExpandLog("A0", "fixture-stake-not-canonical")
		return nil, errors.New("the exact fixture stake is not confirmed on the sampled Bitcoin chain")
	}
	l1 := os.Getenv("SAT20_REAL_L1_INDEXER")
	var health struct{ Status string }
	if err := crossExpandRead(ctx, l1, "/health", &health); err != nil || health.Status != "ok" {
		return nil, errors.New("Bitcoin indexer health was not established")
	}
	if err := crossExpandIndexHeight(ctx, l1, btc); err != nil {
		return nil, err
	}
	if err := crossExpandBitcoinAnchor(ctx, l1, btc); err != nil {
		return nil, err
	}
	var electrsHash, electrsHeight string
	esplora := os.Getenv("SAT20_REAL_ESPLORA")
	if err := crossExpandRead(ctx, esplora, "/blocks/tip/hash", &electrsHash); err != nil {
		return nil, err
	}
	if err := crossExpandRead(ctx, esplora, "/blocks/tip/height", &electrsHeight); err != nil {
		return nil, err
	}
	if electrsHash != btc.Hash || electrsHeight != strconv.FormatInt(btc.Height, 10) {
		return nil, errors.New("Electrs tip differs from Bitcoin Core")
	}
	if network.Core == nil || network.Bootstrap == nil || network.Core == network.Bootstrap || len(network.Nodes) != 2 {
		return nil, errors.New("expected the original Core and Bootstrap")
	}
	hash, height, err := network.Bootstrap.Client.GetBestBlock()
	if err != nil || hash == nil || height <= sdkPWARegtestPOSV2ActivationHeight {
		return nil, errors.New("SatoshiNet has no activated tip")
	}
	l2 := crossExpandTip{int64(height), hash.String()}
	snapshot, err := readSDKPWARegtestSatoshiNetSnapshot(network, height)
	if err != nil || snapshot.Hash != l2.Hash || snapshot.Height != height || len(snapshot.Nodes) != 2 {
		return nil, errors.New("SatoshiNet snapshot changed or is incomplete")
	}
	var indexBases [2]string
	for i, node := range network.Nodes {
		var health struct{ Ready bool }
		if err := crossExpandRead(ctx, "http://"+node.managementAddr, "/health", &health); err != nil || !health.Ready {
			return nil, errors.New("SatoshiNet manager health was not established")
		}
		base, err := node.IndexerURL("regtest")
		if err != nil {
			return nil, err
		}
		if err := crossExpandIndexHeight(ctx, base, l2); err != nil {
			return nil, err
		}
		indexBases[i] = base
	}
	expand, err := crossExpandWallet(ctx, network.Core, first, true)
	if err != nil {
		return nil, err
	}
	browser, err := crossExpandWallet(ctx, network.Core, second, false)
	if err != nil {
		return nil, err
	}
	if expand.Address == browser.Address || expand.ChannelID == browser.ChannelID {
		return nil, errors.New("CrossLayer and Expand require independent wallets and channels")
	}
	if reason := crossExpandPeerQuiet(ctx, network.Core, stake); reason != "" {
		crossExpandLog("A0", reason)
		return nil, errors.New("Core reservations did not attest quiet Expand lifecycle state")
	}
	if expand.Absent {
		if reason := crossExpandPeerInventory(ctx, network.Core, expand.ChannelID, browser.ChannelID); reason != "" {
			crossExpandLog("A0", reason)
			return nil, errors.New("Core inventory did not attest unopened Expand and READY browser channels")
		}
		for _, base := range indexBases {
			if reason := crossExpandEmptyLedger(ctx, base, expand.ChannelID); reason != "" {
				crossExpandLog("A0", reason)
				return nil, errors.New("both SatoshiNet indexers must attest an empty Expand channel ledger")
			}
		}
	}
	for _, view := range []*crossExpandWalletView{expand, browser} {
		if view.Absent {
			continue // There is no A0 funding output until Expand opens its own channel.
		}
		if err := crossExpandBitcoinOutput(ctx, l1, view.Peer.ChanPoint, btc, nil); err != nil {
			return nil, err
		}
	}
	if err := crossExpandIssueOutputs(ctx, l1, first, btc, expand); err != nil {
		return nil, err
	}
	if expand.Absent {
		if expand.Plain[0].Outpoint == browser.Peer.ChanPoint {
			crossExpandLog("A0", "absent-funding-not-independent")
			return nil, errors.New("Expand requires its own confirmed funding output")
		}
		expand.PlainBlock, err = crossExpandElectrsFunding(ctx, esplora, btc, expand.Plain[0])
		if err != nil {
			crossExpandLog("A0", "absent-funding-electrs")
			return nil, err
		}
	}
	if err := crossExpandSatsWitness(ctx, network, l2, expand); err != nil {
		return nil, err
	}
	var pool []string
	raw, err := crossExpandBitcoinRPC(ctx, "getrawmempool")
	if err != nil || json.Unmarshal(raw, &pool) != nil || pool == nil || len(pool) != 0 {
		return nil, errors.New("Bitcoin mempool was not proven empty")
	}
	counts, err := rgbMarketPendingCounts(network, snapshot)
	if err != nil || counts != ([2]int{}) {
		return nil, errors.New("both SatoshiNet mempools must be quiet at the sampled tip")
	}
	after, err := crossExpandCoreTip(ctx)
	if err != nil || after != btc {
		return nil, errors.New("Bitcoin tip changed during the handoff observation")
	}
	// This binds the derived channel identity, the proven absence (or READY
	// commitments), and the original confirmed funding to every re-sample.
	expandJSON, err := json.Marshal(expand)
	if err != nil {
		return nil, err
	}
	browserJSON, err := json.Marshal(browser)
	if err != nil {
		return nil, err
	}
	channelRef := fmt.Sprintf("%s\x00%s\x00%d", browser.Peer.ChannelId, browser.Peer.ChanPoint, browser.Peer.CommitHeight)
	return &crossExpandBaseline{Token: request.Token, Runtime: filepath.Dir(request.path),
		ExpandWallet: fmt.Sprintf("%x", sha256.Sum256(expandJSON)), Browser: fmt.Sprintf("%x", sha256.Sum256(browserJSON)),
		BrowserChannel: fmt.Sprintf("%x", sha256.Sum256([]byte(channelRef))), BrowserCommit: browser.Peer.CommitHeight,
		Bitcoin: btc, SatsNet: l2, Stake: stake}, nil
}

func (r *crossExpandRequest) save(baseline *crossExpandBaseline) (string, error) {
	raw, err := json.Marshal(baseline)
	if err != nil {
		return "", err
	}
	file, err := os.OpenFile(r.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	_, err = file.Write(raw)
	return fmt.Sprintf("%x", sha256.Sum256(raw)), errors.Join(err, file.Sync(), file.Close())
}

func (r *crossExpandRequest) load(t *testing.T) *crossExpandBaseline {
	t.Helper()
	file, err := os.Lstat(r.path)
	require.NoError(t, err)
	require.True(t, file.Mode().IsRegular() && file.Mode().Perm() == 0o600 && file.Size() > 0 && file.Size() <= 4096)
	raw, err := os.ReadFile(r.path)
	require.NoError(t, err)
	require.Equal(t, r.Hash, fmt.Sprintf("%x", sha256.Sum256(raw)))
	var baseline crossExpandBaseline
	require.NoError(t, json.Unmarshal(raw, &baseline))
	require.Equal(t, r.Token, baseline.Token)
	require.Equal(t, filepath.Dir(r.path), baseline.Runtime)
	require.True(t, baseline.Stake.valid(), "private handoff receipt has no exact fixture stake")
	return &baseline
}

func crossBrowserAssertion(log, token string, runErr error) string {
	var exit *exec.ExitError
	if !errors.As(runErr, &exit) || exit.ExitCode() != 1 {
		return ""
	}
	file, err := os.Open(log)
	if err != nil {
		return ""
	}
	defer file.Close()
	prefix := fmt.Sprintf(`{"event":"cross-expand-browser-closed","token":%q,"channel":"`, token)
	const suffix = `"}`
	var channel string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		if text, ok := strings.CutPrefix(scanner.Text(), prefix); ok {
			hash, ok := strings.CutSuffix(text, suffix)
			if channel != "" || !ok || !crossHashRE.MatchString(hash) {
				return ""
			}
			channel = hash
		}
	}
	if scanner.Err() != nil {
		return ""
	}
	return channel
}
