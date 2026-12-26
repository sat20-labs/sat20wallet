//go:build js && wasm

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"syscall/js"

	indexer "github.com/sat20-labs/indexer/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet"
)

// XAP uses the existing wallet exports below. There are deliberately no
// getXAP*/syncXAP*/planXAP* globals, per-call passwords or PWA-owned scan loops.
func parseXAPConfig(value js.Value, target any) (err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("invalid XAP configuration")
		}
	}()
	if value.Type() != js.TypeObject || value.IsNull() || js.Global().Get("Array").Call("isArray", value).Bool() {
		return errors.New("expected XAP configuration object")
	}
	encoded := js.Global().Get("JSON").Call("stringify", value)
	if encoded.Type() != js.TypeString || len(encoded.String()) > 100000 {
		return errors.New("invalid XAP configuration")
	}
	d := json.NewDecoder(bytes.NewBufferString(encoded.String()))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return errors.New("trailing XAP configuration")
	}
	return nil
}

func xapQueryArgs(args []js.Value, pos int) (wallet.AssetQuery, error) {
	var query wallet.AssetQuery
	if len(args) > pos {
		if err := parseXAPConfig(args[pos], &query); err != nil {
			return query, err
		}
	}
	if query.Protocol != "" && query.Protocol != "xap" {
		return query, errors.New("unsupported asset protocol option")
	}
	return query, nil
}

func xapReadPromise(task func(*wallet.Manager) (any, error)) any {
	managerLifecycleMu.Lock()
	manager := _mgr
	closing := managerClosing || managerInitializing
	managerLifecycleMu.Unlock()
	if manager == nil || closing {
		return createJsRet(nil, -1, "Wallet manager is unavailable")
	}
	return js.Global().Get("Promise").New(createAsyncJsHandler(func() (interface{}, int, string) {
		result, taskErr := task(manager)
		var data any
		if result != nil {
			// Activity is an array (including [] for a verified empty history).
			encoded, err := json.Marshal(result)
			if err != nil {
				return nil, -1, err.Error()
			}
			if err := json.Unmarshal(encoded, &data); err != nil {
				return nil, -1, err.Error()
			}
		}
		// Preserve explicit sync/unknown metadata on an error. Never represent
		// a partial scan as an authoritative empty or spendable balance.
		if taskErr != nil {
			return data, -1, taskErr.Error()
		}
		return data, 0, "ok"
	}))
}

func xapTickerPromise(name string, query wallet.AssetQuery) any {
	return xapReadPromise(func(manager *wallet.Manager) (any, error) {
		asset, err := manager.XAPTicker(context.Background(), name, query.AssetKey)
		if err != nil {
			return nil, err
		}
		parsed := wallet.ParseAssetString(name)
		if parsed == nil || asset.Naming == nil {
			return nil, errors.New("invalid indexed XAP name")
		}
		display := func(raw string) (string, error) {
			if err := indexer.ValidateDecimalPrecision(int(asset.Definition.Precision)); err != nil {
				return "", err
			}
			n, ok := new(big.Int).SetString(raw, 10)
			if !ok || n.Sign() < 0 {
				return "", errors.New("invalid indexed XAP quantity")
			}
			return (&indexer.Decimal{Precision: int(asset.Definition.Precision), Value: n}).String(), nil
		}
		issued, err := display(asset.Issued)
		if err != nil {
			return nil, err
		}
		supply, err := display(asset.Definition.Supply)
		if err != nil {
			return nil, err
		}
		ticker := indexer.TickerInfo{AssetName: *parsed, DisplayName: asset.Naming.Ticker, Divisibility: int(asset.Definition.Precision), TotalMinted: issued, MaxSupply: supply, DeployAddress: asset.Naming.Address}
		encoded, err := json.Marshal(ticker)
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticker": string(encoded), "asset_key": asset.ID, "xap": asset}, nil
	})
}
