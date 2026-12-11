package wallet

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	wwire "github.com/sat20-labs/sat20wallet/sdk/wire"
)

func TestChannelHeartbeatSyncOverHTTP(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reject bool
		bad    bool
	}{
		{name: "install_verified_snapshot"},
		{name: "reject_protocol_error", reject: true},
		{name: "reject_invalid_snapshot", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &channelHeartbeatTestClient{}
			manager, channel := newSignedChannelSyncState(t, fixture)
			oldHeight := channel.CommitHeight
			newHeight := fixture.response.CommitHeight
			fixture.response.Code = 1
			fixture.response.Msg = "commit height inconsistent"
			if tc.reject {
				fixture.syncResponse.Code = -1
				fixture.syncResponse.Msg = "sync rejected by peer"
				// Even a valid snapshot must not be installed on a failed reply.
			}
			if tc.bad {
				fixture.syncResponse.ChannelData = []byte("invalid snapshot")
			}
			var pings, syncs atomic.Int32
			const prefix = "/stp/testnet"
			mux := http.NewServeMux()
			mux.HandleFunc(prefix+wwire.STP_PING, func(w http.ResponseWriter, r *http.Request) {
				var req wwire.PingReq
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
					req.Channel == nil || req.Channel.ChannelId != channel.ChannelId || req.Channel.CommitHeight != oldHeight {
					t.Error("heartbeat did not report the existing, older channel")
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				pings.Add(1)
				_ = json.NewEncoder(w).Encode(fixture.response)
			})
			mux.HandleFunc(prefix+wwire.STP_ACTION_SYNC, func(w http.ResponseWriter, r *http.Request) {
				syncs.Add(1)
				_ = json.NewEncoder(w).Encode(fixture.syncResponse)
			})
			s := httptest.NewServer(mux)
			defer s.Close()
			host := strings.TrimPrefix(s.URL, "http://")
			client := NewNodeClient("http", host, prefix, &NetClient{Client: s.Client()})
			manager.serverNode = NewNode(client, host, SERVER_NODE, manager.serverNode.NodeId, manager.serverNode.Pubkey)
			manager.runChannelHeartbeatTick()

			want := newHeight
			if tc.reject || tc.bad {
				want = oldHeight
			}
			if pings.Load() != 1 || syncs.Load() != 1 {
				t.Fatalf("ping/sync requests = %d/%d, want 1/1", pings.Load(), syncs.Load())
			}
			stored, err := manager.LoadChannelInDB(channel.ChannelId)
			if err != nil {
				t.Fatal(err)
			}
			if channel.CommitHeight != want || stored.CommitHeight != want {
				t.Fatalf("runtime/stored height = %d/%d, want %d", channel.CommitHeight, stored.CommitHeight, want)
			}
			if tc.reject {
				_, err := client.SendActionSyncReqContext(context.Background(), &wwire.ActionSyncReq{})
				if err == nil || !strings.Contains(err.Error(), "sync rejected by peer") {
					t.Fatalf("protocol rejection reason was not retained: %v", err)
				}
			}
		})
	}
}
