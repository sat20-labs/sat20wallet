package common

// XAPConfig is an application-pinned indexer identity. It is runtime network
// configuration, never an account-management setting or a discovered endpoint.
type XAPConfig struct {
	Endpoint string `json:"endpoint" yaml:"endpoint"`
	Instance string `json:"instance" yaml:"instance"`
	Universe string `json:"universe" yaml:"universe"`
}

// XAPGasConfig describes the existing public Gas policy. Decimal strings avoid
// lossy JavaScript number conversions; the indexer identity pins this policy.
type XAPGasConfig struct {
	Registration string `json:"registration" yaml:"registration"`
	PoolOwner    string `json:"pool_owner" yaml:"pool_owner"`
	SUTXOPrice   string `json:"sutxo_price" yaml:"sutxo_price"`
	EntryPrice   string `json:"entry_price" yaml:"entry_price"`
	DeployUnits  string `json:"deploy_units" yaml:"deploy_units"`
	MintUnits    string `json:"mint_units" yaml:"mint_units"`
}

type XAPAssetConfig struct {
	XAPConfig `yaml:",inline"`
	Gas       XAPGasConfig `json:"gas" yaml:"gas"`
}
