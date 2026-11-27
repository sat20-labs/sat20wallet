package common

// XAPConfig is an application-pinned indexer identity. It is runtime network
// configuration, never an account-management setting or a discovered endpoint.
type XAPConfig struct {
	Endpoint string `json:"endpoint" yaml:"endpoint"`
	Instance string `json:"instance" yaml:"instance"`
	Universe string `json:"universe" yaml:"universe"`
}

// XAPGasConfig pins the GAS deployment and pool owner. Fee rates are
// protocol constants bound to the indexer identity.
type XAPGasConfig struct {
	Registration string `json:"registration" yaml:"registration"`
	PoolOwner    string `json:"pool_owner" yaml:"pool_owner"`
}

type XAPAssetConfig struct {
	XAPConfig `yaml:",inline"`
	Gas       XAPGasConfig `json:"gas" yaml:"gas"`
}
