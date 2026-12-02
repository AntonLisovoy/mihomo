//go:build with_gvisor && !no_tailscale

package outbound

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	C "github.com/metacubex/mihomo/constant"

	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/tsnet"
	"tailscale.com/types/views"
)

// These fixtures only provide passive status. Any attempt to start login or
// subscribe to the bus through the embedded nil interface fails the test.
type passiveTailscaleClient struct {
	tailscaleLocalClient
	status func(context.Context) (*ipnstate.Status, error)
}

func tailscaleStatusFunc(f func(context.Context) (*ipnstate.Status, error)) passiveTailscaleClient {
	return passiveTailscaleClient{status: f}
}

func (f passiveTailscaleClient) StatusWithoutPeers(ctx context.Context) (*ipnstate.Status, error) {
	return f.status(ctx)
}

func TestTailscalePassiveStatus(t *testing.T) {
	var calls atomic.Int32
	ctx := context.Background()
	expiry := time.Date(2027, 2, 3, 4, 5, 6, 0, time.FixedZone("test", -5*60*60))
	tags := views.SliceOf([]string{"tag:router", "tag:office"})
	ready := &ipnstate.Status{
		BackendState: "Running",
		Self:         &ipnstate.PeerStatus{UserID: 42, Tags: &tags, KeyExpiry: &expiry, Expired: true},
		User: map[tailcfg.UserID]tailcfg.UserProfile{
			1:  {LoginName: "someone@example.com"},
			42: {LoginName: "owner@example.com"},
		},
		CurrentTailnet: &ipnstate.TailnetStatus{Name: "office.example", MagicDNSSuffix: "test.ts.net"},
	}
	source := tailscaleStatusFunc(func(ctx context.Context) (*ipnstate.Status, error) {
		calls.Add(1)
		if _, ok := ctx.Deadline(); !ok {
			t.Error("LocalAPI status request has no deadline")
		}
		return ready, nil
	})
	assertStatus := func(t *testing.T, adapter *Tailscale, want C.TailscaleStatus) {
		t.Helper()
		got, err := adapter.TailscaleStatus(ctx)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("TailscaleStatus returned %+v, %v; want %+v", got, err, want)
		}
	}
	t.Run("idle without starting a server", func(t *testing.T) {
		assertStatus(t, &Tailscale{}, C.TailscaleStatus{State: "idle", Tags: []string{}})
		if got := calls.Load(); got != 0 {
			t.Fatalf("status source called %d times for idle outbound", got)
		}
	})
	t.Run("starting before the client is published", func(t *testing.T) {
		assertStatus(t, &Tailscale{startDone: make(chan struct{})}, C.TailscaleStatus{State: "starting", Tags: []string{}})
	})
	t.Run("running identity and expiry", func(t *testing.T) {
		loginName := "owner@example.com"
		tailnet := "office.example"
		keyExpiry := time.Date(2027, 2, 3, 9, 5, 6, 0, time.UTC)
		expired := true
		assertStatus(t, &Tailscale{ctx: ctx, statusClient: source}, C.TailscaleStatus{
			State: "running", LoginName: &loginName, Tags: []string{"tag:router", "tag:office"},
			Tailnet: &tailnet, KeyExpiry: &keyExpiry, Expired: &expired,
		})
	})
	t.Run("missing status fields and distinct backend states", func(t *testing.T) {
		expired := false
		tailnet := "office.example"
		for _, tt := range []struct {
			raw  ipnstate.Status
			want C.TailscaleStatus
		}{
			{ipnstate.Status{BackendState: "NeedsLogin"}, C.TailscaleStatus{State: "needsLogin", Tags: []string{}}},
			{ipnstate.Status{BackendState: "NeedsMachineAuth", Self: &ipnstate.PeerStatus{UserID: 42}}, C.TailscaleStatus{State: "needsMachineAuth", Tags: []string{}, Expired: &expired}},
			{ipnstate.Status{BackendState: "Stopped", CurrentTailnet: ready.CurrentTailnet}, C.TailscaleStatus{State: "stopped", Tags: []string{}, Tailnet: &tailnet}},
			{ipnstate.Status{BackendState: "Starting"}, C.TailscaleStatus{State: "starting", Tags: []string{}}},
			{ipnstate.Status{BackendState: "NoState"}, C.TailscaleStatus{State: "starting", Tags: []string{}}},
		} {
			t.Run(tt.raw.BackendState, func(t *testing.T) {
				adapter := &Tailscale{ctx: ctx, statusClient: tailscaleStatusFunc(func(context.Context) (*ipnstate.Status, error) {
					return &tt.raw, nil
				})}
				assertStatus(t, adapter, tt.want)
			})
		}
	})
	t.Run("startup errors", func(t *testing.T) {
		stateDir := filepath.Join(t.TempDir(), "state")
		if err := os.WriteFile(stateDir, nil, 0600); err != nil {
			t.Fatal(err)
		}
		lifetime, cancel := context.WithCancel(ctx)
		adapter := &Tailscale{
			ctx: lifetime, cancel: cancel,
			server:        &tsnet.Server{Dir: stateDir},
			option:        TailscaleOption{StateDir: stateDir},
			backendInitCh: make(chan struct{}),
		}
		t.Cleanup(func() {
			if err := adapter.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
		failure := adapter.start()
		if failure == nil {
			t.Fatal("start succeeded with a file as state directory")
		}
		got, err := adapter.TailscaleStatus(ctx)
		if got.State != "error" || !errors.Is(err, failure) {
			t.Fatalf("TailscaleStatus returned %+v, %v; want error state and startup error", got, err)
		}
	})
	t.Run("LocalAPI errors", func(t *testing.T) {
		failure := errors.New("failed")
		adapter := &Tailscale{ctx: ctx, statusClient: tailscaleStatusFunc(func(context.Context) (*ipnstate.Status, error) {
			return nil, failure
		})}
		got, err := adapter.TailscaleStatus(ctx)
		if got.State != "error" || !errors.Is(err, failure) {
			t.Fatalf("TailscaleStatus returned %+v, %v; want error state and source error", got, err)
		}
	})
	t.Run("close cancels concurrent reads", func(t *testing.T) {
		const readers = 8
		lifetime, cancel := context.WithCancel(ctx)
		defer cancel()
		entered := make(chan struct{}, readers)
		adapter := &Tailscale{
			ctx: lifetime, cancel: cancel,
			statusClient: tailscaleStatusFunc(func(ctx context.Context) (*ipnstate.Status, error) {
				entered <- struct{}{}
				<-ctx.Done()
				err := ctx.Err()
				if !errors.Is(err, context.Canceled) {
					t.Errorf("status request ended with %v; want cancellation by Close", err)
				}
				return nil, err
			}),
		}
		readCtx, cancelReads := context.WithTimeout(ctx, 5*time.Second)
		defer cancelReads()
		var wg sync.WaitGroup
		for range readers {
			wg.Go(func() {
				got, err := adapter.TailscaleStatus(readCtx)
				if got.State != "stopped" || err != nil {
					t.Errorf("concurrent read returned %+v, %v; want stopped", got, err)
				}
			})
		}
		for range readers {
			select {
			case <-entered:
			case <-readCtx.Done():
				t.Fatal("concurrent calls did not all reach the source")
			}
		}
		if err := adapter.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		wg.Wait()
		assertStatus(t, adapter, C.TailscaleStatus{State: "stopped", Tags: []string{}})
	})
}
