package wallet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
	"github.com/stretchr/testify/require"
)

// Exercise the SDK HTTP transport with a real local candidate, signed child
// and recovery store. The CoreNode handler itself is covered in Transcend.
func TestChannelPaymentHTTPRounds(t *testing.T) {
	for _, tc := range []struct {
		name string
		lock bool
		old  bool
	}{
		{name: "unlock"},
		{name: "lock", lock: true},
		{name: "old-core-missing-child", old: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, rev, child := preparedRecoveryFixture(t, true)
			w := NewInternalWalletWithMnemonic(channelHeartbeatTestMnemonic, "", GetChainParam())
			f.manager.wallet = w
			f.channel.manager = f.manager
			f.channel.localWallet = w
			f.channel.PeerNodeId = f.channel.GetRemotePubKey().SerializeCompressed()
			rev.OldChannel.PeerNodeId = append([]byte(nil), f.channel.PeerNodeId...)
			require.NoError(t, f.manager.persistSTPCommitment(f.channel, f.channel.LocalCommitment, "local"))
			info := &PaymentReservation{RevocationInfo: *rev}
			info.SetLocalWallet(w)
			info.UnlockReq = &wwire.UnlockRequest{ChannelId: f.channel.ChannelId}
			info.LockReq = &wwire.LockRequest{ChannelId: f.channel.ChannelId}
			if tc.old {
				child = nil
			}
			const id = 5
			const prefix = "/testnet"
			paths := []string{wwire.STP_UNLOCK_REQ, wwire.STP_UNLOCK_COMMITSIG, wwire.STP_UNLOCK_REVOKEANDACK}
			if tc.lock {
				paths = []string{wwire.STP_LOCK_REQ, wwire.STP_LOCK_SIGANDREVOKE, wwire.STP_LOCK_ACK}
			}
			mux := http.NewServeMux()
			var mu sync.Mutex
			var seen []string
			track := func(path string, handler http.HandlerFunc) {
				mux.HandleFunc(prefix+path, handler)
			}
			track(paths[0], func(w http.ResponseWriter, _ *http.Request) {
				if tc.lock {
					_ = json.NewEncoder(w).Encode(wwire.LockResp{Id: id, CoreRecovery: child})
				} else {
					_ = json.NewEncoder(w).Encode(wwire.UnlockResp{Id: id, CoreRecovery: child})
				}
			})
			track(paths[1], func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					wwire.CommitSigInfo
					Id      int64           `json:"id"`
					Channel string          `json:"channel"`
					Sig     []byte          `json:"msgSig"`
					Rev     json.RawMessage `json:"rev"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RecoveryOnly ||
					req.Id != id || req.Channel != f.channel.ChannelId || len(req.Sig) == 0 || (tc.lock && (len(req.Rev) == 0 || string(req.Rev) == "null")) {
					t.Error("formal request was replaced by a separate recovery request")
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return
				}
				record, err := f.manager.readSTPPreparedRecovery(f.channel)
				if err != nil || record == nil {
					t.Errorf("main authorization arrived before durable child: %v", err)
					http.Error(w, "missing child", http.StatusBadRequest)
					return
				}
				if tc.lock {
					_ = json.NewEncoder(w).Encode(wwire.LockCommitSigAndRevokeResp{Id: id})
				} else {
					_ = json.NewEncoder(w).Encode(wwire.UnlockCommitSigResp{Id: id})
				}
			})
			track(paths[2], func(w http.ResponseWriter, _ *http.Request) {
				if tc.lock {
					_ = json.NewEncoder(w).Encode(wwire.LockAckResp{Id: id})
				} else {
					_ = json.NewEncoder(w).Encode(wwire.UnlockRevokeAndAckResp{Id: id})
				}
			})
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				seen = append(seen, strings.TrimPrefix(r.URL.Path, prefix))
				mu.Unlock()
				mux.ServeHTTP(w, r)
			}))
			defer s.Close()
			client := NewNodeClient("http", strings.TrimPrefix(s.URL, "http://"), prefix, &NetClient{Client: s.Client()})
			if tc.lock {
				require.NoError(t, client.SendLockReq(info))
				require.NoError(t, client.SendLockCommitSigAndRevokeReq(info))
				require.NoError(t, client.SendLockAckReq(info))
			} else {
				require.NoError(t, client.SendUnlockReq(info))
				err := client.SendUnlockCommitSigReq(info)
				if tc.old {
					require.ErrorContains(t, err, "invalid channel recovery preparation response")
					paths = paths[:1]
				} else {
					require.NoError(t, err)
					require.NoError(t, client.SendUnlockRevokeAndAckReq(info))
				}
			}
			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, paths, seen)
		})
	}
}
