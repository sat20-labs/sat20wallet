//go:build js && wasm
// +build js,wasm

package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall/js"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/internal/browserdb"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/rgb11"
	"github.com/sirupsen/logrus"
)

const module = "sat20wallet_wasm"

var _mgr *wallet.Manager
var _callback interface{}
var managerLifecycleMu sync.Mutex
var managerAsyncTasks sync.WaitGroup
var managerClosing bool
var managerInitializing bool
var managerImportCtx context.Context
var cancelImportCtx context.CancelFunc

type AsyncTaskFunc func() (interface{}, int, string)

func createAsyncJsHandler(task AsyncTaskFunc) js.Func {
	managerLifecycleMu.Lock()
	if managerClosing {
		managerLifecycleMu.Unlock()
		return createUntrackedAsyncJsHandler(func() (interface{}, int, string) {
			return nil, -1, "Manager is closing"
		})
	}
	managerAsyncTasks.Add(1)
	managerLifecycleMu.Unlock()
	return createUntrackedAsyncJsHandler(func() (interface{}, int, string) {
		defer managerAsyncTasks.Done()
		return task()
	})
}

func createUntrackedAsyncJsHandler(task AsyncTaskFunc) js.Func {
	return js.FuncOf(func(this js.Value, args []js.Value) interface{} {
		resolve := args[0]
		// reject := args[1]

		var callback js.Func
		callback = js.FuncOf(func(this js.Value, args []js.Value) interface{} {
			callback.Release()
			go func() {
				defer func() {
					if r := recover(); r != nil {
						// Stack frames contain function/file/line information but no
						// wallet arguments or payloads. Keep the caller-facing error
						// compact while emitting enough context to distinguish an
						// exported-call panic from a whole-runtime exit.
						wallet.Log.Errorf("wasm async panic: %v\n%s", r, debug.Stack())
						result := createJsRet(nil, -1, fmt.Sprintf("wasm panic: %v", r))
						jsResult := js.Global().Get("Object").New()
						for key, value := range result {
							jsResult.Set(key, value)
						}
						resolve.Invoke(jsResult)
					}
				}()
				data, code, msg := task()
				result := createJsRet(data, code, msg)
				jsResult := js.Global().Get("Object").New()
				for key, value := range result {
					jsResult.Set(key, value)
				}
				resolve.Invoke(jsResult)
			}()
			return nil
		})
		js.Global().Call("setTimeout", callback, 0)

		return nil
	})
}

var createJsRet = func(data any, code int, msg string) map[string]any {
	result := map[string]any{
		"data": data,
		"code": code,
		"msg":  msg,
	}
	if failure, ok := data.(accountErrorData); ok && code != 0 {
		result["data"] = failure.data
		result["error_code"] = failure.code
	}
	return result
}

func jsonObject(value any) (map[string]any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(encoded, &result); err != nil {
		return nil, err
	}
	return result, nil
}

func registerWalletDataUpdateCallback() {
	dispatch := func(name string) {
		window := js.Global().Get("window")
		customEvent := js.Global().Get("CustomEvent")
		if window.Type() == js.TypeObject && customEvent.Type() == js.TypeFunction {
			window.Call("dispatchEvent", customEvent.New(name))
		}
	}
	_mgr.SetDKVSUpdateCallback(func() { dispatch("sat20:wallet-data-updated") })
	_mgr.SetLocalL1AssetUpdateCallback(func() { dispatch("sat20:l1-assets-updated") })
	_mgr.SetWalletCatalogUpdateCallback(func() { dispatch("sat20:wallet-catalog-updated") })
	_mgr.SetDKVSStatusUpdateCallback(func() { dispatch("sat20:account-status-updated") })
}

func parseIndexerConfig(indexer js.Value) (*common.Indexer, error) {
	// IndexerL1
	if indexer.Type() == js.TypeObject {
		var cfg common.Indexer
		if scheme := indexer.Get("Scheme"); scheme.Type() == js.TypeString {
			cfg.Scheme = scheme.String()
		} else {
			cfg.Scheme = "http"
		}
		if host := indexer.Get("Host"); host.Type() == js.TypeString {
			cfg.Host = host.String()
		} else {
			return nil, fmt.Errorf("Indexer.Host must be a string")
		}
		if proxy := indexer.Get("Proxy"); proxy.Type() == js.TypeString {
			cfg.Proxy = proxy.String()
		} else {
			cfg.Proxy = ""
		}
		return &cfg, nil
	}
	return nil, fmt.Errorf("Indexer must be an object")
}

func parseConfigFromJS(jsConfig js.Value) (*common.Config, error) {
	cfg := &common.Config{Mode: wallet.LIGHT_NODE}
	// Log
	if log := jsConfig.Get("Log"); log.Type() == js.TypeString {
		cfg.Log = log.String()
	} else {
		cfg.Log = "info"
	}

	if browserdb.PWA {
		hasOwn := js.Global().Get("Object").Get("prototype").Get("hasOwnProperty")
		if !hasOwn.Call("call", jsConfig, "Env").Bool() || !hasOwn.Call("call", jsConfig, "Chain").Bool() {
			return nil, fmt.Errorf("PWA requires explicit Env and Chain fields")
		}
	}

	// Env
	if env := jsConfig.Get("Env"); env.Type() == js.TypeString {
		cfg.Env = env.String()
	} else if browserdb.PWA {
		return nil, fmt.Errorf("PWA Env must be a string")
	} else {
		cfg.Env = "dev"
	}

	// Chain
	if chain := jsConfig.Get("Chain"); chain.Type() == js.TypeString {
		cfg.Chain = chain.String()
	} else if browserdb.PWA {
		return nil, fmt.Errorf("PWA Chain must be a string")
	} else {
		cfg.Chain = "testnet"
	}

	if browserdb.PWA {
		switch cfg.Env {
		case "dev", "test", "prd":
		default:
			return nil, fmt.Errorf("invalid PWA Env")
		}
		switch cfg.Chain {
		case "mainnet", "testnet":
		case "regtest":
			if cfg.Env != "dev" {
				return nil, fmt.Errorf("PWA regtest requires Env dev")
			}
		default:
			return nil, fmt.Errorf("invalid PWA Chain")
		}
	}

	// Peers
	if peers := jsConfig.Get("Peers"); peers.Type() == js.TypeObject && peers.InstanceOf(js.Global().Get("Array")) {
		length := peers.Length()
		cfg.Peers = make([]string, length)
		for i := 0; i < length; i++ {
			if peers.Index(i).Type() != js.TypeString {
				return nil, fmt.Errorf("Peer at index %d must be a string", i)
			}
			cfg.Peers[i] = peers.Index(i).String()
		}
	} else {
		return nil, fmt.Errorf("Peers must be an array of strings")
	}

	var err error
	indexerL1 := jsConfig.Get("IndexerL1")
	cfg.IndexerL1, err = parseIndexerConfig(indexerL1)
	if err != nil {
		return nil, fmt.Errorf("L1 indexer config should be set, %v", err)
	}
	slaveIndexerL1 := jsConfig.Get("SlaveIndexerL1")
	cfg.SlaveIndexerL1, _ = parseIndexerConfig(slaveIndexerL1)

	indexerL2 := jsConfig.Get("IndexerL2")
	cfg.IndexerL2, err = parseIndexerConfig(indexerL2)
	if err != nil {
		return nil, fmt.Errorf("L2 indexer config should be set, %v", err)
	}
	slaveIndexerL2 := jsConfig.Get("SlaveIndexerL2")
	cfg.SlaveIndexerL2, _ = parseIndexerConfig(slaveIndexerL2)
	if xap := jsConfig.Get("XAP"); !xap.IsUndefined() && !xap.IsNull() {
		cfg.XAP = &common.XAPAssetConfig{}
		if err := parseXAPConfig(xap, cfg.XAP); err != nil {
			return nil, fmt.Errorf("invalid XAP indexer configuration: %w", err)
		}
	}

	return cfg, nil
}

func initManager(this js.Value, p []js.Value) any {
	managerLifecycleMu.Lock()
	if managerClosing {
		managerLifecycleMu.Unlock()
		return createJsRet(nil, -1, "Manager is closing")
	}
	if managerInitializing {
		managerLifecycleMu.Unlock()
		return createJsRet(nil, -1, "Manager is initializing")
	}
	if _mgr != nil {
		managerLifecycleMu.Unlock()
		return createJsRet(nil, -1, "Manager is initialized")
	}
	managerLifecycleMu.Unlock()

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeObject {
		return createJsRet(nil, -1, "config parameter should be a object")
	}
	var cfg *common.Config
	cfg, err := parseConfigFromJS(p[0])
	if err != nil {
		return createJsRet(nil, -1, fmt.Sprintf("Failed to parse config: %v", err))
	}

	if p[1].Type() != js.TypeNumber {
		msg := "log level parameter should be a number, 0: Panic, 1: Fatal, 2: Error, 3: Warn, 4: Info, 5: Debug, 6: Trace"
		return createJsRet(nil, -1, msg)
	}

	logLevel := logrus.Level(p[1].Int())
	if logLevel > 6 {
		msg := "log level parameter should be a number, 0: Panic, 1: Fatal, 2: Error, 3: Warn, 4: Info, 5: Debug, 6: Trace"
		return createJsRet(nil, -1, msg)
	}
	wallet.Log.SetLevel(logLevel)

	// Reserve exactly once after config validation. The lock also orders this
	// Add against releaseManager setting managerClosing and starting Wait.
	managerLifecycleMu.Lock()
	if managerClosing {
		managerLifecycleMu.Unlock()
		return createJsRet(nil, -1, "Manager is closing")
	}
	if managerInitializing {
		managerLifecycleMu.Unlock()
		return createJsRet(nil, -1, "Manager is initializing")
	}
	if _mgr != nil {
		managerLifecycleMu.Unlock()
		return createJsRet(nil, -1, "Manager is initialized")
	}
	managerInitializing = true
	managerAsyncTasks.Add(1)
	managerLifecycleMu.Unlock()

	handler := createUntrackedAsyncJsHandler(func() (interface{}, int, string) {
		defer managerAsyncTasks.Done()
		defer func() {
			managerLifecycleMu.Lock()
			managerInitializing = false
			managerLifecycleMu.Unlock()
		}()

		storageScope := cfg.DB
		if browserdb.PWA {
			storageScope = cfg.Chain
		}
		db := wallet.NewKVDB(storageScope)
		if db == nil {
			wallet.Log.Errorf("NewKVDB failed")
			return nil, -1, "NewKVDB failed"
		}
		mgr := wallet.NewManager(cfg, db)
		if mgr == nil {
			if browserdb.PWA {
				_ = db.Close()
			}
			return nil, -1, "NewManager failed"
		}
		managerLifecycleMu.Lock()
		_mgr = mgr
		managerImportCtx, cancelImportCtx = context.WithCancel(context.Background())
		managerLifecycleMu.Unlock()
		registerWalletDataUpdateCallback()
		mgr.Start()
		wallet.Log.Info("Manager created")
		return nil, 0, "ok"
	})

	return js.Global().Get("Promise").New(handler)
}

func releaseManager(this js.Value, p []js.Value) any {
	managerLifecycleMu.Lock()
	if managerClosing {
		managerLifecycleMu.Unlock()
		return createJsRet(nil, -1, "Manager is closing")
	}
	if _mgr == nil {
		managerLifecycleMu.Unlock()
		return createJsRet(nil, -1, "Manager not initialized")
	}
	mgr := _mgr
	managerClosing = true
	if cancelImportCtx != nil {
		cancelImportCtx()
	}
	managerLifecycleMu.Unlock()
	handler := createUntrackedAsyncJsHandler(func() (interface{}, int, string) {
		managerAsyncTasks.Wait()
		managerLifecycleMu.Lock()
		if _mgr == mgr {
			_mgr = nil
		}
		managerLifecycleMu.Unlock()
		defer func() {
			managerLifecycleMu.Lock()
			managerClosing = false
			managerLifecycleMu.Unlock()
		}()
		mgr.Close()
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func startBTCLuckyMining(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	req := wallet.BTCLuckyMiningConfig{
		Jobs:             "1",
		LowPriority:      true,
		LowPrioritySleep: "1s",
	}
	if len(p) > 0 && p[0].Type() == js.TypeObject {
		if address := p[0].Get("rewardAddress"); address.Type() == js.TypeString {
			req.RewardAddress = address.String()
		}
		if jobs := p[0].Get("jobs"); jobs.Type() == js.TypeString {
			req.Jobs = jobs.String()
		}
		if lowPriority := p[0].Get("lowPriority"); lowPriority.Type() == js.TypeBoolean {
			req.LowPriority = lowPriority.Bool()
		}
		if sleep := p[0].Get("lowPrioritySleep"); sleep.Type() == js.TypeString {
			req.LowPrioritySleep = sleep.String()
		}
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		st, err := _mgr.StartBTCLuckyMining(req)
		if err != nil {
			return nil, -1, err.Error()
		}
		return jsSafeData(st), 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func stopBTCLuckyMining(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		return jsSafeData(_mgr.StopBTCLuckyMining()), 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getBTCLuckyMiningStatus(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		data := jsSafeData(_mgr.GetBTCLuckyMiningStatus())
		data["walletRewardAddress"] = _mgr.GetBTCLuckyWalletAddress()
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getBTCLuckyRewards(this js.Value, p []js.Value) any {
	manager := _mgr
	if manager == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	address := ""
	if len(p) > 0 {
		if p[0].Type() != js.TypeString {
			return createJsRet(nil, -1, "SatoshiNet reward address must be a string")
		}
		address = p[0].String()
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		rewards, err := manager.GetBTCLuckyRewardsForAddress(address)
		if manager != _mgr {
			return nil, -1, "Wallet changed during BTC lucky history refresh"
		}
		if err != nil {
			return nil, -1, err.Error()
		}
		encoded, err := json.Marshal(rewards)
		if err != nil {
			return nil, -1, err.Error()
		}
		var data any
		if err := json.Unmarshal(encoded, &data); err != nil {
			return nil, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func jsSafeData(v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return map[string]any{"error": err.Error()}
	}
	return out
}

func createWallet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "password parameter should be a string")
	}
	password := p[0].String()

	// id, mnemonic, err := _mgr.CreateWallet(password)
	// if err != nil {
	// 	return createJsRet(nil, -1, err.Error())
	// }
	// data := map[string]any{
	// 	"walletId": id,
	// 	"mnemonic": mnemonic,
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		id, mnemonic, err := _mgr.CreateWallet(password)
		if err != nil {
			return nil, -1, err.Error()
		}
		wallet.Log.Info("wallet created")
		return map[string]any{
			"walletId": fmt.Sprintf("%d", id),
			"mnemonic": mnemonic,
		}, 0, "ok"
	})

	return js.Global().Get("Promise").New(handler)
}

func createMonitorWallet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		id, err := _mgr.CreateMonitorWallet(address)
		if err != nil {
			return nil, -1, err.Error()
		}
		wallet.Log.Info("wallet created")
		return map[string]any{
			"walletId": fmt.Sprintf("%d", id),
		}, 0, "ok"
	})

	return js.Global().Get("Promise").New(handler)
}

func isWalletExist(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	// exist := _mgr.IsWalletExist()
	// return createJsRet(exist, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		exist := _mgr.IsWalletExist()
		return map[string]any{
			"exists": exist,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func validateMnemonic(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) != 2 || p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "Expected mnemonic and password strings")
	}
	raw, password := p[0].String(), p[1].String()
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.ValidateMnemonic(raw, password)
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := jsonObject(result)
		if err != nil {
			return nil, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

// The page owns the foreground request. Release also cancels it before
// waiting for tracked tasks, including a request in its retry delay.
func importRequestContext(signal js.Value) (context.Context, func(), error) {
	if signal.Type() != js.TypeObject || signal.Get("aborted").Type() != js.TypeBoolean ||
		signal.Get("addEventListener").Type() != js.TypeFunction || signal.Get("removeEventListener").Type() != js.TypeFunction {
		return nil, nil, errors.New("expected an AbortSignal")
	}
	managerLifecycleMu.Lock()
	parent := managerImportCtx
	managerLifecycleMu.Unlock()
	if parent == nil {
		return nil, nil, errors.New("Manager not initialized")
	}
	ctx, cancel := context.WithCancel(parent)
	listener := js.FuncOf(func(js.Value, []js.Value) any { cancel(); return nil })
	signal.Call("addEventListener", "abort", listener)
	if signal.Get("aborted").Bool() {
		cancel()
	}
	return ctx, func() {
		signal.Call("removeEventListener", "abort", listener)
		listener.Release()
		cancel()
	}, nil
}

func importWallet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "mnemonic parameter should be a string")
	}
	mnemonic := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "password parameter should be a string")
	}
	password := p[1].String()

	// id, err := _mgr.ImportWallet(mnemonic, password)
	// if err != nil {
	// 	return createJsRet(nil, -1, err.Error())
	// }
	// data := map[string]any{
	// 	"walletId": id,
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		var id int64
		var err error
		if len(p) == 3 {
			ctx, done, ctxErr := importRequestContext(p[2])
			if ctxErr != nil {
				return nil, -1, ctxErr.Error()
			}
			defer done()
			id, err = _mgr.ImportVerifiedRoot(ctx, mnemonic, password)
		} else {
			id, err = _mgr.ImportWallet(mnemonic, password)
		}
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{
			"walletId": fmt.Sprintf("%d", id),
			"address":  _mgr.GetWallet().GetAddress(),
		}, 0, "ok"
	})

	return js.Global().Get("Promise").New(handler)
}

func recoverAccountManagementFromRootMnemonic(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if (len(p) != 2 && len(p) != 3) || p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "expected mnemonic and password")
	}
	mnemonic, password := p[0].String(), p[1].String()
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		var accountID string
		var err error
		if len(p) == 3 {
			ctx, done, ctxErr := importRequestContext(p[2])
			if ctxErr != nil {
				return nil, -1, ctxErr.Error()
			}
			defer done()
			accountID, err = _mgr.DiscoverAccountRootForImport(ctx, mnemonic, password, true)
		} else {
			accountID, err = _mgr.DiscoverAccountRootForImport(context.Background(), mnemonic, password, false)
		}
		switch {
		case err == nil:
			walletID := ""
			if current := _mgr.GetWallet(); current != nil {
				walletID = fmt.Sprintf("%d", current.GetId())
			}
			return map[string]any{
				"status": "found", "code": wallet.RootAccountRecoveryCodeRecovered,
				"walletId": walletID, "accountId": accountID,
			}, 0, "ok"
		case errors.Is(err, wallet.ErrRootAccountNotFound):
			return map[string]any{
				"status": "not_found", "code": wallet.RootAccountRecoveryCodeNotFound,
				"accountId": accountID,
			}, 0, "ok"
		case errors.Is(err, wallet.ErrRootAccountDiscoveryPending):
			return map[string]any{
				"status": "pending", "code": wallet.RootAccountRecoveryCodePending,
				"accountId": accountID,
			}, 0, "ok"
		default:
			return nil, -1, err.Error()
		}
	})
	return js.Global().Get("Promise").New(handler)
}

func recoverAccountManagementFromCurrentWallet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) != 1 || p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "expected password")
	}
	password := p[0].String()
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		accountID, identityErr := _mgr.RootAccountID()
		if identityErr != nil {
			return nil, -1, identityErr.Error()
		}
		_, err := _mgr.RecoverAccountManagementFromCurrentWallet(context.Background(), password)
		switch {
		case err == nil:
			walletID := ""
			if current := _mgr.GetWallet(); current != nil {
				walletID = fmt.Sprintf("%d", current.GetId())
			}
			return map[string]any{
				"status": "found", "code": wallet.RootAccountRecoveryCodeRecovered,
				"walletId": walletID, "accountId": accountID,
			}, 0, "ok"
		case errors.Is(err, wallet.ErrRootAccountNotFound):
			return map[string]any{
				"status": "not_found", "code": wallet.RootAccountRecoveryCodeNotFound,
				"accountId": accountID,
			}, 0, "ok"
		case errors.Is(err, wallet.ErrRootAccountDiscoveryPending):
			return map[string]any{
				"status": "pending", "code": wallet.RootAccountRecoveryCodePending,
				"accountId": accountID,
			}, 0, "ok"
		default:
			return nil, -1, err.Error()
		}
	})
	return js.Global().Get("Promise").New(handler)
}

func importWalletWithPrivKey(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "private key parameter should be a hex string")
	}
	mnemonic := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "password parameter should be a string")
	}
	password := p[1].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		id, err := _mgr.ImportWalletWithPrivateKey(mnemonic, password)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{
			"walletId": fmt.Sprintf("%d", id),
			"address":  _mgr.GetWallet().GetAddress(),
		}, 0, "ok"
	})

	return js.Global().Get("Promise").New(handler)
}

func unlockWallet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "password parameter should be a string")
	}
	password := p[0].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		id, err := _mgr.UnlockWallet(password)
		if err != nil {
			switch {
			case errors.Is(err, wallet.ErrWalletRecordMissing):
				wallet.Log.Infof("Wallet unlock failed: %v", err)
				return accountErrorData{code: "WALLET_RECORD_MISSING"}, -1, wallet.ErrWalletRecordMissing.Error()
			case errors.Is(err, wallet.ErrWalletRecordRead):
				wallet.Log.Infof("Wallet unlock failed: %v", err)
				return accountErrorData{code: "WALLET_RECORD_READ_FAILED"}, -1, wallet.ErrWalletRecordRead.Error()
			case errors.Is(err, wallet.ErrWalletPassword):
				return accountErrorData{code: "WALLET_PASSWORD_INCORRECT"}, -1, "password is incorrect"
			}
			return nil, -1, err.Error()
		}
		return map[string]any{
			"walletId": fmt.Sprintf("%d", id),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getAllWallets(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		ids := _mgr.GetAllWallets()

		type WalletIdAndAccounts struct {
			Id       string
			Accounts int
		}
		result := make([]*WalletIdAndAccounts, 0)
		for k, v := range ids {
			result = append(result, &WalletIdAndAccounts{Id: fmt.Sprintf("%d", k), Accounts: v})
		}
		sort.Slice(result, func(i, j int) bool {
			return result[i].Id < result[j].Id
		})
		return map[string]any{
			"walletIds": result,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getWalletCatalog(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		snapshot, err := _mgr.GetWalletCatalogSnapshot()
		if err != nil {
			return nil, -1, err.Error()
		}
		data := jsSafeData(map[string]any{"wallets": snapshot.Wallets,
			"current_wallet_id":     fmt.Sprintf("%d", snapshot.CurrentWalletID),
			"current_account_index": snapshot.CurrentAccountIndex, "root_account_id": snapshot.RootAccountID})
		if message, ok := data["error"].(string); ok {
			return nil, -1, message
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func deleteWallet(this js.Value, p []js.Value) any {
	if _mgr == nil || len(p) < 1 || p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "wallet id must be a string")
	}
	id, err := strconv.ParseInt(p[0].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.DeleteWallet(id); err != nil {
			return nil, -1, err.Error()
		}
		return jsSafeData(map[string]any{"wallets": _mgr.GetWalletCatalog()}), 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func updateWalletName(this js.Value, p []js.Value) any {
	if _mgr == nil || len(p) < 2 || p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "wallet id and name must be strings")
	}
	id, err := strconv.ParseInt(p[0].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	name := p[1].String()
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.UpdateWalletName(id, name); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func ensureAccount(this js.Value, p []js.Value) any {
	if _mgr == nil || len(p) < 3 || p[0].Type() != js.TypeString ||
		p[1].Type() != js.TypeNumber || p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "wallet id, account index and name are required")
	}
	id, err := strconv.ParseInt(p[0].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	index := uint32(p[1].Int())
	if p[1].Float() != float64(index) {
		return createJsRet(nil, -1, "account index must be an unsigned integer")
	}
	name := p[2].String()
	did := ""
	if len(p) > 3 && p[3].Type() == js.TypeString {
		did = p[3].String()
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.EnsureAccount(id, index, name, did); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func updateAccountMetadata(this js.Value, p []js.Value) any {
	if _mgr == nil || len(p) < 3 || p[0].Type() != js.TypeString ||
		p[1].Type() != js.TypeNumber || p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "wallet id, account index and name are required")
	}
	id, err := strconv.ParseInt(p[0].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	index := uint32(p[1].Int())
	if p[1].Float() != float64(index) {
		return createJsRet(nil, -1, "account index must be an unsigned integer")
	}
	name := p[2].String()
	did := ""
	if len(p) > 3 && p[3].Type() == js.TypeString {
		did = p[3].String()
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.UpdateAccountMetadata(id, index, name, did); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func switchWallet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "Id parameter should be string")
	}
	id := p[0].String()
	i, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "password parameter should be a string")
	}
	password := p[1].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		err := _mgr.SwitchWallet(i, password)
		if err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func changePassword(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "password parameter should be a string")
	}
	oldps := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "password parameter should be a string")
	}
	newps := p[1].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		err := _mgr.ChangePassword(oldps, newps)
		if err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func switchAccount(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}
	if p[0].Type() != js.TypeNumber {
		return createJsRet(nil, -1, "Id parameter should be a number")
	}
	id := uint32(p[0].Int())
	if p[0].Float() != float64(id) {
		return createJsRet(nil, -1, "account index must be an unsigned integer")
	}

	// _mgr.SwitchAccount(uint32(id))
	// return createJsRet(nil, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.SwitchAccount(id); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func switchChain(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "chain parameter should be a string")
	}
	chain := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "password parameter should be a string")
	}
	password := p[1].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		err := _mgr.SwitchChain(chain, password)
		if err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getMnemonic(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "Id parameter should be a string")
	}
	id := p[0].String()
	i, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "password should be a string")
	}
	password := p[1].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		mnemonic := _mgr.GetMnemonic(i, password)
		return map[string]any{
			"mnemonic": mnemonic,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getWalletAddress(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}
	if p[0].Type() != js.TypeNumber {
		return createJsRet(nil, -1, "Id parameter should be a number")
	}
	id := uint32(p[0].Int())
	if p[0].Float() != float64(id) {
		return createJsRet(nil, -1, "account index must be an unsigned integer")
	}
	query, err := xapQueryArgs(p, 1)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if query.Protocol == "xap" {
		return xapReadPromise(func(manager *wallet.Manager) (any, error) {
			recipient, err := manager.XAPReceive(id)
			return map[string]any{"protocol": "xap", "recipient": recipient}, err
		})
	}

	// wallet := _mgr.GetWallet()
	// if wallet == nil {
	// 	return createJsRet(nil, -1, "wallet is nil")
	// }
	// data := map[string]any{
	// 	"address": wallet.GetAddress(uint32(id)),
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		wallet := _mgr.GetWallet()
		if wallet == nil {
			return nil, -1, "wallet is nil"
		}
		return map[string]any{
			"address": wallet.GetAddressByIndex(id),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getWalletPubkey(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}
	if p[0].Type() != js.TypeNumber {
		return createJsRet(nil, -1, "Id parameter should be a number")
	}
	id := uint32(p[0].Int())
	if p[0].Float() != float64(id) {
		return createJsRet(nil, -1, "account index must be an unsigned integer")
	}

	// pubkey := _mgr.GetPublicKey(uint32(id))
	// data := map[string]any{
	// 	"pubKey": hex.EncodeToString(pubkey),
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		pubkey := _mgr.GetPublicKey(id)
		return map[string]any{
			"pubKey": hex.EncodeToString(pubkey),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getChannelAddrByPeerPubkey(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "pubkey parameter should be a string")
	}
	pubkey := p[0].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channelAddr, peerAddr, err := _mgr.GetChannelAddrByPeerPubkey(pubkey)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{
			"channelAddr": channelAddr,
			"peerAddr":    peerAddr,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func openChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	utxoList, err := getStringVector(p[2])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[3].Type() != js.TypeString {
		return createJsRet(nil, -1, "memo parameter should be a string")
	}

	feeRate, err := strconv.ParseInt(p[0].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	amt, err := strconv.ParseInt(p[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	memo := p[3].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channel, err := _mgr.OpenChannel(feeRate, amt, utxoList, memo)
		if err != nil {
			wallet.Log.Errorf("OpenChannel error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"channel": channel}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func previewOpenChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}

	feeRate, err := strconv.ParseInt(p[0].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	amt, err := strconv.ParseInt(p[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		info, err := _mgr.PreviewOpenChannel(feeRate, amt)
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := jsonObject(info)
		if err != nil {
			return nil, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func closeChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel parameter should be a string")
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate, err := strconv.ParseInt(p[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[2].Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "force parameter should be a boolean")
	}
	channel := p[0].String()
	force := p[2].Bool()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		closeTxId, deAnchorTxId, err := _mgr.CloseChannel(channel, feeRate, force)
		if err != nil {
			wallet.Log.Errorf("CloseChannel error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{
			"closeTxId":    closeTxId,
			"deAnchorTxId": deAnchorTxId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func channelData(channel *wallet.Channel) (map[string]any, error) {
	if channel == nil {
		return nil, fmt.Errorf("channel is nil")
	}
	info := _mgr.GetChannelInfo(channel)
	channelJSON, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"address":   info.Address,
		"channelId": info.ChannelId,
		"status":    info.Status,
		"json":      string(channelJSON),
	}, nil
}

func getChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel parameter should be a string")
	}
	channelID := p[0].String()
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		data, err := channelData(_mgr.FindChannel(channelID))
		if err != nil {
			return nil, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getCurrentChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	// Channel writers may hold the lock while awaiting IndexedDB callbacks.
	// Yield the JavaScript event loop before waiting for that lock.
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		data, err := channelData(_mgr.GetCurrentChannel())
		if err != nil {
			return nil, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getChannelStatus(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel parameter should be a string")
	}
	channelID := p[0].String()
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		return _mgr.GetChannelStatus(channelID), 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getAllChannels(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channels := _mgr.GetAllChannels()
		result := make([]*wallet.ChannelInfo, 0, len(channels))
		for _, c := range channels {
			result = append(result, _mgr.GetChannelInfo(c))
		}
		channelsJSON, err := json.Marshal(result)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"channels": string(channelsJSON)}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func reservationStatus(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected reservation id parameter")
	}

	var id int64
	var err error
	switch p[0].Type() {
	case js.TypeNumber:
		id = int64(p[0].Int())
	case js.TypeString:
		id, err = strconv.ParseInt(strings.TrimSpace(p[0].String()), 10, 64)
		if err != nil {
			return createJsRet(nil, -1, err.Error())
		}
	default:
		return createJsRet(nil, -1, "reservation id parameter should be a number or string")
	}

	resv := _mgr.GetResv(id)
	if resv == nil {
		return createJsRet(nil, -1, "reservation not found")
	}
	data := map[string]interface{}{
		"reservation_id": resv.GetId(),
		"type":           resv.GetType(),
		"status":         int(resv.GetStatus()),
	}
	buf, err := wallet.PublicReservationPayload(resv)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if len(buf) != 0 {
		data["json"] = string(buf)
	}
	return createJsRet(data, 0, "ok")
}

func resumeLockWithExpandFromL1Tx(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected reservation id and L1 transaction id")
	}
	id, err := strconv.ParseInt(strings.TrimSpace(p[0].String()), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "L1 transaction id parameter should be a string")
	}
	if err := _mgr.ResumeLockWithExpandFromL1Tx(id, strings.TrimSpace(p[1].String())); err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	return createJsRet(map[string]interface{}{"reservation_id": id}, 0, "ok")
}

func safetyJSONData(value any) (map[string]any, error) {
	buf, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return map[string]any{"json": string(buf)}, nil
}

func safetyChannelIDArg(p []js.Value) (string, error) {
	if len(p) > 0 && p[0].Type() == js.TypeString {
		channelID := strings.TrimSpace(p[0].String())
		if channelID != "" {
			return channelID, nil
		}
	}
	channel := _mgr.GetCurrentChannel()
	if channel == nil {
		return "", fmt.Errorf("expected channel id parameter")
	}
	return channel.ChannelId, nil
}

func safetyCommitTxIDArg(p []js.Value) (string, error) {
	if len(p) < 2 || p[1].Type() != js.TypeString || strings.TrimSpace(p[1].String()) == "" {
		return "", fmt.Errorf("expected commit txid parameter")
	}
	return strings.TrimSpace(p[1].String()), nil
}

func safetySnapshot(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channelID, err := safetyChannelIDArg(p)
		if err != nil {
			return nil, -1, err.Error()
		}
		snapshot, err := _mgr.SafetySnapshot(channelID)
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := safetyJSONData(snapshot)
		if err != nil {
			return nil, -1, err.Error()
		}
		data["channel_id"] = snapshot.ChannelId
		data["status"] = snapshot.Status
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func commitmentExport(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channelID, err := safetyChannelIDArg(p)
		if err != nil {
			return nil, -1, err.Error()
		}
		exported, err := _mgr.CommitmentExport(channelID)
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := safetyJSONData(exported)
		if err != nil {
			return nil, -1, err.Error()
		}
		data["channel_id"] = exported.ChannelId
		data["commit_height"] = exported.CommitHeight
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func punishStatus(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channelID, err := safetyChannelIDArg(p)
		if err != nil {
			return nil, -1, err.Error()
		}
		items, err := _mgr.PunishStatus(channelID)
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := safetyJSONData(items)
		if err != nil {
			return nil, -1, err.Error()
		}
		data["channel_id"] = channelID
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func punishBuild(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channelID, err := safetyChannelIDArg(p)
		if err != nil {
			return nil, -1, err.Error()
		}
		commitTxID, err := safetyCommitTxIDArg(p)
		if err != nil {
			return nil, -1, err.Error()
		}
		info, err := _mgr.BuildPunishTx(channelID, commitTxID)
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := safetyJSONData(info)
		if err != nil {
			return nil, -1, err.Error()
		}
		data["channel_id"] = info.ChannelId
		data["commit_txid"] = info.CommitTxId
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func punishBroadcast(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	channelID, err := safetyChannelIDArg(p)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	commitTxID, err := safetyCommitTxIDArg(p)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.TestBroadcastPunishTx(channelID, commitTxID)
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := safetyJSONData(result)
		if err != nil {
			return nil, -1, err.Error()
		}
		data["channel_id"] = result.ChannelId
		data["commit_txid"] = result.CommitTxId
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func forceClosePlan(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channelID, err := safetyChannelIDArg(p)
		if err != nil {
			return nil, -1, err.Error()
		}
		plan, err := _mgr.ForceClosePlan(channelID)
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := safetyJSONData(plan)
		if err != nil {
			return nil, -1, err.Error()
		}
		data["channel_id"] = plan.ChannelId
		data["commit_txid"] = plan.CommitTxId
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func sweepBuild(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	channelID, err := safetyChannelIDArg(p)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	expectedCommitTxID := ""
	if len(p) > 1 && p[1].Type() == js.TypeString {
		expectedCommitTxID = strings.TrimSpace(p[1].String())
	}
	height, broadcast := 0, false
	if len(p) > 2 {
		switch p[2].Type() {
		case js.TypeNumber:
			height = p[2].Int()
		case js.TypeString:
			if raw := strings.TrimSpace(p[2].String()); raw != "" {
				height, err = strconv.Atoi(raw)
				if err != nil {
					return createJsRet(nil, -1, err.Error())
				}
			}
		default:
			return createJsRet(nil, -1, "height parameter should be a number or string")
		}
	}
	if len(p) > 3 && p[3].Type() == js.TypeBoolean {
		broadcast = p[3].Bool()
	}
	if broadcast {
		return createJsRet(nil, -1, "sweep broadcasting is owned by the SDK force-close monitor")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.BuildSweepTx(channelID, height)
		if err != nil {
			return nil, -1, err.Error()
		}
		if expectedCommitTxID != "" && result.CommitTxId != expectedCommitTxID {
			return nil, -1, fmt.Sprintf("sweep commit txid mismatch: expected %s got %s", expectedCommitTxID, result.CommitTxId)
		}
		data, err := safetyJSONData(result)
		if err != nil {
			return nil, -1, err.Error()
		}
		data["channel_id"] = result.ChannelId
		data["sweep_txid"] = result.SweepTxId
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func unlockFromChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel parameter should be a string")
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "assetName parameter should be a string")
	}
	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	feeUtxoList, err := getStringVector(p[3])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	channel := p[0].String()
	assetName := p[1].String()
	amt := p[2].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		unlockTxId, _, err := _mgr.UnlockFromChannel(channel, "", assetName, amt, feeUtxoList, nil)
		if err != nil {
			wallet.Log.Errorf("UnlockFromChannel error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"unlockTxId": unlockTxId}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func lockToChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 5 {
		return createJsRet(nil, -1, "Expected 5 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel Id parameter should be a string")
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "assetName parameter should be a string")
	}
	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	utxoList, err := getStringVector(p[3])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	feeList, err := getStringVector(p[4])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	channel := p[0].String()
	assetName := p[1].String()
	amt := p[2].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		lockTxId, _, err := _mgr.LockToChannel(channel, assetName, amt, utxoList, feeList, nil)
		if err != nil {
			wallet.Log.Errorf("LockToChannel error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"lockTxId": lockTxId}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func lockToChannelWithExpand(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel Id parameter should be a string")
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "assetName parameter should be a string")
	}
	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	if p[3].Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate, err := strconv.ParseInt(p[3].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	channel := p[0].String()
	assetName := p[1].String()
	amt := p[2].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		lockTxId, id, err := _mgr.LockToChannelWithExpand(channel, assetName, amt, feeRate)
		if err != nil {
			wallet.Log.Errorf("LockToChannelWithExpand error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"lockTxId": lockTxId, "id": id}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func batchUnlockFromChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 5 {
		return createJsRet(nil, -1, "Expected 5 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel parameter should be a string")
	}
	destAddr, err := getStringVector(p[1])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "assetName parameter should be a string")
	}
	if p[3].Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	feeUtxos, err := getStringVector(p[4])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	channel := p[0].String()
	assetName := p[2].String()
	amt := p[3].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, id, err := _mgr.BatchUnlockFromChannel(channel, destAddr, assetName, amt, feeUtxos, nil, "", nil)
		if err != nil {
			wallet.Log.Errorf("BatchUnlockFromChannel error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"unlockTxId": txId, "id": id}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func batchUnlockFromChannelV2(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 5 {
		return createJsRet(nil, -1, "Expected 5 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel parameter should be a string")
	}
	destAddr, err := getStringVector(p[1])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "assetName parameter should be a string")
	}
	amtVect, err := getStringVector(p[3])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	feeUtxos, err := getStringVector(p[4])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	channel := p[0].String()
	assetName := p[2].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, id, err := _mgr.BatchUnlockFromChannelV2(channel, destAddr, assetName, amtVect, feeUtxos, nil, "", nil)
		if err != nil {
			wallet.Log.Errorf("BatchUnlockFromChannelV2 error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"unlockTxId": txId, "id": id}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func expandChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString || p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel, assetName and utxo parameters should be strings")
	}
	channel := p[0].String()
	assetName := p[1].String()
	utxo := p[2].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, amt, id, err := _mgr.ExpandChannel(channel, assetName, utxo, "", nil)
		if err != nil {
			wallet.Log.Errorf("ExpandChannel error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"txId": txId, "amount": amt, "id": id}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func expandChannel_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel and assetName parameters should be strings")
	}
	utxos, err := getStringVector(p[2])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	channel := p[0].String()
	assetName := p[1].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		amt, err := _mgr.ExpandChannel_SatsNet(channel, assetName, utxos)
		if err != nil {
			wallet.Log.Errorf("ExpandChannel_SatsNet error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"amount": amt}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func expandAll_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel and assetName parameters should be strings")
	}
	channel := p[0].String()
	assetName := p[1].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		amt, err := _mgr.ExpandAll_SatsNet(channel, assetName)
		if err != nil {
			wallet.Log.Errorf("ExpandAll_SatsNet error: %v", err)
			return map[string]interface{}{"amount": amt}, -1, err.Error()
		}
		return map[string]interface{}{"amount": amt}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func expandAsset(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel and assetName parameters should be strings")
	}
	channel := p[0].String()
	assetName := p[1].String()
	var progress func(string, int, int)
	if len(p) > 2 {
		callback := p[2]
		if callback.Type() != js.TypeFunction {
			return createJsRet(nil, -1, "expansion progress callback must be a function")
		}
		progress = func(asset string, index, total int) {
			defer func() {
				if r := recover(); r != nil {
					wallet.Log.Warnf("Expansion progress callback failed: %v", r)
				}
			}()
			callback.Invoke(asset, index, total)
		}
	}

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		txIds, amt, err := _mgr.ExpandAssetWithProgress(channel, assetName, progress)
		ids := make([]any, len(txIds))
		for i, id := range txIds {
			ids[i] = id
		}
		data := map[string]any{"txIds": ids, "amount": amt}
		if err != nil {
			wallet.Log.Errorf("ExpandAsset error: %v", err)
			return data, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func reopenChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 || p[0].Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "expandAll parameter should be a boolean")
	}
	expandAll := p[0].Bool()
	var channelID, parentID string
	if len(p) != 1 {
		if len(p) != 3 || p[1].Type() != js.TypeString || p[2].Type() != js.TypeString {
			return createJsRet(nil, -1, "Expected the reviewed channel and parent transaction IDs")
		}
		channelID, parentID = p[1].String(), p[2].String()
		if channelID == "" || parentID == "" || expandAll {
			return createJsRet(nil, -1, "Invalid reviewed channel reopen request")
		}
	}

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		var txId string
		var err error
		if channelID != "" {
			txId, err = _mgr.ReopenChannelWithFunds(channelID, parentID)
		} else {
			txId, err = _mgr.ReopenChannel(expandAll)
		}
		if err != nil {
			wallet.Log.Errorf("ReopenChannel error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"txId": txId}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getChannelOverview(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		view, err := _mgr.GetChannelOverview()
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := jsonObject(view)
		if err != nil {
			return nil, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func previewChannelFunding(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		view, err := _mgr.PreviewChannelFunding()
		if err != nil {
			return nil, -1, err.Error()
		}
		data, err := jsonObject(view)
		if err != nil {
			return nil, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func rebuildChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, err := _mgr.RebuildChannel()
		if err != nil {
			wallet.Log.Errorf("RebuildChannel error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"txId": txId}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func restoreChannel(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 || p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel parameter should be a string")
	}
	channelID := p[0].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		channel, err := _mgr.RestoreChannel(channelID)
		if err != nil {
			wallet.Log.Errorf("RestoreChannel error: %v", err)
			return nil, -1, err.Error()
		}
		data, err := channelData(channel)
		if err != nil {
			return nil, -1, err.Error()
		}
		return data, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func splicingIn(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 6 {
		return createJsRet(nil, -1, "Expected 6 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel Id parameter should be a string")
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "assetName parameter should be a string")
	}
	utxos, err := getStringVector(p[2])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	fees, err := getStringVector(p[3])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[4].Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate, err := strconv.ParseInt(p[4].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[5].Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	channel := p[0].String()
	assetName := p[1].String()
	amt := p[5].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, id, err := _mgr.SplicingIn(channel, assetName, amt,
			utxos, fees, nil, nil, feeRate, wallet.SPLICING_REASON_LOCAL)
		if err != nil {
			wallet.Log.Errorf("SplicingIn error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"txId": txId, "resvId": id}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func splicingOut(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 6 {
		return createJsRet(nil, -1, "Expected 6 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel Id parameter should be a string")
	}
	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "destAddr parameter should be a string")
	}
	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "assetName parameter should be a string")
	}
	fees, err := getStringVector(p[3])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[4].Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate, err := strconv.ParseInt(p[4].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	if p[5].Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	channel := p[0].String()
	destAddr := p[1].String()
	assetName := p[2].String()
	amt := p[5].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, id, err := _mgr.SplicingOut(channel, destAddr, assetName, amt,
			fees, nil, nil, feeRate, wallet.SPLICING_REASON_LOCAL, nil)
		if err != nil {
			wallet.Log.Errorf("SplicingOut error: %v", err)
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"txId": txId, "resvId": id}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getNodePubKey(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	// result := _mgr.GetNodePubKey()
	// // jsBytes := js.Global().Get("Uint8Array").New(len(result))
	// // js.CopyBytesToJS(jsBytes, result)
	// data := map[string]any{
	// 	"nodePubKey": hex.EncodeToString(result),
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result := _mgr.GetNodePubKey()
		return map[string]any{
			"nodePubKey": hex.EncodeToString(result),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func signMessage(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	// jsBytes := p[0]
	// goBytes := make([]byte, jsBytes.Length())
	// js.CopyBytesToGo(goBytes, jsBytes)
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "message parameter should be a string")
	}
	msg := p[0].String()

	// result, err := _mgr.SignMessage(msgBytes)
	// if err != nil {
	// 	return createJsRet(nil, -1, err.Error())
	// }

	// jsBytes = js.Global().Get("Uint8Array").New(len(result))
	// js.CopyBytesToJS(jsBytes, result)
	// data := map[string]any{
	// 	"signature": hex.EncodeToString(result),
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.SignWalletMessage(msg)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{
			"signature": base64.StdEncoding.EncodeToString(result),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func signData(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	// jsBytes := p[0]
	// goBytes := make([]byte, jsBytes.Length())
	// js.CopyBytesToGo(goBytes, jsBytes)
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "message parameter should be a string")
	}
	msg := p[0].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		// 一般前端给json序列化后的string，直接转成[]byte
		result, err := _mgr.SignMessage([]byte(msg))
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{
			"signature": hex.EncodeToString(result),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func signPsbt(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a hex string")
	}
	psbtHex := p[0].String()

	if p[1].Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "extract parameter should be a bool")
	}
	extract := p[1].Bool()

	// result, err := _mgr.SignPsbt(psbtHex)
	// if err != nil {
	// 	return createJsRet(nil, -1, err.Error())
	// }
	// data := map[string]any{
	// 	"psbt": result,
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.SignPsbt(psbtHex, extract)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]any{
			"psbt": result,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func signPsbts(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	psbtsHex, err := getStringVector(p[0])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	if p[1].Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "extract parameter should be a bool")
	}
	extract := p[1].Bool()

	// result, err := _mgr.SignPsbt(psbtHex)
	// if err != nil {
	// 	return createJsRet(nil, -1, err.Error())
	// }
	// data := map[string]any{
	// 	"psbt": result,
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.SignPsbts(psbtsHex, extract)
		if err != nil {
			return nil, -1, err.Error()
		}

		r := make([]interface{}, 0, len(result))
		for _, psbt := range result {
			r = append(r, psbt)
		}

		return map[string]any{
			"psbts": r,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func signPsbt_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a hex string")
	}
	psbtHex := p[0].String()

	if p[1].Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "extract parameter should be a bool")
	}
	extract := p[1].Bool()

	// result, err := _mgr.SignPsbt_SatsNet(psbtHex)
	// if err != nil {
	// 	return createJsRet(nil, -1, err.Error())
	// }
	// data := map[string]any{
	// 	"psbt": result,
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.SignPsbt_SatsNet(psbtHex, extract)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{
			"psbt": result,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func signPsbts_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	psbtsHex, err := getStringVector(p[0])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	if p[1].Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "extract parameter should be a bool")
	}
	extract := p[1].Bool()

	// result, err := _mgr.SignPsbt(psbtHex)
	// if err != nil {
	// 	return createJsRet(nil, -1, err.Error())
	// }
	// data := map[string]any{
	// 	"psbt": result,
	// }
	// return createJsRet(data, 0, "ok")

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.SignPsbts_SatsNet(psbtsHex, extract)
		if err != nil {
			return nil, -1, err.Error()
		}

		r := make([]interface{}, 0, len(result))
		for _, psbt := range result {
			r = append(r, psbt)
		}

		return map[string]any{
			"psbts": r,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func extractTxFromPsbt(this js.Value, p []js.Value) any {

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a hex string")
	}
	psbtHex := p[0].String()

	result, err := wallet.ExtractTxFromPsbt(psbtHex)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	data := map[string]any{
		"tx": result,
	}

	return createJsRet(data, 0, "ok")
}

func extractTxFromPsbt_SatsNet(this js.Value, p []js.Value) any {

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a hex string")
	}
	psbtHex := p[0].String()

	result, err := wallet.ExtractTxFromPsbt_SatsNet(psbtHex)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	data := map[string]any{
		"tx": result,
	}

	return createJsRet(data, 0, "ok")
}

func extractUnsignedTxFromPsbt(this js.Value, p []js.Value) any {

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a hex string")
	}
	psbtHex := p[0].String()

	result, err := wallet.ExtractUnsignedTxFromPsbt(psbtHex)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	data := map[string]any{
		"tx": result,
	}

	return createJsRet(data, 0, "ok")
}

func extractUnsignedTxFromPsbt_SatsNet(this js.Value, p []js.Value) any {

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a hex string")
	}
	psbtHex := p[0].String()

	result, err := wallet.ExtractUnsignedTxFromPsbt_SatsNet(psbtHex)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	data := map[string]any{
		"tx": result,
	}

	return createJsRet(data, 0, "ok")
}

func buildBatchSellOrder_SatsNet(this js.Value, p []js.Value) any {

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	utxoList, err := getStringVector(p[0])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[1].String()

	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "network parameter should be a string")
	}
	network := p[2].String()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.BuildL2SellOrder(utxoList, address, network)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"psbt": result}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func splitBatchSignedPsbt_SatsNet(this js.Value, p []js.Value) any {

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a string")
	}
	psbt := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "network parameter should be a string")
	}
	network := p[1].String()

	result, err := wallet.SplitBatchSignedPsbt_SatsNet(psbt, network)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	var str []interface{}
	for _, r := range result {
		str = append(str, r)
	}

	data := map[string]any{
		"psbts": str,
	}

	return createJsRet(data, 0, "ok")
}

func mergeBatchSignedPsbt_SatsNet(this js.Value, p []js.Value) any {

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	psbtsHex, err := getStringVector(p[0])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "network parameter should be a string")
	}
	network := p[1].String()

	result, err := wallet.MergeBatchSignedPsbt_SatsNet(psbtsHex, network)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	data := map[string]any{
		"psbt": result,
	}

	return createJsRet(data, 0, "ok")
}

func finalizeSellOrder_SatsNet(this js.Value, p []js.Value) any {

	if len(p) < 7 {
		return createJsRet(nil, -1, "Expected 7 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a string")
	}
	psbt := p[0].String()

	utxoList, err := getStringVector(p[1])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "buyer address parameter should be a string")
	}
	address1 := p[2].String()

	if p[3].Type() != js.TypeString {
		return createJsRet(nil, -1, "server address parameter should be a string")
	}
	address2 := p[3].String()

	if p[4].Type() != js.TypeString {
		return createJsRet(nil, -1, "network parameter should be a string")
	}
	network := p[4].String()

	if p[5].Type() != js.TypeNumber {
		return createJsRet(nil, -1, "serviceFee parameter should be a number")
	}
	serviceFee := p[5].Int()

	if p[6].Type() != js.TypeNumber {
		return createJsRet(nil, -1, "networkFee parameter should be a number")
	}
	networkFee := p[6].Int()

	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.FinalizeL2SellOrder(psbt, utxoList, address1, address2, network, int64(serviceFee), int64(networkFee))
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"psbt": result}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func addInputsToPsbt_SatsNet(this js.Value, p []js.Value) any {

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a string")
	}
	psbt := p[0].String()

	utxoList, err := getStringVector(p[1])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	result, err := wallet.AddInputsToPsbt_SatsNet(psbt, utxoList)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	data := map[string]any{
		"psbt": result,
	}

	return createJsRet(data, 0, "ok")
}

func addOutputsToPsbt_SatsNet(this js.Value, p []js.Value) any {

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a string")
	}
	psbt := p[0].String()

	utxoList, err := getStringVector(p[1])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	result, err := wallet.AddOutputsToPsbt_SatsNet(psbt, utxoList)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	data := map[string]any{
		"psbt": result,
	}

	return createJsRet(data, 0, "ok")
}

func getVersion(this js.Value, p []js.Value) any {
	data := map[string]any{
		"version":              wallet.SOFTWARE_VERSION,
		"rgb_protocol_version": rgb11wallet.RGB11ProtocolVersion,
	}
	return createJsRet(data, 0, "ok")
}

func callbackFunc(event string, data interface{}) {
	if _callback != nil {
		_callback.(js.Value).Invoke(event, js.ValueOf(data))
	}
}

func registerCallbacks(this js.Value, args []js.Value) interface{} {
	code := 0
	msg := "ok"
	if len(args) != 1 || args[0].Type() != js.TypeFunction {
		return createJsRet(nil, -1, "expected one callback function")
	}
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	_callback = args[0]
	_mgr.RegisterCallback(callbackFunc)
	return createJsRet(nil, code, msg)

}

func getStringVector(p js.Value) ([]string, error) {
	if p.Type() != js.TypeObject || !p.InstanceOf(js.Global().Get("Array")) {
		return nil, fmt.Errorf("parameter should be an string array")
	}
	arrayLength := p.Length()
	strs := make([]string, arrayLength)
	for i := 0; i < arrayLength; i++ {
		item := p.Index(i)
		if item.Type() != js.TypeString {
			return nil, fmt.Errorf("Array item at index %d is not a string", i)
		}
		strs[i] = item.String()
	}
	return strs, nil
}

func sendGarbage(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "destAddr parameter should be a string")
	}
	destAddress := p[0].String()

	utxos, err := getStringVector(p[1])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	// amount
	p2 := p[2]
	if p2.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "amount parameter should be a number")
	}
	amt := p2.Int()

	if p[3].Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := p[3].String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		tx, err := _mgr.SendGarbage(destAddress, utxos, int64(amt), feeRate64)
		if err != nil {
			wallet.Log.Errorf("SendGarbage error: %v", err)
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": tx.TxID(),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func parseAssetSendArgs(args []js.Value) (address, asset, amount string, feeRate int64, err error) {
	if len(args) < 4 {
		err = fmt.Errorf("expected address, asset, amount and fee rate")
		return
	}
	for _, value := range args[:4] {
		if value.Type() != js.TypeString {
			err = fmt.Errorf("asset send parameters must be strings")
			return
		}
	}
	address, asset, amount = args[0].String(), args[1].String(), args[2].String()
	feeRate, err = strconv.ParseInt(args[3].String(), 10, 64)
	return
}

func previewAssetSend(_ js.Value, args []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	address, asset, amount, feeRate, err := parseAssetSendArgs(args)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		view, err := _mgr.PreviewAssetSend(context.Background(), address, asset, amount, feeRate)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]interface{}{"mode": view.Mode, "previewId": view.ID, "feeSats": view.FeeSats, "warning": view.Warning}, 0, "ok"
	}))
}

func discardAssetSendPreview(_ js.Value, args []js.Value) any {
	if _mgr == nil || len(args) != 1 || args[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "invalid send preview")
	}
	id := args[0].String()
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		_mgr.DiscardAssetSendPreview(id)
		return nil, 0, "ok"
	}))
}

func assetSendAsyncError(err error) (interface{}, int, string) {
	if wallet.AssetSendHasResumeReference(err) {
		return accountErrorData{code: "ASSET_SEND_PENDING"}, -1, "Transfer saved; continue it from Operation Logs instead of sending again."
	}
	return nil, -1, err.Error()
}

func sendAssets(_ js.Value, args []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	address, asset, amount, feeRate, err := parseAssetSendArgs(args)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	var previewID string
	if len(args) > 4 {
		if len(args) != 5 || args[4].Type() != js.TypeString || args[4].String() == "" {
			return createJsRet(nil, -1, "invalid send preview")
		}
		previewID = args[4].String()
	}
	if previewID == "" && wallet.RequiresExactAssetSendPreview(wallet.ParseAssetString(asset)) {
		return createJsRet(nil, -1, wallet.ErrInvalidAssetSendPreview.Error())
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		if previewID != "" {
			txid, err := _mgr.ConfirmAssetSend(context.Background(), previewID, address, asset, amount, feeRate)
			if err != nil {
				return assetSendAsyncError(err)
			}
			return map[string]interface{}{"txId": txid}, 0, "ok"
		}
		name := indexer.NewAssetNameFromString(asset)
		if name != nil && name.Protocol == indexer.PROTOCOL_NAME_ORDX {
			txid, err := _mgr.SendAssetsV3(address, asset, amount, feeRate, nil)
			if err != nil {
				wallet.Log.Errorf("SendAssetsV3 error: %v", err)
				return assetSendAsyncError(err)
			}
			return map[string]interface{}{"txId": txid}, 0, "ok"
		}
		tx, err := _mgr.SendAssets(address, asset, amount, feeRate, nil)
		if err != nil {
			wallet.Log.Errorf("SendAssets error: %v", err)
			return assetSendAsyncError(err)
		}
		return map[string]interface{}{"txId": tx.TxID()}, 0, "ok"
	}))
}

func sendAssets_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "destAddr parameter should be a string")
	}
	destAddress := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := p[1].String()

	// amount
	p2 := p[2]
	if p2.Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	amt := p2.String()

	p3 := p[3]
	if p3.Type() != js.TypeString {
		return createJsRet(nil, -1, "memo parameter should be a hex string")
	}
	m := p3.String()
	var memo []byte
	if m != "" {
		var err error
		memo, err = hex.DecodeString(m)
		if err != nil {
			return createJsRet(nil, -1, "memo parameter should be a hex string")
		}
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		tx, err := _mgr.SendAssets_SatsNet(destAddress, assetName, amt, memo)
		if err != nil {
			wallet.Log.Errorf("SendAssets_SatsNet error: %v", err)
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": tx.TxID(),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func batchSendAssets_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "destAddr parameter should be a string")
	}
	destAddress := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := pn.String()

	// amount
	pn = p[2]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	amt := pn.String()

	pn = p[3]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "n parameter should be a int")
	}
	count := pn.Float()
	if count < 1 || count > math.MaxInt32 || math.Trunc(count) != count {
		return createJsRet(nil, -1, "n must be a positive integer within int32 range")
	}
	n := int(count)

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txid, err := _mgr.BatchSendAssets_SatsNet(destAddress, assetName, amt, n)
		if err != nil {
			wallet.Log.Errorf("BatchSendAssets_SatsNet error: %v", err)
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txid,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func batchSendAssets(this js.Value, p []js.Value) any {

	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 5 {
		return createJsRet(nil, -1, "Expected 5 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "destAddr parameter should be a string")
	}
	destAddress := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := pn.String()
	if wallet.RequiresExactAssetSendPreview(wallet.ParseAssetString(assetName)) {
		return createJsRet(nil, -1, wallet.ErrInvalidAssetSendPreview.Error())
	}

	// amount
	pn = p[2]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	amt := pn.String()

	pn = p[3]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "n parameter should be a int")
	}
	count := pn.Float()
	if count < 1 || count > math.MaxInt32 || math.Trunc(count) != count {
		return createJsRet(nil, -1, "n must be a positive integer within int32 range")
	}
	n := int(count)

	pn = p[4]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		tx, fee, err := _mgr.BatchSendAssets(destAddress, assetName, amt, n, feeRate64, nil)
		if err != nil {
			wallet.Log.Errorf("BatchSendAssets error: %v", err)
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": tx.TxID(),
			"fee":  fee,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func batchSendAssetsV2_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	pn := p[0]
	destAddress, err := getStringVector(pn)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := pn.String()

	// amount
	pn = p[2]
	amt, err := getStringVector(pn)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txid, err := _mgr.BatchSendAssetsV2_SatsNet(destAddress, assetName, amt, nil)
		if err != nil {
			wallet.Log.Errorf("BatchSendAssetsV2_SatsNet error: %v", err)
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txid,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getTxAssetInfoFromPsbt(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a string")
	}
	psbt := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		info, err := _mgr.GetTxAssetInfoFromPsbt(psbt)
		if err != nil {
			wallet.Log.Errorf("GetTxAssetInfoFromPsbt error: %v", err)
			return nil, -1, err.Error()
		}

		inputs, err := json.Marshal(info.InputAssets)
		if err != nil {
			return nil, -1, err.Error()
		}

		outputs, err := json.Marshal(info.OutputAssets)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]any{
			"txId":            info.TxId,
			"txHex":           info.TxHex,
			"inputs":          string(inputs),
			"outputs":         string(outputs),
			"l1StatusUnknown": info.L1StatusUnknown,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getCommitTxAssetInfo(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "channel parameter should be a string")
	}
	channelID := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		info, err := _mgr.GetCommitTxAssetInfo(channelID)
		if err != nil {
			wallet.Log.Errorf("GetCommitTxAssetInfo error: %v", err)
			return nil, -1, err.Error()
		}

		inputs, err := json.Marshal(info.InputAssets)
		if err != nil {
			return nil, -1, err.Error()
		}
		outputs, err := json.Marshal(info.OutputAssets)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]any{
			"txId":    info.TxId,
			"txHex":   info.TxHex,
			"inputs":  string(inputs),
			"outputs": string(outputs),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getTxAssetInfoFromPsbt_SatsNet(this js.Value, p []js.Value) any {
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "psbt parameter should be a string")
	}
	psbt := p[0].String()

	info, err := wallet.GetTxAssetInfoFromPsbt_SatsNet(psbt)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	inputs, err := json.Marshal(info.InputAssets)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	outputs, err := json.Marshal(info.OutputAssets)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	data := map[string]any{
		"txId":    info.TxId,
		"txHex":   info.TxHex,
		"inputs":  string(inputs),
		"outputs": string(outputs),
	}

	return createJsRet(data, 0, "ok")
}

func getTickerInfo(this js.Value, p []js.Value) any {
	code := 0
	msg := "ok"
	if _mgr == nil {
		code = -1
		msg = "Manager not initialized"
		return createJsRet(nil, code, msg)
	}
	if len(p) < 1 {
		code = -1
		msg = "Expected 1 parameters"
		wallet.Log.Error(msg)
		return createJsRet(nil, code, msg)
	}

	if p[0].Type() != js.TypeString {
		code = -1
		msg = "asset name parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, code, msg)
	}
	assetName := p[0].String()
	if wallet.IsXAPAsset(assetName) {
		query, err := xapQueryArgs(p, 1)
		if err != nil {
			return createJsRet(nil, -1, err.Error())
		}
		return xapTickerPromise(assetName, query)
	}

	name := wallet.ParseAssetString(assetName)
	if name == nil {
		return createJsRet(nil, -1, "invalid asset name")
	}
	// Optional second argument: explicitly refresh mint totals.
	refresh := len(p) > 1 && p[1].Type() == js.TypeBoolean && p[1].Bool()
	includeRGBDetails := len(p) > 2 && p[2].Type() == js.TypeBoolean && p[2].Bool()
	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		var tickerInfo *indexer.TickerInfo
		if refresh {
			tickerInfo = _mgr.RefreshTickerMintInfo(name)
		} else {
			tickerInfo = _mgr.GetTickerInfo(name)
		}
		if tickerInfo == nil {
			wallet.Log.Errorf("GetTickerInfo error ")
			return nil, -1, "GetTickerInfo error"
		}

		jsonStr, err := json.Marshal(wallet.AssetTickerPresentation(tickerInfo))
		if err != nil {
			return nil, -1, err.Error()
		}

		result := map[string]any{"ticker": string(jsonStr)}
		if includeRGBDetails {
			if details := wallet.RGBTickerDetails(name, tickerInfo); details != nil {
				result["rgb_details"] = details
			}
		}
		return result, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func lockUtxo(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "utxo parameter should be a string")
	}
	utxo := p[1].String()

	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "reason  parameter should be a string")
	}
	reason := p[2].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		err := _mgr.LockUtxo(address, utxo, reason)
		if err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func parseUtxoLockOwner(value js.Value) (wallet.UtxoLockOwner, error) {
	var owner wallet.UtxoLockOwner
	if value.Type() != js.TypeString {
		return owner, fmt.Errorf("owner parameter should be a JSON string")
	}
	if err := json.Unmarshal([]byte(value.String()), &owner); err != nil {
		return owner, fmt.Errorf("invalid UTXO lock owner: %w", err)
	}
	return owner, nil
}

func lockUtxoForOwner(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 4 || p[0].Type() != js.TypeString || p[1].Type() != js.TypeString || p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "Expected address, utxo, reason, and owner parameters")
	}
	address, utxo, reason := p[0].String(), p[1].String(), p[2].String()
	owner, err := parseUtxoLockOwner(p[3])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.LockUtxoForOwner(address, utxo, reason, owner); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	}))
}

func unlockUtxo(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "utxo parameter should be a string")
	}
	utxo := p[1].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		err := _mgr.UnlockUtxo(address, utxo)
		if err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func unlockUtxoForOwner(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 || p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "Expected address, utxo, and owner parameters")
	}
	address, utxo := p[0].String(), p[1].String()
	owner, err := parseUtxoLockOwner(p[2])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.UnlockUtxoForOwner(address, utxo, owner); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	}))
}

func isUtxoLocked(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "utxo parameter should be a string")
	}
	utxo := p[1].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		r := _mgr.IsLocked(address, utxo)
		return r, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

// These actions are for the owning wallet's Settings screen. They are not
// registered with the DApp/provider bridge.
func prepareSettingsUTXORelease(this js.Value, p []js.Value) any {
	if _mgr == nil || len(p) != 2 || p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "Expected chain and exact outpoint")
	}
	manager, chain, point := _mgr, p[0].String(), p[1].String()
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		info, err := manager.PrepareSettingsUTXORelease(chain, point)
		if err != nil {
			return nil, -1, err.Error()
		}
		raw, err := json.Marshal(info)
		if err != nil {
			return nil, -1, err.Error()
		}
		return string(raw), 0, "ok"
	}))
}

func confirmSettingsUTXORelease(this js.Value, p []js.Value) any {
	if _mgr == nil || len(p) < 1 || len(p) > 2 || p[0].Type() != js.TypeString ||
		(len(p) == 2 && p[1].Type() != js.TypeBoolean) {
		return createJsRet(nil, -1, "Expected the reviewed settings token and optional RGB confirmation")
	}
	manager, token := _mgr, p[0].String()
	discardRGB := len(p) == 2 && p[1].Bool()
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		if err := manager.ConfirmSettingsUTXORelease(token, discardRGB); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	}))
}

func clearSettingsUTXORelease(this js.Value, p []js.Value) any {
	if _mgr != nil {
		_mgr.ClearSettingsUTXORelease()
	}
	return createJsRet(nil, 0, "ok")
}

func getAllLockedUtxo(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		utxoMap, err := _mgr.GetLockedUtxoList(address)
		if err != nil {
			return nil, -1, err.Error()
		}

		result := make(map[string]any)
		for k, v := range utxoMap {
			buf, err := json.Marshal(wallet.DescribeUtxoLock(v))
			if err != nil {
				continue
			}
			result[k] = string(buf)
		}
		return result, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func lockUtxo_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "utxo parameter should be a string")
	}
	utxo := p[1].String()

	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "reason  parameter should be a string")
	}
	reason := p[2].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		err := _mgr.LockUtxo_SatsNet(address, utxo, reason)
		if err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func lockUtxoForOwner_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 4 || p[0].Type() != js.TypeString || p[1].Type() != js.TypeString || p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "Expected address, utxo, reason, and owner parameters")
	}
	address, utxo, reason := p[0].String(), p[1].String(), p[2].String()
	owner, err := parseUtxoLockOwner(p[3])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.LockUtxoForOwner_SatsNet(address, utxo, reason, owner); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	}))
}

func unlockUtxo_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "utxo parameter should be a string")
	}
	utxo := p[1].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		err := _mgr.UnlockUtxo_SatsNet(address, utxo)
		if err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func unlockUtxoForOwner_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 || p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "Expected address, utxo, and owner parameters")
	}
	address, utxo := p[0].String(), p[1].String()
	owner, err := parseUtxoLockOwner(p[2])
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		if err := _mgr.UnlockUtxoForOwner_SatsNet(address, utxo, owner); err != nil {
			return nil, -1, err.Error()
		}
		return nil, 0, "ok"
	}))
}

func isUtxoLocked_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "utxo parameter should be a string")
	}
	utxo := p[1].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		r := _mgr.IsLocked_SatsNet(address, utxo)
		return r, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getAllLockedUtxo_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		utxoMap, err := _mgr.GetLockedUtxoList_SatsNet(address)
		if err != nil {
			return nil, -1, err.Error()
		}

		result := make(map[string]any)
		for k, v := range utxoMap {
			buf, err := json.Marshal(wallet.DescribeUtxoLock(v))
			if err != nil {
				continue
			}
			result[k] = string(buf)
		}
		return result, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getUtxosWithAsset(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "amt parameter should be a string")
	}
	amt := p[1].String()

	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := p[2].String()
	if wallet.IsXAPAsset(assetName) {
		if len(p) != 4 {
			return createJsRet(nil, -1, "XAP selection requires chain and recipient options")
		}
		var options wallet.XAPSelectOptions
		if err := parseXAPConfig(p[3], &options); err != nil {
			return createJsRet(nil, -1, err.Error())
		}
		return xapReadPromise(func(manager *wallet.Manager) (any, error) {
			return manager.XAPSelect(context.Background(), address, amt, assetName, options)
		})
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		utxos, err := _mgr.GetUtxosWithAssetForJS(address, amt, assetName)
		if err != nil {
			return nil, -1, err.Error()
		}

		result := make([]interface{}, 0)
		for _, v := range utxos {
			result = append(result, v)
		}
		return map[string]interface{}{
			"utxos": result,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getUtxosWithAsset_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "amt parameter should be a string")
	}
	amt := p[1].String()

	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := p[2].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		utxos, err := _mgr.GetUtxosWithAssetForJS_SatsNet(address, amt, assetName)
		if err != nil {
			return nil, -1, err.Error()
		}

		result := make([]interface{}, 0)
		for _, v := range utxos {
			result = append(result, v)
		}
		return map[string]interface{}{
			"utxos": result,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getUtxosWithAssetV2(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeNumber {
		return createJsRet(nil, -1, "value parameter should be a number")
	}
	value := p[1].Int()

	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "amt parameter should be a string")
	}
	amt := p[2].String()

	if p[3].Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := p[3].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		utxos, fees, err := _mgr.GetUtxosWithAssetV2ForJS(address, int64(value), amt, assetName)
		if err != nil {
			return nil, -1, err.Error()
		}

		result := make([]interface{}, 0)
		for _, v := range utxos {
			result = append(result, v)
		}
		result2 := make([]interface{}, 0)
		for _, v := range fees {
			result2 = append(result2, v)
		}
		return map[string]interface{}{
			"utxos": result,
			"fees":  result2,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getUtxosWithAssetV2_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeNumber {
		return createJsRet(nil, -1, "value parameter should be a number")
	}
	value := p[1].Int()

	if p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "amt parameter should be a string")
	}
	amt := p[2].String()

	if p[3].Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := p[3].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		utxos, fees, err := _mgr.GetUtxosWithAssetV2ForJS_SatsNet(address, int64(value), amt, assetName)
		if err != nil {
			return nil, -1, err.Error()
		}

		result := make([]interface{}, 0)
		for _, v := range utxos {
			result = append(result, v)
		}
		result2 := make([]interface{}, 0)
		for _, v := range fees {
			result2 = append(result2, v)
		}
		return map[string]interface{}{
			"utxos": result,
			"fees":  result2,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getAssetAmount(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := p[1].String()
	if wallet.IsXAPAsset(assetName) {
		query, err := xapQueryArgs(p, 2)
		if err != nil {
			return createJsRet(nil, -1, err.Error())
		}
		return xapReadPromise(func(manager *wallet.Manager) (any, error) {
			return manager.XAPAmount(context.Background(), address, assetName, query)
		})
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		available, locked, err := _mgr.GetAssetAmountForJS(address, assetName)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]any{
			"availableAmt": available.String(),
			"lockedAmt":    locked.String(),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getAssetAmount_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := p[0].String()

	if p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := p[1].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		available, locked, err := _mgr.GetAssetAmountForJS_SatsNet(address, assetName)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]any{
			"availableAmt": available.String(),
			"lockedAmt":    locked.String(),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getAssetSummary(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 || p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := strings.TrimSpace(p[0].String())
	if len(p) > 2 {
		return createJsRet(nil, -1, "expected one optional asset query or cached-only flag")
	}
	cached := false
	if len(p) == 2 && p[1].Type() == js.TypeBoolean {
		cached = p[1].Bool()
	} else {
		query, err := xapQueryArgs(p, 1)
		if err != nil {
			return createJsRet(nil, -1, err.Error())
		}
		if query.Protocol == "xap" {
			return xapReadPromise(func(manager *wallet.Manager) (any, error) {
				return manager.XAPSummary(context.Background(), address)
			})
		}
	}
	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		display, err := _mgr.GetL1AssetDisplay(address, cached)
		if err != nil {
			return nil, -1, err.Error()
		}
		encoded, err := json.Marshal(display)
		if err != nil {
			return nil, -1, err.Error()
		}
		var payload map[string]any
		if err := json.Unmarshal(encoded, &payload); err != nil {
			return nil, -1, err.Error()
		}
		assets, _ := payload["assets"].([]any)
		if _mgr.HasXAP() {
			xap, xapErr := _mgr.XAPSummary(context.Background(), address)
			// Native assets remain usable while the independent XAP scan is not
			// ready. Its state is explicit, never presented as a zero balance.
			state, err := jsonObject(xap.Sync)
			if err != nil {
				return nil, -1, err.Error()
			}
			payload["sync"] = state
			if xapErr == nil {
				for _, asset := range xap.Assets {
					item, err := jsonObject(asset)
					if err != nil {
						return nil, -1, err.Error()
					}
					assets = append(assets, item)
				}
				payload["assets"] = assets
			}
		}
		return payload, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func contractTxResultForJS(result *wallet.ContractTxResult) map[string]any {
	if result == nil {
		return nil
	}
	resultJSON, _ := json.Marshal(result)
	return map[string]any{
		"result":          string(resultJSON),
		"contractType":    result.ContractType,
		"txid":            result.TxID,
		"contractAddress": result.ContractAddress,
		"caller":          result.Caller,
		"gasAssetAmount":  strconv.FormatInt(result.GasAssetAmount, 10),
		"gasFeeAmount":    strconv.FormatInt(result.GasFeeAmount, 10),
		"gasFundAmount":   strconv.FormatInt(result.GasFundAmount, 10),
		"gasLimit":        strconv.FormatInt(result.GasLimit, 10),
		"nonce":           strconv.FormatUint(result.Nonce, 10),
	}
}

func queryContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameter")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "contract query request parameter should be a json string")
	}
	reqJSON := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		var req wallet.ContractQueryRequest
		if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
			return nil, -1, err.Error()
		}
		result, err := _mgr.QueryContract(&req)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"result": result}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func buildUnifiedContractContent(this js.Value, p []js.Value) any {
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}
	for i := 0; i < 3; i++ {
		if p[i].Type() != js.TypeString {
			return createJsRet(nil, -1, "contract type, subtype and content parameters should be strings")
		}
	}
	contractType := p[0].String()
	subtype := p[1].String()
	jsonContent := p[2].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		content, err := wallet.BuildUnifiedContractContent(contractType, subtype, jsonContent)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{
			"content":         content,
			"contentEncoding": "base64",
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func deployUnifiedContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameter")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "contract deploy request parameter should be a json string")
	}
	reqJSON := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		var req wallet.ContractDeployRequest
		if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
			return nil, -1, err.Error()
		}
		result, err := _mgr.DeployUnifiedContract(&req)
		if err != nil {
			return nil, -1, err.Error()
		}
		return contractTxResultForJS(result), 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func estimateDeployUnifiedContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameter")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "contract deploy request parameter should be a json string")
	}
	reqJSON := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		var req wallet.ContractDeployRequest
		if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
			return nil, -1, err.Error()
		}
		result, err := _mgr.EstimateDeployUnifiedContract(&req)
		if err != nil {
			return nil, -1, err.Error()
		}
		return contractTxResultForJS(result), 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func invokeUnifiedContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameter")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "contract invoke request parameter should be a json string")
	}
	reqJSON := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		var req wallet.ContractInvokeRequest
		if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
			return nil, -1, err.Error()
		}
		result, err := _mgr.InvokeUnifiedContract(&req)
		if err != nil {
			return nil, -1, err.Error()
		}
		return contractTxResultForJS(result), 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getParamForInvokeUnifiedContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}
	for i := 0; i < 3; i++ {
		if p[i].Type() != js.TypeString {
			return createJsRet(nil, -1, "contract type, subtype and action parameters should be strings")
		}
	}
	contractType := p[0].String()
	subtype := p[1].String()
	action := p[2].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		param, err := _mgr.QueryParamForInvokeUnifiedContract(contractType, subtype, action)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]interface{}{
			"parameter": param,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getFeeForInvokeUnifiedContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameter")
	}
	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "contract invoke request parameter should be a json string")
	}
	reqJSON := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		var req wallet.ContractInvokeRequest
		if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
			return nil, -1, err.Error()
		}
		fee, err := _mgr.QueryFeeForInvokeUnifiedContract(&req)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]interface{}{
			"fee": strconv.FormatInt(fee, 10),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getSupportedContracts(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		contracts, err := _mgr.GetSupportContractInServer()
		if err != nil {
			return nil, -1, err.Error()
		}

		cs := make([]interface{}, 0, len(contracts))
		for _, c := range contracts {
			cs = append(cs, c)
		}

		return map[string]any{
			"contractContents": cs,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getDeployedContractsInServer(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		contracts, err := _mgr.GetDeployedContractInServer()
		if err != nil {
			return nil, -1, err.Error()
		}

		cs := make([]interface{}, 0, len(contracts))
		for _, c := range contracts {
			cs = append(cs, c)
		}

		return map[string]any{
			"contractURLs": cs,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func prepareAssetOperation(_ js.Value, args []js.Value) any {
	if _mgr == nil || len(args) != 4 {
		return createJsRet(nil, -1, "expected operation, network, asset and channel")
	}
	for _, arg := range args {
		if arg.Type() != js.TypeString {
			return createJsRet(nil, -1, "invalid asset operation parameters")
		}
	}
	operation, network, asset, channel := args[0].String(), args[1].String(), args[2].String(), args[3].String()
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		view, err := _mgr.PrepareAssetOperation(operation, network, asset, channel)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"status": view.Status, "destination": view.Destination, "precision": view.Precision,
			"maximumAmount": view.MaximumAmount, "suggestedMaxAmount": view.SuggestedMaxAmount, "serviceFeeSats": view.ServiceFeeSats, "exitReserveSats": view.ExitReserveSats,
			"withdrawalFeeNotice": view.WithdrawalFeeNotice, "advancedSend": view.AdvancedSend}, 0, "ok"
	}))
}

func quoteAssetMarket(_ js.Value, args []js.Value) any {
	if _mgr == nil || len(args) != 2 || args[0].Type() != js.TypeString || args[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "expected asset and fee rate")
	}
	asset := args[0].String()
	feeRate, err := strconv.ParseInt(args[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		quote, err := _mgr.QuoteAssetMarket(asset, feeRate)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"serviceFee": strconv.FormatInt(quote.ServiceFee, 10),
			"networkFee": strconv.FormatInt(quote.NetworkFee, 10), "totalFee": strconv.FormatInt(quote.TotalFee, 10)}, 0, "ok"
	}))
}

func deployAssetMarket(_ js.Value, args []js.Value) any {
	if _mgr == nil || len(args) != 3 || args[0].Type() != js.TypeString ||
		args[1].Type() != js.TypeString || args[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "expected asset, fee rate and reviewed service fee")
	}
	asset := args[0].String()
	feeRate, err := strconv.ParseInt(args[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	fee, err := strconv.ParseInt(args[2].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		txid, err := _mgr.DeployAssetMarket(asset, feeRate, fee)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"txId": txid}, 0, "ok"
	}))
}

func getCrossLayerContractURL(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) != 1 || p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "Expected an asset name")
	}
	assetName := p[0].String()
	handler := createAsyncJsHandler(func() (interface{}, int, string) {
		url, err := _mgr.GetCrossLayerContractURL(assetName)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"url": url}, 0, "ok"
	})
	return js.Global().Get("Promise").New(handler)
}

func getDeployedContractStatus(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		status, err := _mgr.GetContractStatusInServer(url)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]any{
			"contractStatus": status,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getDeployedContractAnalytics(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameters")
	}

	if p[0].Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := p[0].String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		status, err := _mgr.GetContractAnalyticsInServer(url)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]any{
			"Analytics": status,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getFeeForDeployContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract template name parameter should be a string")
	}
	templateName := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract content parameter should be a json string")
	}
	content := pn.String()

	pn = p[2]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		fee, err := _mgr.QueryFeeForDeployContract(templateName, (content), feeRate64)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]any{
			"fee":               fee,
			"networkFeeSatsNet": wallet.DEFAULT_FEE_SATSNET,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func deployContract_Remote(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract template name parameter should be a string")
	}
	templateName := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract content parameter should be a json string")
	}
	content := pn.String()

	pn = p[2]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	pn = p[3]
	if pn.Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "sendInL1 parameter should be a json bool")
	}
	sendInL1 := pn.Bool()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, id, url, err := _mgr.DeployContract_Remote(templateName, content, feeRate64, sendInL1)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId":        txId,
			"resvId":      id,
			"contractURL": url,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getParamForInvokeContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract template name parameter should be a string")
	}
	templateName := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "action name parameter should be a string")
	}
	action := pn.String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		param, err := _mgr.QueryParamForInvokeContract(templateName, action)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"parameter": param,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getFeeForInvokeContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract invoke parameter should be a json string")
	}
	invoke := pn.String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		_, fee, err := _mgr.QueryFeeForInvokeContract(url, (invoke))
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"fee": fee,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func invokeContractV2(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 5 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract invoke parameter should be a json string")
	}
	invoke := pn.String()

	pn = p[2]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := pn.String()

	// amount
	pn = p[3]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	amt := pn.String()

	pn = p[4]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, err := _mgr.InvokeContractV2(url, invoke, assetName, amt, feeRate64)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func invokeContract_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract invoke parameter should be a json string")
	}
	invoke := pn.String()

	pn = p[2]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, err := _mgr.InvokeContract_Satsnet(url, invoke, feeRate64)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func invokeContractV2_SatsNet(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 5 {
		return createJsRet(nil, -1, "Expected 5 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract invoke parameter should be a json string")
	}
	invoke := pn.String()

	pn = p[2]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "asset name parameter should be a string")
	}
	assetName := pn.String()

	// amount
	pn = p[3]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "amount parameter should be a string")
	}
	amt := pn.String()

	pn = p[4]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, err := _mgr.InvokeContractV2_Satsnet(url, invoke, assetName, amt, feeRate64)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getContractInvokeHistoryInServer(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "start parameter should be a number")
	}
	start := pn.Int()

	pn = p[2]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "limit parameter should be a number")
	}
	limit := pn.Int()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		history, err := _mgr.GetContractInvokeHistoryInServer(url, start, limit)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"history": history,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getContractInvokeHistoryByAddressInServer(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a string")
	}
	address := pn.String()

	pn = p[2]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "start parameter should be a number")
	}
	start := pn.Int()

	pn = p[3]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "limit parameter should be a number")
	}
	limit := pn.Int()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		history, err := _mgr.GetInvokeHistoryByAddressInContract(url, address, start, limit)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"history": history,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getAllAddressInContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "start parameter should be a number")
	}
	start := pn.Int()

	pn = p[2]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "limit parameter should be a number")
	}
	limit := pn.Int()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		addresses, err := _mgr.GetAllAddressesInContract(url, start, limit)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"addresses": addresses,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func stakeToBeMiner(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "as-a-core-node parameter should be a bool")
	}
	asACoreNode := pn.Bool()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, id, err := _mgr.StakeToBeMinner(asACoreNode, feeRate64)
		if err != nil {
			return nil, -1, err.Error()
		}

		height := _mgr.GetSyncHeightL1()
		return map[string]interface{}{
			"txId":      txId,
			"resvId":    id,
			"assetName": indexer.GetStakeAssetName(height),
			"amt":       indexer.GetStakeAssetAmt(height),
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func minerUnstake(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 1 parameter")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, id, err := _mgr.MinerUnstake(feeRate64)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId":   txId,
			"resvId": id,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func deployRunesRemote(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 7 {
		return createJsRet(nil, -1, "Expected 7 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "assetName parameter should be a string")
	}
	assetName := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeNumber {
		return createJsRet(nil, -1, "symbol parameter should be a number")
	}
	symbol := int32(pn.Int())

	pn = p[2]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "maxSupply parameter should be a string")
	}
	maxSupply, err := strconv.ParseInt(pn.String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	pn = p[3]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "limit parameter should be a string")
	}
	limit, err := strconv.ParseInt(pn.String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	pn = p[4]
	if pn.Type() != js.TypeBoolean {
		return createJsRet(nil, -1, "selfMint parameter should be a bool")
	}
	selfMint := pn.Bool()

	pn = p[5]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "destAddr parameter should be a string")
	}
	destAddr := pn.String()

	divisibility := int64(0)
	feeRateIndex := 6
	if len(p) >= 8 {
		pn = p[6]
		if pn.Type() != js.TypeString {
			return createJsRet(nil, -1, "divisibility parameter should be a string")
		}
		divisibility, err = strconv.ParseInt(pn.String(), 10, 64)
		if err != nil {
			return createJsRet(nil, -1, err.Error())
		}
		feeRateIndex = 7
	}

	pn = p[feeRateIndex]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate, err := strconv.ParseInt(pn.String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, id, result, err := _mgr.DeployRunes_Remote(
			assetName,
			symbol,
			maxSupply,
			limit,
			selfMint,
			destAddr,
			divisibility,
			feeRate,
		)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId":   txId,
			"resvId": id,
			"result": result,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getAddressStatusInContract(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "contract URL parameter should be a string")
	}
	url := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "address parameter should be a json string")
	}
	address := pn.String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		info, err := _mgr.GetUserStatusInContract(url, (address))
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"status": info,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func deposit(this js.Value, p []js.Value) any {
	msg := "ok"
	if _mgr == nil {
		msg = "Manager not initialized"
		return createJsRet(nil, -1, msg)
	}

	if len(p) < 6 {
		msg = "Expected 6 parameters"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}

	if p[0].Type() != js.TypeString {
		msg = "destAddr parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}
	destAddr := p[0].String()

	if p[1].Type() != js.TypeString {
		msg = "assetName parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}
	assetName := p[1].String()

	if p[2].Type() != js.TypeString {
		msg = "amount parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}
	amt := p[2].String()

	// utxos, err := getStringVector(p[3], 3)
	// if err != nil {
	// 	msg = err.Error()
	// 	wallet.Log.Error(msg)
	// 	return createJsRet(nil, -1, msg)
	// }

	// fees, err := getStringVector(p[4], 4)
	// if err != nil {
	// 	msg = err.Error()
	// 	wallet.Log.Error(msg)
	// 	return createJsRet(nil, -1, msg)
	// }

	if p[5].Type() != js.TypeString {
		msg = "feeRate parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}
	feeRate := p[5].String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, err := _mgr.DepositWithContract(destAddr, assetName, amt,
			int64(feeRate64))
		if err != nil {
			wallet.Log.Errorf("Deposit error: %v", err)
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func withdraw(this js.Value, p []js.Value) any {
	msg := "ok"
	if _mgr == nil {
		msg = "Manager not initialized"
		return createJsRet(nil, -1, msg)
	}

	if len(p) < 6 {
		msg = "Expected 6 parameters"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}

	if p[0].Type() != js.TypeString {
		msg = "destAddr parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}
	destAddr := p[0].String()

	if p[1].Type() != js.TypeString {
		msg = "assetName parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}
	assetName := p[1].String()

	if p[2].Type() != js.TypeString {
		msg = "amount parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}
	amt := p[2].String()

	if p[5].Type() != js.TypeString {
		msg = "feeRate parameter should be a string"
		wallet.Log.Error(msg)
		return createJsRet(nil, -1, msg)
	}
	feeRate := p[5].String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, err := _mgr.WithdrawWithContract(destAddr, assetName, amt,
			int64(feeRate64))
		if err != nil {
			wallet.Log.Errorf("Withdraw error: %v", err)
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func getAllRegisteredReferrerName(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 1 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "server pubkey parameter should be a string")
	}
	pubkey := pn.String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		names, err := _mgr.GetAllRegisteredReferrerName("", pubkey)
		if err != nil {
			return nil, -1, err.Error()
		}
		var result []interface{}
		for _, name := range names {
			result = append(result, name)
		}

		return map[string]interface{}{
			"names": result,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func registerAsReferrer(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "name parameter should be a string")
	}
	name := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "feeRate parameter should be a string")
	}
	feeRate := pn.String()
	feeRate64, err := strconv.ParseInt(feeRate, 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, err := _mgr.RegisterAsReferrer(name, feeRate64)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func bindReferrerForServer(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}

	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}

	pn := p[0]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "name parameter should be a string")
	}
	name := pn.String()

	pn = p[1]
	if pn.Type() != js.TypeString {
		return createJsRet(nil, -1, "server pubkey parameter should be a string")
	}
	pubkey := pn.String()

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		txId, err := _mgr.BindReferrerForServer(name, pubkey)
		if err != nil {
			return nil, -1, err.Error()
		}

		return map[string]interface{}{
			"txId": txId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func inscribeResult(resv *wallet.InscribeResv) map[string]interface{} {
	result := map[string]interface{}{
		"resvId": resv.Id,
	}
	if resv.CommitTx != nil {
		result["commitTxId"] = resv.CommitTx.TxID()
	}
	if resv.RevealTx != nil {
		txID := resv.RevealTx.TxID()
		result["revealTxId"] = txID
		result["txId"] = txID
	} else if resv.CommitTx != nil {
		result["txId"] = resv.CommitTx.TxID()
	}
	return result
}

func deployTickerOrdx(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 5 {
		return createJsRet(nil, -1, "Expected 5 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString || p[2].Type() != js.TypeString || p[4].Type() != js.TypeString {
		return createJsRet(nil, -1, "ticker, max, limit and feeRate should be strings")
	}
	if p[3].Type() != js.TypeNumber {
		return createJsRet(nil, -1, "bindingSat should be a number")
	}
	ticker := strings.TrimSpace(p[0].String())
	maxSupply, err := strconv.ParseInt(p[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	limit, err := strconv.ParseInt(p[2].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	bindingSat := p[3].Int()
	feeRate, err := strconv.ParseInt(p[4].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		resv, err := _mgr.DeployTicker_ordx(ticker, maxSupply, limit, bindingSat, feeRate)
		if err != nil {
			return nil, -1, err.Error()
		}
		return inscribeResult(resv), 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func mintAssetOrdx(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString || p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "ticker, amount and feeRate should be strings")
	}
	ticker := strings.TrimSpace(p[0].String())
	amount, err := strconv.ParseInt(p[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	feeRate, err := strconv.ParseInt(p[2].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		w := _mgr.GetWallet()
		if w == nil {
			return nil, -1, "wallet is not created/unlocked"
		}
		assetName := indexer.NewAssetNameFromString(fmt.Sprintf("%s:%s:%s", indexer.PROTOCOL_NAME_ORDX, indexer.ASSET_TYPE_FT, ticker))
		tickInfo := _mgr.GetTickerInfo(assetName)
		if tickInfo == nil {
			return nil, -1, fmt.Sprintf("can't find ticker info %s", assetName.String())
		}
		resv, err := _mgr.MintAsset_ordx(w.GetAddress(), tickInfo, amount, nil, feeRate)
		if err != nil {
			return nil, -1, err.Error()
		}
		return inscribeResult(resv), 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func mintAssetRunes(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "ticker and feeRate should be strings")
	}
	ticker := strings.TrimSpace(p[0].String())
	feeRate, err := strconv.ParseInt(p[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		w := _mgr.GetWallet()
		if w == nil {
			return nil, -1, "wallet is not created/unlocked"
		}
		assetName := indexer.NewAssetNameFromString(fmt.Sprintf("%s:%s:%s", indexer.PROTOCOL_NAME_RUNES, indexer.ASSET_TYPE_FT, ticker))
		tickInfo := _mgr.GetTickerInfo(assetName)
		if tickInfo == nil {
			return nil, -1, fmt.Sprintf("can't find ticker info %s", assetName.String())
		}
		txId, err := _mgr.MintAsset_runes(w.GetAddress(), tickInfo, feeRate)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]interface{}{
			"txId": txId,
		}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func deployTickerBrc20(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 4 {
		return createJsRet(nil, -1, "Expected 4 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString || p[2].Type() != js.TypeString || p[3].Type() != js.TypeString {
		return createJsRet(nil, -1, "ticker, max, limit and feeRate should be strings")
	}
	ticker := strings.TrimSpace(p[0].String())
	maxSupply, err := strconv.ParseInt(p[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	limit, err := strconv.ParseInt(p[2].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}
	decimal := int64(0)
	feeRateIndex := 3
	if len(p) >= 5 {
		if p[4].Type() != js.TypeString {
			return createJsRet(nil, -1, "decimal and feeRate should be strings")
		}
		decimal, err = strconv.ParseInt(p[3].String(), 10, 64)
		if err != nil {
			return createJsRet(nil, -1, err.Error())
		}
		feeRateIndex = 4
	}
	feeRate, err := strconv.ParseInt(p[feeRateIndex].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		resv, err := _mgr.DeployTicker_brc20(ticker, maxSupply, limit, decimal, feeRate)
		if err != nil {
			return nil, -1, err.Error()
		}
		return inscribeResult(resv), 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func mintAssetBrc20(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 3 {
		return createJsRet(nil, -1, "Expected 3 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString || p[2].Type() != js.TypeString {
		return createJsRet(nil, -1, "ticker, amount and feeRate should be strings")
	}
	ticker := strings.TrimSpace(p[0].String())
	amount := p[1].String()
	feeRate, err := strconv.ParseInt(p[2].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		w := _mgr.GetWallet()
		if w == nil {
			return nil, -1, "wallet is not created/unlocked"
		}
		assetName := indexer.NewAssetNameFromString(fmt.Sprintf("%s:%s:%s", indexer.PROTOCOL_NAME_BRC20, indexer.ASSET_TYPE_FT, ticker))
		tickInfo := _mgr.GetTickerInfo(assetName)
		if tickInfo == nil {
			return nil, -1, fmt.Sprintf("can't find ticker info %s", assetName.String())
		}
		amt, err := indexer.NewDecimalFromString(amount, tickInfo.Divisibility)
		if err != nil {
			return nil, -1, err.Error()
		}
		resv, err := _mgr.MintAsset_brc20(w.GetAddress(), assetName, amt, nil, feeRate)
		if err != nil {
			return nil, -1, err.Error()
		}
		return inscribeResult(resv), 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func inscribeName(this js.Value, p []js.Value) any {
	if _mgr == nil {
		return createJsRet(nil, -1, "Manager not initialized")
	}
	if len(p) < 2 {
		return createJsRet(nil, -1, "Expected 2 parameters")
	}
	if p[0].Type() != js.TypeString || p[1].Type() != js.TypeString {
		return createJsRet(nil, -1, "name and feeRate should be strings")
	}
	name := strings.TrimSpace(p[0].String())
	feeRate, err := strconv.ParseInt(p[1].String(), 10, 64)
	if err != nil {
		return createJsRet(nil, -1, err.Error())
	}

	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		resv, err := _mgr.InscribeName(name, feeRate)
		if err != nil {
			return nil, -1, err.Error()
		}
		return inscribeResult(resv), 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func validateBitcoinAddress(this js.Value, p []js.Value) interface{} {
	if len(p) < 1 {
		return createJsRet(nil, -1, "missing address")
	}

	address := strings.TrimSpace(p[0].String())
	if address == "" {
		return createJsRet(map[string]interface{}{"valid": false}, 0, "ok")
	}

	_, err := wallet.AddrToPkScript(address, wallet.GetChainParam())
	return createJsRet(map[string]interface{}{"valid": err == nil}, 0, "ok")
}

func validateSatsNetAddress(this js.Value, p []js.Value) interface{} {
	if len(p) < 1 {
		return createJsRet(nil, -1, "missing address")
	}

	address := strings.TrimSpace(p[0].String())
	if address == "" {
		return createJsRet(map[string]interface{}{"valid": false}, 0, "ok")
	}

	_, err := wallet.AddrToPkScript_SatsNet(address, wallet.GetChainParam_SatsNet())
	return createJsRet(map[string]interface{}{"valid": err == nil}, 0, "ok")
}

func exportPublicRGB11Contract(this js.Value, p []js.Value) any {
	if _mgr == nil || len(p) < 1 {
		return createJsRet(nil, -1, "missing RGB11 contract id")
	}
	contractID := p[0].String()
	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.ExportPublicRGB11Contract(contractID)
		if err != nil {
			return nil, -1, err.Error()
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"result": string(encoded)}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func verifyRGB11PublicContract(this js.Value, p []js.Value) any {
	if _mgr == nil || len(p) < 2 {
		return createJsRet(nil, -1, "missing RGB11 public contract identity or content")
	}
	contractID, content := p[0].String(), p[1].String()
	jsHandler := createAsyncJsHandler(func() (interface{}, int, string) {
		result, err := _mgr.VerifyRGB11PublicContract(contractID, content)
		if err != nil {
			return nil, -1, err.Error()
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return nil, -1, err.Error()
		}
		return map[string]any{"result": string(encoded)}, 0, "ok"
	})
	return js.Global().Get("Promise").New(jsHandler)
}

func main() {
	if window := js.Global().Get("window"); window.Type() == js.TypeObject && window.Get("addEventListener").Type() == js.TypeFunction {
		window.Call("addEventListener", "online", js.FuncOf(func(js.Value, []js.Value) any {
			managerLifecycleMu.Lock()
			if _mgr != nil && !managerClosing {
				go _mgr.NotifyNetworkOnline()
			}
			managerLifecycleMu.Unlock()
			return nil
		}))
	}
	obj := js.Global().Get("Object").New()
	// input: cfg, loglevel; return: ok
	obj.Set("init", js.FuncOf(initManager))
	obj.Set("preparePwa038", js.FuncOf(preparePwa038))
	obj.Set("upgradePwa038Password", js.FuncOf(upgradePwa038Password))
	// input: none
	obj.Set("release", js.FuncOf(releaseManager))
	// input: none; return: true or false
	obj.Set("isWalletExist", js.FuncOf(isWalletExist))
	// input: password;  return: walletId, mnemonic
	obj.Set("createWallet", js.FuncOf(createWallet))
	obj.Set("createMonitorWallet", js.FuncOf(createMonitorWallet))
	// input: mnemonic, password; return: walletId
	obj.Set("importWallet", js.FuncOf(importWallet))
	obj.Set("validateMnemonic", js.FuncOf(validateMnemonic))
	obj.Set("recoverAccountManagementFromRootMnemonic", js.FuncOf(recoverAccountManagementFromRootMnemonic))
	obj.Set("recoverAccountManagementFromCurrentWallet", js.FuncOf(recoverAccountManagementFromCurrentWallet))
	obj.Set("importWalletWithPrivKey", js.FuncOf(importWalletWithPrivKey))
	// input: password; return: current walletId
	obj.Set("unlockWallet", js.FuncOf(unlockWallet))
	// input: none; return: list of wallet id and account number
	obj.Set("getAllWallets", js.FuncOf(getAllWallets))
	obj.Set("getWalletCatalog", js.FuncOf(getWalletCatalog))
	obj.Set("enableSilentPay", js.FuncOf(enableSilentPay))
	obj.Set("getSilentPayAccount", js.FuncOf(getSilentPayAccount))
	obj.Set("syncSilentPayLive", js.FuncOf(syncSilentPayLive))
	obj.Set("getSilentPayBalance", js.FuncOf(getSilentPayBalance))
	obj.Set("deleteWallet", js.FuncOf(deleteWallet))
	obj.Set("updateWalletName", js.FuncOf(updateWalletName))
	obj.Set("ensureAccount", js.FuncOf(ensureAccount))
	obj.Set("updateAccountMetadata", js.FuncOf(updateAccountMetadata))
	// input: wallet id; return: ok
	obj.Set("switchWallet", js.FuncOf(switchWallet))
	obj.Set("changePassword", js.FuncOf(changePassword))
	// input: account id; return: ok
	obj.Set("switchAccount", js.FuncOf(switchAccount))
	// input: mainnet or testnet
	obj.Set("switchChain", js.FuncOf(switchChain))
	// input: walletid, password; return: mnemonic
	obj.Set("getMnemonice", js.FuncOf(getMnemonic))
	// input: account id; return: current wallet p2tr address
	obj.Set("getWalletAddress", js.FuncOf(getWalletAddress))
	obj.Set("validateBitcoinAddress", js.FuncOf(validateBitcoinAddress))
	obj.Set("validateSatsNetAddress", js.FuncOf(validateSatsNetAddress))
	// input: account id; return: current wallet public key
	obj.Set("getWalletPubkey", js.FuncOf(getWalletPubkey))
	obj.Set("startBTCLuckyMining", js.FuncOf(startBTCLuckyMining))
	obj.Set("stopBTCLuckyMining", js.FuncOf(stopBTCLuckyMining))
	obj.Set("getBTCLuckyMiningStatus", js.FuncOf(getBTCLuckyMiningStatus))
	obj.Set("getBTCLuckyRewards", js.FuncOf(getBTCLuckyRewards))
	obj.Set("getChannelAddrByPeerPubkey", js.FuncOf(getChannelAddrByPeerPubkey))
	obj.Set("previewOpenChannel", js.FuncOf(previewOpenChannel))
	obj.Set("quoteClosedChannelSingleUTXOTopup", js.FuncOf(quoteClosedChannelSingleUTXOTopup))
	obj.Set("confirmClosedChannelSingleUTXOTopup", js.FuncOf(confirmClosedChannelSingleUTXOTopup))
	obj.Set("previewClosedChannelRecovery", js.FuncOf(previewClosedChannelRecovery))
	obj.Set("previewChannelFunding", js.FuncOf(previewChannelFunding))
	obj.Set("getChannelOverview", js.FuncOf(getChannelOverview))
	obj.Set("withdrawClosedChannelExact", js.FuncOf(withdrawClosedChannelExact))
	obj.Set("openChannel", js.FuncOf(openChannel))
	obj.Set("closeChannel", js.FuncOf(closeChannel))
	obj.Set("getChannel", js.FuncOf(getChannel))
	obj.Set("getCurrentChannel", js.FuncOf(getCurrentChannel))
	obj.Set("getChannelStatus", js.FuncOf(getChannelStatus))
	obj.Set("getAllChannels", js.FuncOf(getAllChannels))
	obj.Set("reservationStatus", js.FuncOf(reservationStatus))
	obj.Set("resumeLockWithExpandFromL1Tx", js.FuncOf(resumeLockWithExpandFromL1Tx))
	obj.Set("safetySnapshot", js.FuncOf(safetySnapshot))
	obj.Set("commitmentExport", js.FuncOf(commitmentExport))
	obj.Set("punishStatus", js.FuncOf(punishStatus))
	obj.Set("punishBuild", js.FuncOf(punishBuild))
	obj.Set("punishBroadcast", js.FuncOf(punishBroadcast))
	obj.Set("forceClosePlan", js.FuncOf(forceClosePlan))
	obj.Set("sweepBuild", js.FuncOf(sweepBuild))
	obj.Set("unlockFromChannel", js.FuncOf(unlockFromChannel))
	obj.Set("lockToChannel", js.FuncOf(lockToChannel))
	obj.Set("lockToChannelWithExpand", js.FuncOf(lockToChannelWithExpand))
	obj.Set("batchUnlockFromChannel", js.FuncOf(batchUnlockFromChannel))
	obj.Set("batchUnlockFromChannelV2", js.FuncOf(batchUnlockFromChannelV2))
	obj.Set("expandChannel", js.FuncOf(expandChannel))
	obj.Set("expandChannel_SatsNet", js.FuncOf(expandChannel_SatsNet))
	obj.Set("expandAll_SatsNet", js.FuncOf(expandAll_SatsNet))
	obj.Set("expandAsset", js.FuncOf(expandAsset))
	obj.Set("reopenChannel", js.FuncOf(reopenChannel))
	obj.Set("rebuildChannel", js.FuncOf(rebuildChannel))
	obj.Set("restoreChannel", js.FuncOf(restoreChannel))
	obj.Set("splicingIn", js.FuncOf(splicingIn))
	obj.Set("splicingOut", js.FuncOf(splicingOut))
	// input: none; return: node pubkey (hex string)
	obj.Set("getNodePubKey", js.FuncOf(getNodePubKey))
	obj.Set("signData", js.FuncOf(signData))
	// input: message (hex string) return: signature (hex string)
	obj.Set("signMessage", js.FuncOf(signMessage))
	// input: psbt(hexString); return: signed psbt (hexString)
	obj.Set("signPsbt", js.FuncOf(signPsbt))
	obj.Set("signPsbts", js.FuncOf(signPsbts))
	// input: psbt(hexString); return: signed psbt (hexString)
	obj.Set("signPsbt_SatsNet", js.FuncOf(signPsbt_SatsNet))
	obj.Set("signPsbts_SatsNet", js.FuncOf(signPsbts_SatsNet))
	obj.Set("getTxAssetInfoFromPsbt", js.FuncOf(getTxAssetInfoFromPsbt))
	obj.Set("getTxAssetInfoFromPsbt_SatsNet", js.FuncOf(getTxAssetInfoFromPsbt_SatsNet))
	obj.Set("getCommitTxAssetInfo", js.FuncOf(getCommitTxAssetInfo))

	obj.Set("getVersion", js.FuncOf(getVersion))
	obj.Set("registerCallback", js.FuncOf(registerCallbacks))

	obj.Set("extractTxFromPsbt", js.FuncOf(extractTxFromPsbt))
	obj.Set("extractTxFromPsbt_SatsNet", js.FuncOf(extractTxFromPsbt_SatsNet))
	obj.Set("extractUnsignedTxFromPsbt", js.FuncOf(extractUnsignedTxFromPsbt))
	obj.Set("extractUnsignedTxFromPsbt_SatsNet", js.FuncOf(extractUnsignedTxFromPsbt_SatsNet))
	obj.Set("buildBatchSellOrder_SatsNet", js.FuncOf(buildBatchSellOrder_SatsNet))
	obj.Set("finalizeSellOrder_SatsNet", js.FuncOf(finalizeSellOrder_SatsNet))
	obj.Set("splitBatchSignedPsbt_SatsNet", js.FuncOf(splitBatchSignedPsbt_SatsNet))
	obj.Set("mergeBatchSignedPsbt_SatsNet", js.FuncOf(mergeBatchSignedPsbt_SatsNet))
	obj.Set("addInputsToPsbt_SatsNet", js.FuncOf(addInputsToPsbt_SatsNet))
	obj.Set("addOutputsToPsbt_SatsNet", js.FuncOf(addOutputsToPsbt_SatsNet))

	obj.Set("previewAssetSend", js.FuncOf(previewAssetSend))
	obj.Set("discardAssetSendPreview", js.FuncOf(discardAssetSendPreview))
	obj.Set("sendAssets", js.FuncOf(sendAssets))
	obj.Set("sendSilentPayment", js.FuncOf(sendSilentPayBitcoin))
	obj.Set("sendGarbage", js.FuncOf(sendGarbage))
	obj.Set("sendAssets_SatsNet", js.FuncOf(sendAssets_SatsNet))
	obj.Set("batchSendAssets_SatsNet", js.FuncOf(batchSendAssets_SatsNet))
	obj.Set("batchSendAssets", js.FuncOf(batchSendAssets))
	obj.Set("batchSendAssetsV2_SatsNet", js.FuncOf(batchSendAssetsV2_SatsNet))

	obj.Set("getTickerInfo", js.FuncOf(getTickerInfo))
	obj.Set("lockUtxo", js.FuncOf(lockUtxo))
	obj.Set("unlockUtxo", js.FuncOf(unlockUtxo))
	obj.Set("lockUtxoForOwner", js.FuncOf(lockUtxoForOwner))
	obj.Set("unlockUtxoForOwner", js.FuncOf(unlockUtxoForOwner))
	obj.Set("isUtxoLocked", js.FuncOf(isUtxoLocked))
	obj.Set("getAllLockedUtxo", js.FuncOf(getAllLockedUtxo))
	obj.Set("prepareSettingsUTXORelease", js.FuncOf(prepareSettingsUTXORelease))
	obj.Set("confirmSettingsUTXORelease", js.FuncOf(confirmSettingsUTXORelease))
	obj.Set("clearSettingsUTXORelease", js.FuncOf(clearSettingsUTXORelease))
	obj.Set("lockUtxo_SatsNet", js.FuncOf(lockUtxo_SatsNet))
	obj.Set("unlockUtxo_SatsNet", js.FuncOf(unlockUtxo_SatsNet))
	obj.Set("lockUtxoForOwner_SatsNet", js.FuncOf(lockUtxoForOwner_SatsNet))
	obj.Set("unlockUtxoForOwner_SatsNet", js.FuncOf(unlockUtxoForOwner_SatsNet))
	obj.Set("isUtxoLocked_SatsNet", js.FuncOf(isUtxoLocked_SatsNet))
	obj.Set("getAllLockedUtxo_SatsNet", js.FuncOf(getAllLockedUtxo_SatsNet))

	obj.Set("getUtxosWithAsset", js.FuncOf(getUtxosWithAsset))
	obj.Set("getUtxosWithAsset_SatsNet", js.FuncOf(getUtxosWithAsset_SatsNet))
	obj.Set("getUtxosWithAssetV2", js.FuncOf(getUtxosWithAssetV2))
	obj.Set("getUtxosWithAssetV2_SatsNet", js.FuncOf(getUtxosWithAssetV2_SatsNet))
	obj.Set("getAssetAmount", js.FuncOf(getAssetAmount))
	obj.Set("getAssetAmount_SatsNet", js.FuncOf(getAssetAmount_SatsNet))
	obj.Set("getAssetSummary", js.FuncOf(getAssetSummary))
	obj.Set("getAssetTickerCatalog", js.FuncOf(getAssetTickerCatalog))
	registerRGBViews(obj)
	registerXAPDev(obj)
	obj.Set("exportPublicRGB11Contract", js.FuncOf(exportPublicRGB11Contract))
	obj.Set("verifyRGB11PublicContract", js.FuncOf(verifyRGB11PublicContract))

	obj.Set("queryContract", js.FuncOf(queryContract))
	obj.Set("buildUnifiedContractContent", js.FuncOf(buildUnifiedContractContent))
	obj.Set("deployUnifiedContract", js.FuncOf(deployUnifiedContract))
	obj.Set("estimateDeployUnifiedContract", js.FuncOf(estimateDeployUnifiedContract))
	obj.Set("invokeUnifiedContract", js.FuncOf(invokeUnifiedContract))
	obj.Set("getParamForInvokeUnifiedContract", js.FuncOf(getParamForInvokeUnifiedContract))
	obj.Set("getFeeForInvokeUnifiedContract", js.FuncOf(getFeeForInvokeUnifiedContract))
	obj.Set("getSupportedContracts", js.FuncOf(getSupportedContracts))
	obj.Set("getDeployedContractsInServer", js.FuncOf(getDeployedContractsInServer))
	obj.Set("prepareAssetOperation", js.FuncOf(prepareAssetOperation))
	obj.Set("quoteAssetMarket", js.FuncOf(quoteAssetMarket))
	obj.Set("deployAssetMarket", js.FuncOf(deployAssetMarket))
	obj.Set("getCrossLayerContractURL", js.FuncOf(getCrossLayerContractURL))
	obj.Set("getDeployedContractStatus", js.FuncOf(getDeployedContractStatus))
	obj.Set("getDeployedContractAnalytics", js.FuncOf(getDeployedContractAnalytics))
	obj.Set("getFeeForDeployContract", js.FuncOf(getFeeForDeployContract))
	obj.Set("deployContract_Remote", js.FuncOf(deployContract_Remote))
	obj.Set("getParamForInvokeContract", js.FuncOf(getParamForInvokeContract))
	obj.Set("getFeeForInvokeContract", js.FuncOf(getFeeForInvokeContract))
	obj.Set("invokeContract_SatsNet", js.FuncOf(invokeContract_SatsNet))
	obj.Set("invokeContractV2_SatsNet", js.FuncOf(invokeContractV2_SatsNet))
	obj.Set("invokeContractV2", js.FuncOf(invokeContractV2))
	obj.Set("getContractInvokeHistoryInServer", js.FuncOf(getContractInvokeHistoryInServer))
	obj.Set("getContractInvokeHistoryByAddressInServer", js.FuncOf(getContractInvokeHistoryByAddressInServer))
	obj.Set("getAllAddressInContract", js.FuncOf(getAllAddressInContract))
	obj.Set("getAddressStatusInContract", js.FuncOf(getAddressStatusInContract))

	obj.Set("deposit", js.FuncOf(deposit))
	obj.Set("withdraw", js.FuncOf(withdraw))
	obj.Set("stakeToBeMiner", js.FuncOf(stakeToBeMiner))
	obj.Set("minerUnstake", js.FuncOf(minerUnstake))
	obj.Set("DeployRunes_Remote", js.FuncOf(deployRunesRemote))
	obj.Set("deployTickerOrdx", js.FuncOf(deployTickerOrdx))
	obj.Set("mintAssetOrdx", js.FuncOf(mintAssetOrdx))
	obj.Set("mintAssetRunes", js.FuncOf(mintAssetRunes))
	obj.Set("deployTickerBrc20", js.FuncOf(deployTickerBrc20))
	obj.Set("mintAssetBrc20", js.FuncOf(mintAssetBrc20))
	obj.Set("inscribeName", js.FuncOf(inscribeName))
	obj.Set("checkDIDName", js.FuncOf(checkDIDName))
	obj.Set("getAllRegisteredReferrerName", js.FuncOf(getAllRegisteredReferrerName))
	obj.Set("registerAsReferrer", js.FuncOf(registerAsReferrer))
	obj.Set("bindReferrerForServer", js.FuncOf(bindReferrerForServer))
	registerRemoteActionRepair(obj)
	registerRGB11Discard(obj)

	js.Global().Set(module, obj)
	wallet.Log.SetLevel(logrus.DebugLevel)
	<-make(chan bool)
}
