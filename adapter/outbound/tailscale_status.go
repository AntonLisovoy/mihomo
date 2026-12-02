//go:build with_gvisor && !no_tailscale

package outbound

import (
	"context"
	"errors"
	"time"

	C "github.com/metacubex/mihomo/constant"

	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
)

const tailscaleStatusTimeout = 3 * time.Second

type tailscaleLocalClient interface {
	WatchIPNBus(context.Context, ipn.NotifyWatchOpt) (*local.IPNBusWatcher, error)
	StartLoginInteractive(context.Context) error
	StatusWithoutPeers(context.Context) (*ipnstate.Status, error)
}

// TailscaleStatus reads the current state without starting the outbound.
func (t *Tailscale) TailscaleStatus(ctx context.Context) (C.TailscaleStatus, error) {
	t.lifecycleMu.Lock()
	status := C.TailscaleStatus{State: "idle", Tags: []string{}, ActiveOperationID: t.activeLoginIDLocked()}
	client, closed, startDone, startupErr := t.statusClient, t.closed, t.startDone, t.startErr
	if startupErr == nil {
		select {
		case <-t.backendInitCh:
			startupErr = t.backendInitErr
		default:
		}
	}
	t.lifecycleMu.Unlock()

	if closed {
		status.State = "stopped"
		return status, nil
	}
	if startupErr != nil {
		status.State = "error"
		return status, startupErr
	}
	if client == nil {
		if startDone != nil {
			status.State = "starting"
		}
		return status, nil
	}

	requestCtx, cancel := context.WithTimeout(ctx, tailscaleStatusTimeout)
	defer cancel()
	stopCancel := context.AfterFunc(t.ctx, cancel)
	defer stopCancel()
	raw, err := client.StatusWithoutPeers(requestCtx)

	t.lifecycleMu.Lock()
	closed = t.closed
	status.ActiveOperationID = t.activeLoginIDLocked()
	t.lifecycleMu.Unlock()
	if closed {
		status.State = "stopped"
		return status, nil
	}
	status.State = "error"
	if err != nil {
		return status, err
	}
	if raw == nil {
		return status, errors.New("empty Tailscale status")
	}

	switch raw.BackendState {
	case "Running":
		status.State = "running"
	case "NeedsLogin":
		status.State = "needsLogin"
	case "NeedsMachineAuth":
		status.State = "needsMachineAuth"
	case "Stopped":
		status.State = "stopped"
	case "Starting", "NoState":
		status.State = "starting"
	default:
		return status, errors.New("unknown Tailscale backend state")
	}

	if tailnet := raw.CurrentTailnet; tailnet != nil && tailnet.Name != "" {
		status.Tailnet = new(tailnet.Name)
	}
	if self := raw.Self; self != nil {
		if loginName := raw.User[self.UserID].LoginName; loginName != "" {
			status.LoginName = &loginName
		}
		if self.Tags != nil && self.Tags.Len() > 0 {
			status.Tags = self.Tags.AsSlice()
		}
		if self.KeyExpiry != nil && !self.KeyExpiry.IsZero() {
			status.KeyExpiry = new(self.KeyExpiry.UTC())
		}
		status.Expired = new(self.Expired)
	}
	return status, nil
}
