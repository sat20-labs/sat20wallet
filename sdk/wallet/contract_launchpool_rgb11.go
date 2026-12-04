package wallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/btcsuite/btcd/wire"
	indexer "github.com/sat20-labs/indexer/common"
	coreconsignment "github.com/sat20-labs/rgb11/consignment"
	coreissuance "github.com/sat20-labs/rgb11/issuance"
	"github.com/sat20-labs/rgb11/schemas"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	rgb11wallet "github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	"github.com/sat20-labs/satoshinet/anchortx/nativeproof"
	sindexer "github.com/sat20-labs/satoshinet/indexer/common"
	dkvs "github.com/sat20-labs/satoshinet/indexer/indexer/dkvs"
	swire "github.com/sat20-labs/satoshinet/wire"
)

var (
	_ stpLaunchPoolAssetAdapter = rgb11STPProtocol{}
	_ stpLaunchPoolAccounting   = rgb11STPProtocol{}
	_ stpLaunchPoolFunding      = rgb11STPProtocol{}
)

func (rgb11STPProtocol) validateLaunchPoolDependency(p *LaunchPoolContract, raw []byte) error {
	identity, err := decodeRGB11LaunchPoolIdentity(raw)
	if err != nil {
		return err
	}
	if _, err := dkvs.RGB11NameKey(p.AssetName.Ticker); p.AssetName.Type != indexer.ASSET_TYPE_FT || err != nil {
		return fmt.Errorf("RGB launchpool requires a canonical asset name")
	}
	if p.BindingSat != 0 || p.MaxSupply <= 0 || p.MaxSupply > math.MaxInt64/100 || p.MintAmtPerSat <= 0 ||
		p.LaunchRatio < LAUNCH_POOL_MIN_RATION || p.LaunchRatio > LAUNCH_POOL_MAX_RATION ||
		p.ReserveRatio < 0 || p.ReserveRatio > LAUNCH_POOL_MAX_RATION-p.LaunchRatio ||
		!indexer.NewDecimal(p.MaxSupply, identity.precision).Value.IsUint64() {
		return fmt.Errorf("invalid RGB11 launchpool precision or supply")
	}
	return nil
}

func (rgb11STPProtocol) launchPoolDependencyPrecision(raw []byte) int {
	// External and durable contract entry points validate this material before
	// any runtime arithmetic; malformed material is never activated/restored.
	identity, _ := decodeRGB11LaunchPoolIdentity(raw)
	return identity.precision
}

// MintAmtPerSat is expressed in whole tokens. RGB quantities keep genesis
// precision, so the price calculation rounds once to a spendable satoshi.
func (rgb11STPProtocol) launchPoolMintValue(p *LaunchPoolContract, amount *Decimal) (int64, error) {
	if amount == nil || amount.Value == nil || amount.Sign() < 0 || amount.Precision != p.launchPoolAssetPrecision() || p.MintAmtPerSat <= 0 {
		return 0, fmt.Errorf("invalid RGB launchpool mint quantity")
	}
	rate := p.launchAssetAmount(int64(p.MintAmtPerSat))
	value, remainder := new(big.Int), new(big.Int)
	value.QuoRem(amount.Value, rate.Value, remainder)
	if remainder.Sign() != 0 {
		value.Add(value, big.NewInt(1))
	}
	if !value.IsInt64() {
		return 0, fmt.Errorf("RGB launchpool payment exceeds supported bounds")
	}
	return value.Int64(), nil
}

func (rgb11STPProtocol) launchPoolRatioAmount(p *LaunchPoolContract, ratio int) *Decimal {
	amount := p.launchAssetAmount(p.MaxSupply)
	amount.Value.Mul(amount.Value, big.NewInt(int64(ratio)))
	amount.Value.Quo(amount.Value, big.NewInt(100))
	return amount
}

func (rgb11STPProtocol) launchPoolMintAmount(p *LaunchPoolContract, value int64) (*Decimal, error) {
	if value <= 0 || p.MintAmtPerSat <= 0 {
		return nil, fmt.Errorf("invalid RGB launchpool payment")
	}
	amount := p.launchAssetAmount(int64(p.MintAmtPerSat))
	amount.Value.Mul(amount.Value, big.NewInt(value))
	return amount, nil
}

func (rgb11STPProtocol) launchPoolDeployFee(p *LaunchPoolContract, feeInputs int, feeRate int64) int64 {
	// The fixed NIA is issued locally. The fee funds one BTC transfer,
	// its carrier and the L2 activation/AMM operations.
	return CalcFee_SplicingIn(1, feeInputs, p.GetAssetName(), feeRate, 0, 0) + 330 +
		2*DEFAULT_FEE_SATSNET + SWAP_INVOKE_FEE + DEFAULT_SERVICE_FEE_DEPLOY_CONTRACT
}

func (protocol rgb11STPProtocol) launchPoolReserveAllocations(p *LaunchPoolContract, remaining *Decimal) (*Decimal, *Decimal) {
	total := protocol.launchPoolRatioAmount(p, p.ReserveRatio)
	if remaining.Cmp(total) < 0 || remaining.Cmp(protocol.launchPoolRatioAmount(p, 100-LAUNCH_POOL_MAX_RATION)) < 0 {
		return nil, nil
	}
	foundation := total.Clone()
	foundation.Value.Mul(foundation.Value, big.NewInt(int64(RESERVE_TO_FOUNDATION)))
	foundation.Value.Quo(foundation.Value, big.NewInt(1000))
	// The deployer receives the indivisible remainder so the two allocations
	// consume exactly the signed reserve, including its fractional tokens.
	return total.Sub(foundation), foundation
}

func (rgb11STPProtocol) launchPoolMintCapacity(p *LaunchPoolContract, available, alreadyMinted *Decimal) *Decimal {
	if p.Limit > 0 {
		limit := p.launchAssetAmount(p.Limit).Sub(alreadyMinted)
		if limit.Cmp(available) < 0 {
			available = limit
		}
	}
	if available.Sign() < 0 {
		return p.launchAssetAmount(0)
	}
	return available
}

func (rgb11STPProtocol) initializeLaunchPoolAsset(p *LaunchPoolContractRunTime) {
	p.Divisibility, p.N = p.launchPoolAssetPrecision(), 0
	p.publicAssetMetadataInitialized = true
}

func (rgb11STPProtocol) validateLaunchPoolFundingOutput(p *LaunchPoolContractRunTime, assetCount int, asset *indexer.AssetInfo) error {
	if assetCount != 1 || asset.BindingSat != 0 || asset.Amount.Precision != p.launchPoolAssetPrecision() ||
		asset.Amount.Cmp(p.launchAssetAmount(p.MaxSupply)) != 0 {
		return fmt.Errorf("RGB launchpool must activate with its exact complete supply")
	}
	return nil
}

type rgb11LaunchPoolIdentity struct {
	precision   int
	genesisHash [32]byte
	source      wire.OutPoint
}

func (identity rgb11LaunchPoolIdentity) encode() []byte {
	result := make([]byte, 70)
	result[0], result[1] = 1, byte(identity.precision)
	copy(result[2:34], identity.genesisHash[:])
	copy(result[34:66], identity.source.Hash[:])
	binary.LittleEndian.PutUint32(result[66:], identity.source.Index)
	return result
}

func decodeRGB11LaunchPoolIdentity(raw []byte) (rgb11LaunchPoolIdentity, error) {
	if len(raw) != 70 || raw[0] != 1 || int(raw[1]) > MAX_ASSET_DIVISIBILITY {
		return rgb11LaunchPoolIdentity{}, fmt.Errorf("invalid fixed RGB launchpool identity")
	}
	result := rgb11LaunchPoolIdentity{precision: int(raw[1])}
	copy(result.genesisHash[:], raw[2:34])
	copy(result.source.Hash[:], raw[34:66])
	result.source.Index = binary.LittleEndian.Uint32(raw[66:])
	return result, nil
}

func (p *LaunchPoolContract) rgb11LaunchPoolIdentity() (rgb11LaunchPoolIdentity, error) {
	raw, err := p.launchPoolAssetDependency()
	if err != nil {
		return rgb11LaunchPoolIdentity{}, err
	}
	return decodeRGB11LaunchPoolIdentity(raw)
}

type rgb11LaunchPoolGenesis struct {
	Version     uint32                  `json:"version"`
	Owner       string                  `json:"owner"`
	RequestHash string                  `json:"request_hash"`
	Contract    LaunchPoolContract      `json:"contract"`
	Genesis     []byte                  `json:"genesis"`
	Source      *rgb11ChannelOutputJSON `json:"source"`
}

func (r *rgb11LaunchPoolGenesis) validate() error {
	identity, err := r.Contract.rgb11LaunchPoolIdentity()
	if err != nil {
		return err
	}
	if r.Version != 1 || r.Owner == "" || r.RequestHash == "" || r.Source == nil ||
		r.Source.Value <= 0 || len(r.Source.PkScript) == 0 || r.Source.Outpoint != identity.source.String() ||
		r.Contract.AssetName.Protocol != rgb11wallet.Protocol || len(r.Source.Assets) != 1 ||
		r.Source.Assets[0].Amount.Value == nil ||
		r.Source.Assets[0].BindingSat != 0 || r.Source.Assets[0].Amount.Precision != identity.precision {
		return fmt.Errorf("invalid fixed RGB11 launchpool issuance")
	}
	if err := r.Contract.CheckContent(); err != nil {
		return err
	}
	if r.Source.Assets[0].Amount.Cmp(r.Contract.launchAssetAmount(r.Contract.MaxSupply)) != 0 {
		return fmt.Errorf("RGB11 issuance source does not hold the complete fixed supply")
	}
	hash := sha256.Sum256(r.Genesis)
	if hash != identity.genesisHash {
		return fmt.Errorf("RGB11 launchpool genesis differs from its durable identity")
	}
	container, err := coreconsignment.DecodeFile(r.Genesis)
	if err != nil {
		return err
	}
	_, registration, err := rgb11wallet.NewRGB11ContractValue(r.Genesis)
	if err != nil {
		return err
	}
	ticker, err := dkvs.RGB11NameTicker(registration.BaseTicker, registration.ContractID)
	source := r.Source.Assets[0].Name
	if err != nil || ticker != r.Contract.AssetName.Ticker || registration.AssetType != r.Contract.AssetName.Type ||
		source.Protocol != r.Contract.AssetName.Protocol || source.Type != registration.AssetType || source.Ticker != ticker ||
		container.GenesisReport.Kind != schemas.NIA ||
		container.GenesisReport.FungibleAmounts[4000] != r.Contract.launchAssetAmount(r.Contract.MaxSupply).Value.Uint64() {
		return fmt.Errorf("RGB11 launchpool requires its exact fixed-supply NIA genesis")
	}
	return nil
}

func rgb11LaunchPoolKey(kind, identity string) []byte {
	h := sha256.Sum256([]byte(identity))
	return []byte(GetDBKeyPrefix() + "rgb11-launchpool/" + _chain + "/" + kind + "/" + hex.EncodeToString(h[:]))
}

// PrepareRGB11LaunchPool runs on the issuing core before DeployContract. The
// request ID and full genesis are committed together before wallet import or
// any deployment signature. A retry imports the same genesis; it cannot issue
// a fresh contract and silently change the signed asset name.
func (p *Manager) PrepareRGB11LaunchPool(ctx context.Context, requestID string, content *LaunchPoolContract,
	request RGB11IssueRequest) (*LaunchPoolContract, error) {
	return p.prepareRGB11LaunchPoolForOwner(ctx, nil, requestID, content, request)
}

func (rgb11STPProtocol) prepareAssetDeployment(ctx context.Context, p *Manager, request STPAssetDeploymentRequest,
	dependency []byte) (string, error) {
	if request.Template != TEMPLATE_CONTRACT_LAUNCHPOOL {
		return "", fmt.Errorf("RGB11 issuance requires a local LaunchPool deployment")
	}
	owner := request.Owner
	if !rgb11CoreRegistrationAuthority(owner) || request.SubAccountIndex < 0 ||
		uint64(request.SubAccountIndex) != uint64(owner.GetSubAccount()) {
		return "", fmt.Errorf("RGB launchpool requires the selected registering core account")
	}
	if p.cfg == nil || p.cfg.IndexerL2 == nil || p.l2IndexerClient == nil {
		return "", fmt.Errorf("RGB11 public registration service is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var issue RGB11IssueRequest
	if err := json.Unmarshal(dependency, &issue); err != nil {
		return "", err
	}
	pool := NewLaunchPoolContract()
	if err := readLaunchPoolJSON([]byte(request.Content), pool, pool); err != nil {
		return "", err
	}
	prepared, err := p.prepareRGB11LaunchPoolForOwner(ctx, owner, request.RequestID, pool, issue)
	if err != nil {
		return "", err
	}
	public, err := p.RGB11LaunchPublicGenesis(prepared)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	_, registered, err := p.RegisterRGB11CoreName(owner, public)
	if err != nil {
		return "", err
	}
	if registered != prepared.AssetName.String() {
		return "", ErrRGB11PublicIdentityMismatch
	}
	return prepared.Content(), nil
}

func (p *Manager) prepareRGB11LaunchPoolForOwner(ctx context.Context, requestedOwner common.Wallet,
	requestID string, content *LaunchPoolContract, request RGB11IssueRequest) (*LaunchPoolContract, error) {
	if strings.TrimSpace(requestID) == "" || content == nil || content.MaxSupply <= 0 ||
		!strings.EqualFold(request.Schema, "NIA") || len(request.InflationAmounts) != 0 {
		return nil, fmt.Errorf("RGB11 launchpool requires a request ID and a fixed-supply RGB NIA")
	}
	request.Schema = "NIA"
	static := *content
	static.AssetName, static.BindingSat = indexer.AssetName{}, 0
	if len(static.AssetDependencies) != 0 || static.TemplateName != TEMPLATE_CONTRACT_LAUNCHPOOL {
		return nil, fmt.Errorf("RGB11 launchpool issuance requires unsigned launchpool terms without asset dependencies")
	}
	precision := int(request.Precision)
	if precision > MAX_ASSET_DIVISIBILITY || static.MaxSupply > math.MaxInt64/100 {
		return nil, fmt.Errorf("RGB11 launchpool precision or supply exceeds supported bounds")
	}
	if static.DisplayName == "" {
		static.DisplayName = request.Name
	}
	request.MinConfirmations = max(request.MinConfirmations, 1)
	supply := indexer.NewDecimal(static.MaxSupply, precision)
	if !supply.Value.IsUint64() {
		return nil, fmt.Errorf("RGB11 launchpool supply exceeds u64")
	}
	if len(request.Amounts) != 0 && (len(request.Amounts) != 1 || request.Amounts[0] != supply.Value.Uint64()) {
		return nil, fmt.Errorf("RGB11 launchpool issuance must contain its full fixed supply")
	}
	request.Amounts = []uint64{supply.Value.Uint64()}
	fingerprint, err := json.Marshal(struct {
		Contract LaunchPoolContract
		Issue    RGB11IssueRequest
	}{static, request})
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(fingerprint)
	return runRGB11ManagedOperationWithManager(p, ctx, rgb11ManagedOperationNew,
		func() (*rgb11Manager, error) { return p.stpRGB11Scope(requestedOwner) }, func(rgb *rgb11Manager) (*LaunchPoolContract, error) {
			owner := hex.EncodeToString(rgb.wallet.GetPaymentPubKey().SerializeCompressed())
			key := rgb11LaunchPoolKey("request", owner+"/"+requestID)
			requestHash := hex.EncodeToString(digest[:])
			raw, err := p.GetDB().Read(key)
			if errors.Is(err, indexer.ErrKeyNotFound) {
				candidate, prepareErr := rgb.makeRGB11LaunchGenesis(static, request, supply, owner, requestHash)
				raw, err = p.reserveRGB11LaunchGenesis(rgb, key, candidate, prepareErr)
			}
			if err != nil {
				return nil, err
			}
			var record rgb11LaunchPoolGenesis
			if json.Unmarshal(raw, &record) != nil || record.Version != 1 || record.Owner != owner ||
				record.RequestHash != requestHash || record.Source == nil {
				return nil, fmt.Errorf("RGB11 launchpool request ID is immutable")
			}
			if err := record.validate(); err != nil {
				return nil, err
			}
			if _, err := rgb.ImportRGB11Contract(ctx, record.Genesis); err != nil {
				return nil, err
			}
			result := record.Contract
			return &result, nil
		})
}

func (rgb *rgb11Manager) makeRGB11LaunchGenesis(static LaunchPoolContract, request RGB11IssueRequest,
	supply *Decimal, owner, requestHash string) (rgb11LaunchPoolGenesis, error) {
	selected, err := rgb.selectRGB11IssueOutpoints(1, request.MinConfirmations)
	if err != nil {
		return rgb11LaunchPoolGenesis{}, err
	}
	allocations, err := rgb11IssueAllocations(selected, request.Amounts)
	if err != nil {
		return rgb11LaunchPoolGenesis{}, err
	}
	issued, err := coreissuance.Issue(coreissuance.Spec{Kind: schemas.NIA, Network: rgb11IssuanceNetwork(GetChainParam()),
		Ticker: request.Ticker, Name: request.Name, Details: request.Details, Precision: request.Precision,
		Terms: request.Terms, Allocations: allocations, RejectListURL: request.RejectListURL})
	if err != nil {
		return rgb11LaunchPoolGenesis{}, err
	}
	genesis, err := coreconsignment.EncodeFile(issued.Container)
	if err != nil {
		return rgb11LaunchPoolGenesis{}, err
	}
	asset, err := rgb11wallet.NewContractAssetKey(issued.Container.ContractID, indexer.ASSET_TYPE_FT, request.Ticker)
	if err != nil {
		return rgb11LaunchPoolGenesis{}, err
	}
	utxo, err := rgb.evidence.GetUTXO(selected[0])
	if err != nil {
		return rgb11LaunchPoolGenesis{}, fmt.Errorf("RGB11 issuance source unavailable: %w", err)
	}
	if utxo == nil || utxo.Confirmations < request.MinConfirmations {
		return rgb11LaunchPoolGenesis{}, ErrRGB11IssueUTXOUnavailable
	}
	source := indexer.NewTxOutput(utxo.Value)
	source.OutPointStr, source.OutValue.PkScript = selected[0], append([]byte(nil), utxo.PkScript...)
	source.Assets = indexer.TxAssets{{Name: asset, Amount: *supply.Clone()}}
	point, err := wire.NewOutPointFromString(selected[0])
	if err != nil || point.String() != selected[0] {
		return rgb11LaunchPoolGenesis{}, fmt.Errorf("invalid RGB11 launchpool issuance source")
	}
	identity := rgb11LaunchPoolIdentity{precision: int(request.Precision), genesisHash: sha256.Sum256(genesis), source: *point}
	static.AssetName = asset
	static.AssetDependencies = map[string][]byte{rgb11wallet.Protocol: identity.encode()}
	if err := static.CheckContent(); err != nil {
		return rgb11LaunchPoolGenesis{}, err
	}
	record := rgb11LaunchPoolGenesis{Version: 1, Owner: owner, RequestHash: requestHash,
		Contract: static, Genesis: genesis, Source: &rgb11ChannelOutputJSON{
			UtxoID: source.UtxoId, Outpoint: source.OutPointStr, Value: source.Value(),
			PkScript: source.OutValue.PkScript, Assets: source.Assets,
		}}
	if err := record.validate(); err != nil {
		return rgb11LaunchPoolGenesis{}, err
	}
	return record, nil
}

func (p *Manager) reserveRGB11LaunchGenesis(rgb *rgb11Manager, key []byte, record rgb11LaunchPoolGenesis,
	prepareErr error) ([]byte, error) {
	p.l1SendMu.Lock()
	defer p.l1SendMu.Unlock()

	// Another caller may have reserved this request while we queried Bitcoin.
	raw, err := p.GetDB().Read(key)
	if !errors.Is(err, indexer.ErrKeyNotFound) {
		return raw, err
	}
	if prepareErr != nil {
		return nil, prepareErr
	}
	point := record.Source.Outpoint
	changes, err := rgb.rgb11ExpectedChangeOutpoints()
	if err != nil {
		return nil, err
	}
	rgb.utxoLockerL1.Reload(rgb.wallet.GetAddress())
	free, err := rgb.rgb11IssuePointFree(point, changes)
	if err != nil {
		return nil, err
	}
	if !free {
		return nil, fmt.Errorf("%w: RGB11 launchpool issuance source is already reserved", ErrRGB11IssueUTXOUnavailable)
	}
	raw, err = json.Marshal(record)
	if err != nil {
		return nil, err
	}
	batch, err := NewAtomicWriteBatch(p.GetDB())
	if err != nil {
		return nil, err
	}
	defer batch.Close()
	for _, k := range [][]byte{key, rgb11LaunchPoolKey("asset", record.Source.Assets[0].Name.String()), rgb11LaunchPoolKey("source", point)} {
		if err := batch.Put(k, raw); err != nil {
			return nil, err
		}
	}
	if err := rgb.utxoLockerL1.persistProtectedInputs(batch, protectedInputSources{string(rgb11LaunchPoolKey("source", point)): {point: {}}}); err != nil {
		return nil, err
	}
	return raw, nil
}

// RGB11LaunchPublicGenesis returns the public registration payload for a prepared launch.
func (p *Manager) RGB11LaunchPublicGenesis(pool *LaunchPoolContract) ([]byte, error) {
	if pool == nil || pool.AssetName.Protocol != rgb11wallet.Protocol {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	identity, err := pool.rgb11LaunchPoolIdentity()
	if err != nil {
		return nil, err
	}
	raw, err := p.GetDB().Read(rgb11LaunchPoolKey("source", identity.source.String()))
	if err != nil {
		return nil, err
	}
	var record rgb11LaunchPoolGenesis
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, err
	}
	if err := record.validate(); err != nil {
		return nil, err
	}
	if record.Contract.Content() != pool.Content() {
		return nil, ErrRGB11PublicIdentityMismatch
	}
	return rgb11wallet.PublicRGB11Contract(record.Genesis)
}

func (rgb11STPProtocol) authorizeLaunchPoolAsset(p *LaunchPoolContractRunTime) error {
	if err := p.checkLaunchPoolAssetDependency(); err != nil {
		return err
	}
	manager := p.stp.GetWalletMgr()
	asset, err := manager.RGB11LocalAsset(&p.AssetName)
	if err != nil {
		return err
	}
	if p.isInitiator {
		raw, err := p.db.Read(rgb11LaunchPoolKey("asset", asset.String()))
		if err != nil {
			return fmt.Errorf("prepare the RGB genesis on the issuing core before deployment: %w", err)
		}
		var record rgb11LaunchPoolGenesis
		if json.Unmarshal(raw, &record) != nil || record.Contract.AssetName != p.AssetName ||
			!bytes.Equal(record.Contract.AssetDependencies[rgb11wallet.Protocol], p.AssetDependencies[rgb11wallet.Protocol]) ||
			record.Contract.MaxSupply != p.MaxSupply || record.Owner != hex.EncodeToString(p.LocalPubKey) {
			return fmt.Errorf("deployment does not match the issuing core's fixed genesis")
		}
		if err := record.validate(); err != nil {
			return err
		}
	}
	return nil
}

func (p *LaunchPoolContractRunTime) validateRGB11LaunchDeposit(ctx context.Context, deposit *RGB11ContractDeposit) error {
	identity, err := p.rgb11LaunchPoolIdentity()
	if err != nil {
		return err
	}
	if deposit == nil || deposit.Source == nil || deposit.Source.Output == nil || deposit.Intent.Recipient != p.Address() ||
		deposit.Intent.ContractURL != p.URL() || deposit.Intent.AssetName != p.AssetName.String() ||
		deposit.Intent.Amount != p.launchAssetAmount(p.MaxSupply).Value.String() {
		return fmt.Errorf("RGB launchpool installation changed fixed supply or destination")
	}
	proof, err := nativeproof.Decode(deposit.Source.PublicProof)
	if err != nil {
		return err
	}
	container, err := coreconsignment.Decode(proof.Consignment)
	if err != nil {
		return err
	}
	genesis, _, err := rgb11ContractFromValidatedHistory(proof.Consignment, container.ContractID)
	if err != nil {
		return err
	}
	h := sha256.Sum256(genesis)
	if h != identity.genesisHash {
		return fmt.Errorf("RGB launchpool installation changed its signed genesis")
	}
	if container.GenesisReport.Kind != schemas.NIA ||
		container.GenesisReport.FungibleAmounts[4000] != p.launchAssetAmount(p.MaxSupply).Value.Uint64() {
		return fmt.Errorf("RGB launchpool requires the complete fixed NIA supply")
	}
	if err := p.stp.GetWalletMgr().registerRGB11ContractBinding(p); err != nil {
		return err
	}
	result, err := p.stp.GetWalletMgr().validateRGB11ChannelSource(ctx, p.localWallet, p.Address(), deposit.Source, nativeproof.Prepared)
	if err != nil {
		return err
	}
	if result.Asset.Amount.Precision != identity.precision || result.Asset.Amount.Cmp(p.launchAssetAmount(p.MaxSupply)) != 0 {
		return fmt.Errorf("RGB launchpool RGB11 supply differs from its static contract")
	}
	initial := identity.source
	contractID, err := rgb11wallet.RGB11ContractIDHex(result.ContractID)
	if err != nil {
		return err
	}
	var root *schemas.InputRef
	for _, allocation := range result.History.HistoricalStates {
		if allocation.Outpoint.TxID == [32]byte(initial.Hash) && allocation.Outpoint.Vout == initial.Index &&
			hex.EncodeToString(allocation.Reference.OperationID[:]) == contractID &&
			allocation.Reference.AssignmentType == 4000 && allocation.State.Class == "fungible" &&
			allocation.State.Amount == p.launchAssetAmount(p.MaxSupply).Value.Uint64() {
			if root != nil {
				return fmt.Errorf("RGB launchpool has multiple full-supply issuance allocations")
			}
			ref := allocation.Reference
			root = &ref
		}
	}
	if root == nil {
		return fmt.Errorf("RGB launchpool transition does not consume its fixed issuance source")
	}
	return validateRGB11LaunchConsumption(result.History, *root, deposit.Source.Output.OutPointStr)
}

// A full-supply historical state is not by itself a consumption proof. Follow
// only the exact, core-validated input edges leading to the installing output.
func validateRGB11LaunchConsumption(history coreconsignment.HistoryReport, root schemas.InputRef, terminal string) error {
	point, err := wire.NewOutPointFromString(terminal)
	if err != nil {
		return err
	}
	inputs := make(map[[32]byte][]schemas.InputRef)
	consumers := make(map[schemas.InputRef][32]byte)
	for _, edge := range history.ValidatedConsumers {
		if old, exists := consumers[edge.Input]; exists {
			if old != edge.ConsumerOperationID {
				return fmt.Errorf("RGB launchpool source has conflicting consumers")
			}
			continue
		}
		consumers[edge.Input] = edge.ConsumerOperationID
		inputs[edge.ConsumerOperationID] = append(inputs[edge.ConsumerOperationID], edge.Input)
	}
	if _, consumed := consumers[root]; !consumed {
		return fmt.Errorf("RGB launchpool issuance source was not consumed")
	}
	visiting, reached := make(map[schemas.InputRef]bool), make(map[schemas.InputRef]bool)
	var visit func(schemas.InputRef) error
	visit = func(ref schemas.InputRef) error {
		if ref == root || reached[ref] {
			return nil
		}
		if visiting[ref] || len(inputs[ref.OperationID]) == 0 {
			return fmt.Errorf("RGB launchpool output is disconnected from its fixed issuance")
		}
		visiting[ref] = true
		for _, input := range inputs[ref.OperationID] {
			if err := visit(input); err != nil {
				return err
			}
		}
		delete(visiting, ref)
		reached[ref] = true
		return nil
	}
	found := false
	for _, allocation := range history.HistoricalStates {
		if allocation.Outpoint.TxID == [32]byte(point.Hash) && allocation.Outpoint.Vout == point.Index {
			if allocation.Reference == root {
				return fmt.Errorf("RGB launchpool did not transfer the issuance to its owners")
			}
			if err := visit(allocation.Reference); err != nil {
				return err
			}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("RGB launchpool installation output is absent from validated history")
	}
	return nil
}

// RGB11LaunchPoolInstallation permits only the fixed installing supply. It
// is also used by the authenticated action-result handler before activation.
func RGB11LaunchPoolInstallation(contract ContractRuntime, deposit *RGB11ContractDeposit) error {
	pool, ok := contract.(*LaunchPoolContractRunTime)
	if !ok || pool.AssetName.Protocol != rgb11wallet.Protocol || pool.HasRun != 0 {
		return fmt.Errorf("not an installing RGB launchpool")
	}
	return pool.validateRGB11LaunchDeposit(context.Background(), deposit)
}

func (p *Manager) prepareRGB11LaunchPoolDeposit(ctx context.Context, pool *LaunchPoolContractRunTime, feeRate int64) (*RGB11ContractDeposit, error) {
	var deposit *RGB11ContractDeposit
	prefix := []byte(GetDBKeyPrefix() + "rgb11-contract-deposit/" + _chain + "/send/")
	if err := p.GetDB().BatchRead(prefix, false, func(_, raw []byte) error {
		var record rgb11ContractDepositJournal
		if json.Unmarshal(raw, &record) != nil {
			return fmt.Errorf("invalid RGB11 deposit recovery record")
		}
		if record.Deposit.Intent.ContractURL != pool.URL() {
			return nil
		}
		if !record.DirectPeer || !bytes.Equal(record.OwnerPublicKey, pool.LocalPubKey) {
			return fmt.Errorf("launchpool installation has another issuer")
		}
		if deposit != nil {
			return fmt.Errorf("multiple issuance transfers claim the same launchpool")
		}
		copy := record.Deposit
		deposit = &copy
		return nil
	}); err != nil {
		return nil, err
	}
	if deposit == nil {
		var err error
		deposit, err = p.prepareRGB11ContractDeposit(ctx, pool, pool.Address(), pool.AssetName.String(),
			pool.launchAssetAmount(pool.MaxSupply).String(), feeRate, pool.localWallet, true)
		if err != nil {
			return nil, err
		}
	}
	if err := p.ReceiveRGB11ContractDeposit(ctx, pool, deposit); err != nil {
		return nil, err
	}
	return deposit, nil
}

func (rgb11STPProtocol) prepareLaunchPoolFunding(pool *LaunchPoolContractRunTime, feeRate int64) (*launchPoolFundingPlan, error) {
	identity, err := pool.rgb11LaunchPoolIdentity()
	if err != nil {
		return nil, err
	}
	manager := pool.stp.GetWalletMgr()
	ctx := context.Background()
	deposit, err := manager.prepareRGB11LaunchPoolDeposit(ctx, pool, feeRate)
	if err != nil {
		return nil, err
	}
	if _, err := manager.ResumeRGB11ContractDeposit(ctx, deposit.TransferID); err != nil {
		return nil, err
	}
	source := deposit.Source.Output
	return &launchPoolFundingPlan{
		issuanceTxID: identity.source.Hash.String(),
		fundingTxID:  strings.Split(source.OutPointStr, ":")[0],
		prepareAndPublishAnchor: func(resv ContractDeployResvIF) (*swire.MsgTx, error) {
			if _, err := manager.MaterializeRGB11ContractInput(ctx, pool, source.OutPointStr); err != nil {
				return nil, err
			}
			signed, err := resv.SignedDeployContractInvoice()
			if err != nil {
				return nil, err
			}
			memo, err := sindexer.NullDataScript(sindexer.CONTENT_TYPE_DEPLOYCONTRACT, signed)
			if err != nil {
				return nil, err
			}
			anchor, err := pool.loadRGB11LaunchAnchor()
			if err != nil {
				return nil, err
			}
			if anchor == nil {
				anchor, err = manager.CreateRGB11DepositAnchor(ctx, pool, pool.Address(), source, pool.GetAssetNameV2(), memo)
				if err != nil {
					return nil, err
				}
				if err := pool.saveRGB11LaunchAnchor(anchor); err != nil {
					return nil, err
				}
			}
			if err := pool.sendRGB11LaunchAnchor(ctx, anchor); err != nil {
				return nil, err
			}
			return anchor, nil
		},
	}, nil
}

func (p *LaunchPoolContractRunTime) verifyRGB11LaunchAnchor(req *wwire.RemoteSignMoreData_Contract) (*DealInfo, error) {
	p.mutex.RLock()
	installed := p.HasRun != 0
	p.mutex.RUnlock()
	if len(req.Tx) != 1 || req.Tx[0].L1Tx || !req.Tx[0].NotSign || req.Tx[0].Reason != "ascend" || installed {
		return nil, fmt.Errorf("invalid RGB11 launchpool anchor request")
	}
	tx, err := DecodeMsgTx_SatsNet(req.Tx[0].Tx)
	if err != nil {
		return nil, err
	}
	manager := p.stp.GetWalletMgr()
	data, _, err := CheckAnchorTxSig(tx, true)
	if err != nil {
		return nil, err
	}
	if _, err := manager.MaterializeRGB11ContractInput(context.Background(), p, data.Utxo); err != nil {
		return nil, err
	}
	dispatch, err := manager.prepareRGB11DepositDispatch(context.Background(), p, tx)
	if err != nil {
		return nil, err
	}
	signed, err := p.resv.SignedDeployContractInvoice()
	if err != nil {
		return nil, err
	}
	expected, err := sindexer.ParseSignedDeployContractInvoice(signed)
	if err != nil {
		return nil, err
	}
	count := 0
	for _, output := range tx.TxOut {
		kind, _, err := sindexer.ReadDataFromNullDataScript(output.PkScript)
		if err == nil && kind == sindexer.CONTENT_TYPE_DEPLOYCONTRACT {
			count++
		}
	}
	if count != 1 {
		return nil, fmt.Errorf("RGB11 launchpool anchor requires one signed deployment invoice")
	}
	// Local/remote signature fields are reversed in the peer's reservation.
	// CheckDeployTx authenticates both signatures in initiator order; compare
	// the unsigned payload with this reservation's already agreed identity.
	_, observed, err := p.CheckDeployTx(tx)
	if err != nil {
		return nil, err
	}
	if observed.ContractPath != expected.ContractPath || observed.DeployTime != expected.DeployTime ||
		!bytes.Equal(observed.ContractContent, expected.ContractContent) {
		return nil, fmt.Errorf("RGB11 launchpool anchor changed the signed deployment identity")
	}
	if dispatch != nil {
		if err := dispatch(0, []*swire.MsgTx{tx}); err != nil {
			return nil, err
		}
	}
	if err := p.saveRGB11LaunchAnchor(tx); err != nil {
		return nil, err
	}
	result := &DealInfo{Reason: "rgb11-launchpool-install", TxId: tx.TxID(), AssetName: p.GetAssetName(), TotalAmt: p.launchAssetAmount(p.MaxSupply)}
	if dispatch != nil {
		result.assetDepositDispatch = []func([]*swire.MsgTx) error{func(signed []*swire.MsgTx) error {
			return dispatch(0, signed)
		}}
	}
	return result, nil
}
