package common

// XAPKeySource is an optional, local-only capability of an unlocked HD wallet.
// DeriveXAPSeed returns the detached leaf at m/1019'/0'/subAccount'/0'/0'. It is
// not a host signing key or an RPC response. The XAP layer domain-separates it
// by protocol universe and role, and clears this seed after use. Do not expose
// this interface through WASM/JSON, persist its result or send it to an indexer.
// Implementations without a private HD master must explicitly return an error.
type XAPKeySource interface {
	DeriveXAPSeed(subAccount uint32) ([32]byte, error)
}
