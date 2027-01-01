package voice

import (
	"context"
	"strings"
	"testing"

	"github.com/jpaquay/shelfbox/internal/aiclient"
)

func TestVoiceHardenR48_ReconnectStaleEpochDoesNotStopNewSession(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		keySource string
		revoked   bool
		fresh     aiclient.Target
		fromSrv   bool
	}{
		{
			name:      "check revoked superseded",
			keySource: "settings",
			revoked:   true,
			fresh:     aiclient.ForAPIKey("dummy-key-r48"),
		},
		{
			name:      "unconfigured target superseded",
			keySource: "env",
			fresh:     aiclient.Target{},
		},
		{
			name:      "settings downgraded to server superseded",
			keySource: "settings",
			fresh:     aiclient.ForAPIKey("dummy-key-r48"),
			fromSrv:   true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			outCh := newOutChannel(8)
			var bridge *liveBridge
			advanceEpoch := func() {
				bridge.mu.Lock()
				bridge.epoch = 2
				bridge.reconnecting = false
				bridge.resumeHandle = "active-new-session"
				bridge.mu.Unlock()
			}

			cfg := Config{
				Endpoint: "ws://127.0.0.1:1/unreachable",
			}
			if tc.revoked {
				cfg.CheckRevoked = func(_ context.Context) bool {
					advanceEpoch()
					return true
				}
			}

			bridge = newLiveBridge(context.Background(), cfg, nil, aiclient.ForAPIKey("dummy-key-r48"), tc.keySource, outCh)
			if !tc.revoked {
				bridge.resolveTarget = func(_ context.Context) (aiclient.Target, bool) {
					advanceEpoch()
					return tc.fresh, tc.fromSrv
				}
			}
			bridge.mu.Lock()
			bridge.epoch = 1
			bridge.reconnecting = true
			bridge.mu.Unlock()

			bridge.wg.Add(1)
			bridge.reconnectAfterGoAway(context.Background(), 1, aiclient.ForAPIKey("dummy-key-r48"), tc.keySource, DefaultVoice, "collection", "")
			bridge.wg.Wait()
			outCh.Close()

			bridge.mu.Lock()
			gotEpoch := bridge.epoch
			gotHandle := bridge.resumeHandle
			bridge.mu.Unlock()
			if gotEpoch != 2 {
				t.Fatalf("stale reconnect mutated newer session epoch: got %d, want 2", gotEpoch)
			}
			if gotHandle != "active-new-session" {
				t.Fatalf("stale reconnect called Stop() and cleared newer session handle: got %q", gotHandle)
			}

			for {
				f, ok := outCh.Pop()
				if !ok {
					break
				}
				if strings.Contains(string(f.data), `"type":"ERROR"`) {
					t.Fatalf("unexpected ERROR frame emitted by stale reconnect: %s", string(f.data))
				}
			}
		})
	}
}
