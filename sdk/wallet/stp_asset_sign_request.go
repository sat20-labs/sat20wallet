package wallet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/btcsuite/btcd/wire"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
)

// STPAssetSignContext carries a validated pre-broadcast action without
// teaching the public channel coordinator how to parse protocol data.
type STPAssetSignContext struct {
	verifyContract     func(ContractRuntime) error
	rebuildChannelSend func(*wire.MsgTx) ([]*TxOutput, error)
	beforeBroadcast    func(ContractRuntime, []*wire.MsgTx, []*swire.MsgTx) error
	checkLocalDispatch func() error
}

// RebuildChannelSend returns a verified view for an authorized non-contract
// signing operation. Nil means the caller must run ordinary reconstruction.
func (c *STPAssetSignContext) RebuildChannelSend(tx *wire.MsgTx) ([]*TxOutput, error) {
	if c == nil || c.rebuildChannelSend == nil {
		return nil, nil
	}
	return c.rebuildChannelSend(tx)
}

func (c *STPAssetSignContext) VerifyContract(contract ContractRuntime) error {
	if c == nil || c.verifyContract == nil {
		return nil
	}
	return c.verifyContract(contract)
}

func (c *STPAssetSignContext) RecordContractBroadcast(contract ContractRuntime, bitcoin []*wire.MsgTx, satsnet []*swire.MsgTx) error {
	if c == nil || c.beforeBroadcast == nil {
		return nil
	}
	return c.beforeBroadcast(contract, bitcoin, satsnet)
}

// CheckLocalDispatch is a local protocol qualification, not a chain query.
// A plain signing context has no additional checks.
func (c *STPAssetSignContext) CheckLocalDispatch() error {
	if c == nil || c.checkLocalDispatch == nil {
		return nil
	}
	return c.checkLocalDispatch()
}

type stpAssetSignAdapter interface {
	validateAssetSignRequest(*Manager, *wwire.SignReq) (*STPAssetSignContext, error)
}

// ValidateSTPAssetSignRequest authenticates the envelope shape before
// dispatch. A sweep uses the same opaque container but its own verifier.
func (p *Manager) ValidateSTPAssetSignRequest(req *wwire.SignReq) (*STPAssetSignContext, error) {
	if req == nil {
		return nil, fmt.Errorf("missing signing request")
	}
	fields, err := canonicalSignRequestFields(req.MoreData)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	for key, value := range fields {
		if strings.EqualFold(key, "assetDependencies") {
			if key != "assetDependencies" {
				return nil, fmt.Errorf("noncanonical asset dependencies field")
			}
			raw = value
		}
	}
	if raw == nil {
		return nil, nil
	}
	dependencies, err := canonicalSignRequestFields(raw)
	if err != nil || len(dependencies) != 1 {
		return nil, fmt.Errorf("exactly one asset signing dependency is required")
	}
	for name, encoded := range dependencies {
		var material []byte
		if err := json.Unmarshal(encoded, &material); err != nil || len(material) == 0 {
			return nil, fmt.Errorf("invalid signing dependency for %s", name)
		}
		protocol := stpAssetProtocols.byName[name]
		if req.Reason == "sweep" {
			if _, ok := protocol.(stpSweepProofAdapter); !ok {
				return nil, fmt.Errorf("unsupported asset sweep proof for %s", name)
			}
			return nil, nil
		}
		adapter, ok := protocol.(stpAssetSignAdapter)
		if !ok {
			return nil, fmt.Errorf("unsupported asset signing material for %s", name)
		}
		return adapter.validateAssetSignRequest(p, req)
	}
	return nil, fmt.Errorf("missing asset signing dependency")
}

// encoding/json matches struct field names case-insensitively. Reject
// duplicate/equivalent keys instead of letting typed policy and adapter
// selection disagree about a signed request.
func canonicalSignRequestFields(raw []byte) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	kind, err := decoder.Token()
	if err != nil || kind != json.Delim('{') {
		return nil, fmt.Errorf("invalid signing request object")
	}
	result := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, fmt.Errorf("invalid signing request field")
		}
		for old := range result {
			if strings.EqualFold(key, old) {
				return nil, fmt.Errorf("duplicate signing request field %q", key)
			}
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		result[key] = bytes.TrimSpace(value)
	}
	if end, err := decoder.Token(); err != nil || end != json.Delim('}') {
		return nil, fmt.Errorf("invalid signing request object end")
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing signing request data")
	}
	return result, nil
}
