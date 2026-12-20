package wire

import "encoding/json"

const STP_ACTION_REOPEN = "reopen"

// ReopenInfo identifies the closed generation, never a spendable peer snapshot.
type ReopenInfo struct {
	ParentID string          `json:"parentId"`
	CloseID  string          `json:"closeId"`
	Fee      *OpenChannelFee `json:"fee"`
}

// Bind the server's read-only review to the signed account request.
func (r PingResponse) ReviewMessage(requestSig []byte) ([]byte, error) {
	r.Sig = nil
	return json.Marshal(struct {
		Request []byte
		Review  PingResponse
	}{requestSig, r})
}

type AbbrChannelInfo struct {
	Version               int    `json:"version"`
	ChannelId             string `json:"channelId"`
	CommitHeight          int    `json:"commitHeight"`
	PendingL2Count        int    `json:"pendingL2Count"`
	StaticMerkleRoot      []byte `json:"staticMerkleRoot"`
	LocalAssetMerkleRoot  []byte `json:"localAssetMerkleRoot"`
	RemoteAssetMerkleRoot []byte `json:"remoteAssetMerkleRoot"`
}

type PingRequest struct {
	MsgHeader
	ReviewChannel bool             `json:"reviewChannel,omitempty"`
	PubKey        []byte           `json:"pubKey"`
	Mode          string           `json:"mode"`
	Channel       *AbbrChannelInfo `json:"info"`
	NodeId        []byte           `json:"nodeId,omitempty"`
}

type PingReq struct {
	PingRequest
	Sig []byte `json:"msgSig"`
}

type PingResponse struct {
	Reopen       *ReopenInfo `json:"reopen,omitempty"`
	CommitHeight int         `json:"commitHeight"`
	NextAction   string      `json:"action"`
	ActionParam  string      `json:"param"`
	Sig          []byte      `json:"paramSig"`
}

type PingResp struct {
	BaseResp
	*PingResponse
}

const (
	ContractDepositPrepare     = "contract-deposit-prepare"
	ContractDepositPeerPrepare = "contract-deposit-peer-prepare"
)

type ActionResultNotify struct {
	MsgHeader
	Id     int64  `json:"id"`
	Action string `json:"action"` // resv type or operation stage
	Result int    `json:"result"`
	Reason string `json:"reason"`
	// Signed protocol material for operations that need it.
	AssetDependencies map[string][]byte `json:"assetDependencies,omitempty"`
	PubKey            []byte            `json:"pubKey,omitempty"`
	Sig               []byte            `json:"msgSig,omitempty"`
}

type ActionResultResp struct {
	BaseResp
	Id int64 `json:"id"`
}

type ActionSyncRequest struct {
	MsgHeader
	PubKey []byte `json:"pubKey"`
	Reason string `json:"reason"`
	NodeId []byte `json:"nodeId,omitempty"`
}

type ActionSyncReq struct {
	ActionSyncRequest
	Sig []byte `json:"msgSig"`
}

type ActionSyncResp struct {
	BaseResp
	ChannelData []byte `json:"channelData"`
}

type PerformActionRequest struct {
	MsgHeader
	Action      string `json:"action"` // resv type
	ActionParam []byte `json:"param"`
	FeeRate     int64  `json:"feeRate"`
	ReqTime     int64  `json:"reqTime"`
	SendTxInL1  bool   `json:"sendInL1"`
	MoreData    []byte `json:"more"`
	PubKey      []byte `json:"pubKey"`
	NodeId      []byte `json:"nodeId,omitempty"`
}

type PerformActionReq struct {
	PerformActionRequest
	Sig []byte `json:"msgSig"`
}

type PerformActionResp struct {
	BaseResp
	Id             int64  `json:"id"`
	ServiceAddress string `json:"serviceAddress"`
	ServiceFee     int64  `json:"serviceFee"`
	Invoice        []byte `json:"invoice"`
	InvoiceSig     []byte `json:"invoiceSig"`
}

type PerformActionAckReq struct {
	Id      int64  `json:"id"`
	FeeTx   string `json:"tx"`
	FeeTxId string `json:"txId"`
	Sig     []byte `json:"msgSig,omitempty"`
}

type PerformActionAckResp struct {
	BaseResp
	Id           int64  `json:"id"`
	Status       int    `json:"status"`
	ActionResvId int64  `json:"actionResvId"`
	ActionStatus int    `json:"actionStatus"`
	ActionResult []byte `json:"actionResult"`
}
