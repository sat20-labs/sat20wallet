package wallet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sat20-labs/sat20wallet/sdk/common"
	"github.com/sat20-labs/sat20wallet/sdk/wallet/utils"
	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	swire "github.com/sat20-labs/satoshinet/wire"
)

type NodeRPCClient interface {
	GetNodeInfoReq(nodeId string) (*Node, error)
	GetSupportedContractsReq() ([]string, error)
	GetDeployedContractsReq() ([]string, error)
	GetContractStatusReq(string) (string, error)
	GetContractAnalyticsReq(string) (string, error)
	GetContractInvokeHistoryReq(string, int, int) (string, error)
	GetContractInvokeHistoryByAddressReq(string, string, int, int) (string, error)
	GetContractInvokeItemByInUtxoReq(string, string) (string, error)
	GetContractAllAddressesReq(string, int, int) (string, error)
	GetContractStatusByAddressReq(string, string) (string, error)

	SendSigReq(req *wwire.SignRequest,
		sig []byte) ([][][]byte, error)
	SendActionResultNfty(localWallet common.Wallet, msgId int64, msg string, result int, reason string) error
	SendPerformRemoteActionReq(info *RemoteActionPerformReservation) error
	SendPerformRemoteActionAckReq(info *RemoteActionPerformReservation) error
	SendPingReq(*wwire.PingReq) (*wwire.PingResp, error)
	SendActionSyncReq(req *wwire.ActionSyncReq) (*wwire.ActionSyncResp, error)

	SendChannelOpenReq(req *wwire.ChannelOpenReq) (*wwire.ChannelOpenResp, error)
	SendChannelFundingCreatedReq(req *wwire.FundingCreatedReq) (*wwire.FundingCreatedResp, error)
	SendChannelFundingBroadcastedReq(req *wwire.FundingBroadcastedReq) (*wwire.FundingBroadcastedResp, error)
	SendOpenChannelReq(info *FundingReservation) error
	SendFundingCreatedReq(info *FundingReservation) error
	SendFundingBroadcastedReq(info *FundingReservation) error
	SendChannelCloseReq(req *wwire.ChannelCloseReq) (*wwire.ChannelCloseResp, error)
	SendChannelClosingSignedReq(req *wwire.ClosingSignedReq) (*wwire.ClosingSignedResp, error)
	SendChannelClosingBroadcastedReq(req *wwire.ClosingBroadcastedReq) (*wwire.ClosingBroadcastedResp, error)
	SendCloseChannelReq(info *ClosingReservation) error
	SendClosingSignedReq(info *ClosingReservation) error
	SendClosingBroadcastedReq(info *ClosingReservation) error
	SendChannelLockReq(req *wwire.LockReq) (*wwire.LockResp, error)
	SendChannelLockCommitSigAndRevokeReq(req *wwire.LockCommitSigAndRevokeReq) (*wwire.LockCommitSigAndRevokeResp, error)
	SendChannelLockAckReq(req *wwire.LockAckReq) (*wwire.LockAckResp, error)
	SendLockReq(info *PaymentReservation) error
	SendLockCommitSigAndRevokeReq(info *PaymentReservation) error
	SendLockAckReq(info *PaymentReservation) error
	SendChannelUnlockReq(req *wwire.UnlockReq) (*wwire.UnlockResp, error)
	SendChannelUnlockCommitSigReq(req *wwire.UnlockCommitSigReq) (*wwire.UnlockCommitSigResp, error)
	SendChannelUnlockRevokeAndAckReq(req *wwire.UnlockRevokeAndAckReq) (*wwire.UnlockRevokeAndAckResp, error)
	SendUnlockReq(info *PaymentReservation) error
	SendUnlockCommitSigReq(info *PaymentReservation) error
	SendUnlockRevokeAndAckReq(info *PaymentReservation) error
	SendChannelRecoverPaymentReq(req *wwire.RecoverPaymentRequireReq) (*wwire.RecoverPaymentRequireResp, error)
	SendChannelRecoverPaymentCommitSigReq(req *wwire.RecoverPaymentCommitSigReq) (*wwire.RecoverPaymentCommitSigResp, error)
	SendChannelRecoverPaymentRevokeAndAckReq(req *wwire.RecoverPaymentRevokeAndAckReq) (*wwire.RecoverPaymentRevokeAndAckResp, error)
	SendRecoverPaymentReq(info *PaymentReservation) error
	SendRecoverPaymentCommitSigReq(info *PaymentReservation) error
	SendRecoverPaymentRevokeAndAckReq(info *PaymentReservation) error
	SendChannelSplicingInReq(req *wwire.SplicingInReq) (*wwire.SplicingInResp, error)
	SendChannelSplicingInCommitSigReq(req *wwire.SplicingInCommitSigReq) (*wwire.SplicingInCommitSigResp, error)
	SendChannelSplicingInRevokeAndAckReq(req *wwire.SplicingInRevokeAndAckReq) (*wwire.SplicingInRevokeAndAckResp, error)
	SendSplicingInReq(info *SplicingReservation) error
	SendSplicingInCommitSigReq(info *SplicingReservation) error
	SendSplicingInRevokeAndAckReq(info *SplicingReservation) error
	SendChannelSplicingOutReq(req *wwire.SplicingOutReq) (*wwire.SplicingOutResp, error)
	SendChannelSplicingOutCommitSigReq(req *wwire.SplicingOutCommitSigReq) (*wwire.SplicingOutCommitSigResp, error)
	SendChannelSplicingOutRevokeAndAckReq(req *wwire.SplicingOutRevokeAndAckReq) (*wwire.SplicingOutRevokeAndAckResp, error)
	SendSplicingOutReq(info *SplicingReservation) error
	SendSplicingOutCommitSigReq(info *SplicingReservation) error
	SendSplicingOutRevokeAndAckReq(info *SplicingReservation) error
}

// ChannelOpenFeeRPCClient is intentionally separate from NodeRPCClient so
// existing in-process test clients and lightweight peer adapters do not need
// to implement the optional read-only fee preview endpoint.
type ChannelOpenFeeRPCClient interface {
	GetChannelOpenFeeReq() (*wwire.ChannelOpenFeeInfo, error)
}

type BaseResp struct {
	Code int    `json:"code" example:"0"`
	Msg  string `json:"msg" example:"ok"`
}

type ContractContentResp struct {
	BaseResp
	Contracts []string `json:"contracts"`
}

type DeployedContractResp struct {
	BaseResp
	ContractURLs []string `json:"url"`
}

type nodeInfoResp struct {
	BaseResp
	Node *nodeInfo `json:"node"`
}

type nodeInfo struct {
	NodeType string `json:"nodeType"`
	NodeId   string `json:"nodeId"`
	PubKey   string `json:"pubKey"`
	Host     string `json:"host"`
}

type ContractStatusResp struct {
	BaseResp
	Status string `json:"status"`
}

func (p *NodeClient) GetChannelOpenFeeReq() (*wwire.ChannelOpenFeeInfo, error) {
	if p == nil || p.RESTClient == nil || p.Http == nil {
		return nil, fmt.Errorf("node client HTTP transport is not configured")
	}
	url := p.GetUrl(wwire.QUERY_INFO_CHANNEL_FEE)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result wwire.ChannelOpenFeeResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}
	if result.Code != 0 {
		return nil, fmt.Errorf("%s", result.Msg)
	}
	if result.Info == nil || result.Info.OpenFee == nil {
		return nil, fmt.Errorf("empty channel open fee info")
	}
	return result.Info, nil
}

type NodeClient struct {
	*RESTClient
}

func NewNodeClient(scheme, host, proxy string, http HttpClient) *NodeClient {
	client := NewRESTClient(scheme, host, proxy, http)
	return &NodeClient{client}
}

func (p *NodeClient) GetNodeInfoReq(nodeId string) (*Node, error) {
	url := p.GetUrl("/info/node/" + nodeId)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	var result nodeInfoResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}
	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}
	if result.Node == nil {
		return nil, fmt.Errorf("empty node info %s", nodeId)
	}

	node := &Node{
		NodeType: result.Node.NodeType,
		Host:     result.Node.Host,
	}
	if result.Node.NodeId != "" {
		nodeIdKey, err := utils.ParsePubkey(result.Node.NodeId)
		if err == nil {
			node.NodeId = nodeIdKey
		}
	}
	if result.Node.PubKey != "" {
		pubKey, err := utils.ParsePubkey(result.Node.PubKey)
		if err == nil {
			node.Pubkey = pubKey
		}
	}

	return node, nil
}

func (p *NodeClient) GetSupportedContractsReq() ([]string, error) {
	url := p.GetUrl(wwire.QUERY_INFO_SUPPORT_CONTRACTS)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	// Unmarshal the response.
	var result ContractContentResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.Contracts, nil
}

func (p *NodeClient) GetDeployedContractsReq() ([]string, error) {
	url := p.GetUrl(wwire.QUERY_INFO_DEPLOYED_CONTRACTS)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return nil, err
	}

	// Unmarshal the response.
	var result DeployedContractResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.ContractURLs, nil
}

func (p *NodeClient) GetContractStatusReq(contractUrl string) (string, error) {
	url := p.GetUrl(wwire.QUERY_INFO_CONTRACT + "/" + contractUrl)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result ContractStatusResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Status, nil
}

func (p *NodeClient) GetContractAnalyticsReq(contractUrl string) (string, error) {
	url := p.GetUrl(wwire.QUERY_INFO_CONTRACT_ANALYTICS + "/" + contractUrl)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result ContractStatusResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Status, nil
}

func (p *NodeClient) SendPerformRemoteActionReq(info *RemoteActionPerformReservation) error {
	req := wwire.PerformActionReq{
		PerformActionRequest: *info.req,
		Sig:                  info.ReqSig,
	}

	buff, err := json.Marshal(&req)
	if err != nil {
		return err
	}

	url := p.GetUrl(wwire.STP_PERFORM_ACTION_REQ)
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return err
	}

	var result wwire.PerformActionResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return err
	}

	if result.Code != 0 {
		Log.Errorf("SendPerformActionReq failed, %s", result.Msg)
		return fmt.Errorf("%s", result.Msg)
	}

	info.Id = result.Id
	info.ServiceAddr = result.ServiceAddress
	info.ServiceFee = result.ServiceFee
	info.Invoice = result.Invoice
	info.InvoiceSig = result.InvoiceSig

	return nil
}

var ErrRemoteActionReservationNotFound = errors.New("remote action reservation not found")

func RemoteActionReservationNotFoundMessage(id int64) string {
	return fmt.Sprintf("%s: %d", ErrRemoteActionReservationNotFound, id)
}

func (p *NodeClient) SendPerformRemoteActionAckReq(info *RemoteActionPerformReservation) error {
	req := wwire.PerformActionAckReq{
		Id:      info.Id,
		FeeTx:   info.FeeTx,
		FeeTxId: info.FeeTxId,
	}
	sig, err := signRPCMessage(info.LocalWallet(), req)
	if err != nil {
		return err
	}
	req.Sig = sig

	buff, err := json.Marshal(&req)
	if err != nil {
		return err
	}

	url := p.GetUrl(wwire.STP_PERFORM_ACTION_ACK)
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return err
	}

	var result wwire.PerformActionAckResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return err
	}

	if result.Code != 0 {
		Log.Errorf("SendPerformActionAckReq failed, %s", result.Msg)
		if result.Msg == RemoteActionReservationNotFoundMessage(info.Id) ||
			result.Msg == fmt.Sprintf("can't find reservation  %d action", info.Id) {
			return fmt.Errorf("%w: %d", ErrRemoteActionReservationNotFound, info.Id)
		}
		return fmt.Errorf("%s", result.Msg)
	}

	info.Status = ResvStatus(result.Status)
	info.ActionResvId = result.ActionResvId
	info.ActionStatus = result.ActionStatus
	info.ActionResult = result.ActionResult

	return nil
}

func (p *NodeClient) GetContractInvokeHistoryReq(contractUrl string, start, limit int) (string, error) {
	url := p.GetUrl(wwire.QUERY_INFO_CONTRACT_INVOKE_HISTORY + "/" + contractUrl)
	if start != 0 || limit != 0 {
		url.Query = make(map[string]string)
		url.Query["start"] = fmt.Sprintf("%d", start)
		url.Query["limit"] = fmt.Sprintf("%d", limit)
	}
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result ContractStatusResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Status, nil
}

func (p *NodeClient) GetContractInvokeHistoryByAddressReq(contractUrl, address string, start, limit int) (string, error) {

	url := p.GetUrl(wwire.QUERY_INFO_CONTRACT_USERHISTORY + "/" + contractUrl + "/" + address)
	if start != 0 || limit != 0 {
		url.Query = make(map[string]string)
		url.Query["start"] = fmt.Sprintf("%d", start)
		url.Query["limit"] = fmt.Sprintf("%d", limit)
	}
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result ContractStatusResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Status, nil
}

func (p *NodeClient) GetContractInvokeItemByInUtxoReq(contractUrl, inUtxo string) (string, error) {

	url := p.GetUrl(wwire.QUERY_INFO_CONTRACT_INVOKE_ITEM + "/" + contractUrl + "/" + inUtxo)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result ContractStatusResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Status, nil
}

func (p *NodeClient) GetContractAllAddressesReq(contractUrl string, start, limit int) (string, error) {

	url := p.GetUrl(wwire.QUERY_INFO_CONTRACT_ALLUSER + "/" + contractUrl)
	if start != 0 || limit != 0 {
		url.Query = make(map[string]string)
		url.Query["start"] = fmt.Sprintf("%d", start)
		url.Query["limit"] = fmt.Sprintf("%d", limit)
	}
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result ContractStatusResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Status, nil
}

func (p *NodeClient) GetContractStatusByAddressReq(contractUrl, address string) (string, error) {
	url := p.GetUrl(wwire.QUERY_INFO_CONTRACT_USER + "/" + contractUrl + "/" + address)
	rsp, err := p.Http.SendGetRequest(url)
	if err != nil {
		Log.Errorf("SendGetRequest %v failed. %v", url, err)
		return "", err
	}

	// Unmarshal the response.
	var result ContractStatusResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return "", err
	}

	if result.Code != 0 {
		Log.Errorf("%v response message %s", url, result.Msg)
		return "", fmt.Errorf("%s", result.Msg)
	}

	return result.Status, nil
}

func (p *NodeClient) SendSigReq(req *wwire.SignRequest,
	sig []byte) ([][][]byte, error) {

	signedReq := wwire.SignReq{
		SignRequest: *req,
		Sig:         sig,
	}

	buff, err := json.Marshal(&signedReq)
	if err != nil {
		return nil, err
	}

	url := p.GetUrl(wwire.STP_ACTION_SIGN)
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return nil, err
	}

	var result wwire.SignResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		Log.Errorf("SendBootstrapSigReq failed, %s", result.Msg)
		return nil, fmt.Errorf("%s", result.Msg)
	}

	return result.TxSig, nil
}

func (p *NodeClient) SendActionResultNfty(localWallet common.Wallet, msgId int64, action string, ret int, reason string) error {

	req := wwire.ActionResultNotify{
		MsgHeader: wwire.NewMsgHeader(),
		Id:        msgId,
		Action:    action,
		Result:    ret,
		Reason:    reason,
	}
	encodeSTPAssetNotice(&req)
	// Only the empty, read-only readiness probe can be sent without a wallet.
	if localWallet != nil {
		req.PubKey = localWallet.GetPaymentPubKey().SerializeCompressed()
		sig, err := signRPCMessage(localWallet, req)
		if err != nil {
			return err
		}
		req.Sig = sig
	} else if msgId != 0 || action != "" || ret != 0 || reason != "" {
		return fmt.Errorf("missing action result signer")
	}

	buff, err := json.Marshal(&req)
	if err != nil {
		return err
	}

	url := p.GetUrl(wwire.STP_ACTION_NFTY)
	rsp, err := p.Http.SendPostRequest(url, buff)
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return err
	}

	var result wwire.ActionResultResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return err
	}

	if result.Code != 0 {
		Log.Errorf("SendActionResultNfty failed, %s", result.Msg)
		return fmt.Errorf("%s", result.Msg)
	}

	return nil
}

func (p *NodeClient) SendPingReq(req *wwire.PingReq) (*wwire.PingResp, error) {
	return p.SendPingReqContext(context.Background(), req)
}

func (p *NodeClient) SendPingReqContext(ctx context.Context, req *wwire.PingReq) (*wwire.PingResp, error) {
	if p == nil || p.RESTClient == nil || p.Http == nil {
		return nil, fmt.Errorf("node HTTP client is not initialized")
	}
	buff, err := json.Marshal(&req)
	if err != nil {
		return nil, err
	}

	url := p.GetUrl(wwire.STP_PING)
	var rsp []byte
	if contextClient, ok := p.Http.(ContextHttpClient); ok {
		rsp, err = contextClient.SendPostRequestContext(ctx, url, buff)
	} else {
		rsp, err = p.Http.SendPostRequest(url, buff)
	}
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return nil, err
	}
	Log.Infof("Send PING to %s", url.String())

	var result wwire.PingResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	return &result, nil
}

func (p *NodeClient) SendActionSyncReq(req *wwire.ActionSyncReq) (*wwire.ActionSyncResp, error) {
	return p.SendActionSyncReqContext(context.Background(), req)
}

func (p *NodeClient) SendActionSyncReqContext(ctx context.Context, req *wwire.ActionSyncReq) (*wwire.ActionSyncResp, error) {
	if p == nil || p.RESTClient == nil || p.Http == nil {
		return nil, fmt.Errorf("node HTTP client is not initialized")
	}
	buff, err := json.Marshal(&req)
	if err != nil {
		return nil, err
	}

	url := p.GetUrl(wwire.STP_ACTION_SYNC)
	var rsp []byte
	if contextClient, ok := p.Http.(ContextHttpClient); ok {
		rsp, err = contextClient.SendPostRequestContext(ctx, url, buff)
	} else {
		rsp, err = p.Http.SendPostRequest(url, buff)
	}
	if err != nil {
		Log.Errorf("SendPostRequest %v failed. %v", url, err)
		return nil, err
	}

	var result wwire.ActionSyncResp
	if err := json.Unmarshal(rsp, &result); err != nil {
		Log.Errorf("Unmarshal failed. %v\n%s", err, string(rsp))
		return nil, err
	}

	if result.Code != 0 {
		return nil, fmt.Errorf("STP action sync rejected (code %d): %s", result.Code, result.Msg)
	}
	return &result, nil
}

// MessageServiceRPCClient is optional so in-process channel test doubles do not
// have to implement the MessageManager transport.
type MessageServiceRPCClient interface {
	SendMessageServiceReq(req *swire.MessageServiceRequest) (*swire.MessageServiceResponse, error)
}

func (p *NodeClient) SendMessageServiceReq(req *swire.MessageServiceRequest) (*swire.MessageServiceResponse, error) {
	if p == nil || p.RESTClient == nil || p.Http == nil || req == nil {
		return nil, fmt.Errorf("message service HTTP transport is not configured")
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	url := p.GetUrl(swire.MessageServicePath)
	rsp, err := p.Http.SendPostRequest(url, body)
	if err != nil {
		return nil, err
	}
	var result swire.MessageServiceResponse
	if err := json.Unmarshal(rsp, &result); err != nil {
		return nil, err
	}
	if result.Code != 0 {
		if result.ErrorCode == "DIRECT_RATE_LIMITED" {
			return &result, &MessageServiceRateLimitError{RetryAfter: time.Duration(result.RetryAfterMS) * time.Millisecond}
		}
		if result.Msg == "" {
			result.Msg = "message service request failed"
		}
		return &result, fmt.Errorf("%s", result.Msg)
	}
	return &result, nil
}
