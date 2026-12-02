//go:build with_gvisor && !no_tailscale

package outbound

import (
	"context"
	"crypto/rand"
	"net/url"
	"time"

	C "github.com/metacubex/mihomo/constant"

	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/types/key"
)

const tailscaleLoginTimeout = 10 * time.Minute

// BeginTailscaleLogin joins an active login or starts one owned by the
// outbound. Returning to the browser never cancels the IPN subscription.
func (t *Tailscale) BeginTailscaleLogin() (C.TailscaleOperation, error) {
	t.lifecycleMu.Lock()
	defer t.lifecycleMu.Unlock()
	if t.closed {
		return C.TailscaleOperation{}, errTailscaleClosed
	}
	if t.activeLogin != nil {
		return copyTailscaleOperation(t.activeLogin), nil
	}
	if _, err := t.beginStartLocked(true); err != nil {
		return C.TailscaleOperation{}, err
	}
	ctx, cancel := context.WithTimeout(t.ctx, tailscaleLoginTimeout)
	t.loginCancel = cancel
	op := C.TailscaleOperation{ID: rand.Text(), Phase: "waitingUrl"}
	t.activeLogin = &op
	go t.runLogin(ctx, cancel, op.ID)
	return op, nil
}

func copyTailscaleOperation(op *C.TailscaleOperation) C.TailscaleOperation {
	result := *op
	if result.URL != nil {
		result.URL = new(*result.URL)
	}
	return result
}

func (t *Tailscale) TailscaleOperation(id string) (C.TailscaleOperation, bool) {
	t.lifecycleMu.Lock()
	defer t.lifecycleMu.Unlock()
	for _, op := range []*C.TailscaleOperation{t.activeLogin, t.lastLogin} {
		if op != nil && op.ID == id {
			return copyTailscaleOperation(op), true
		}
	}
	return C.TailscaleOperation{}, false
}

func (t *Tailscale) activeLoginIDLocked() *string {
	if t.activeLogin == nil {
		return nil
	}
	return new(t.activeLogin.ID)
}

// CancelTailscaleLogin forgets this generation's observation. Existing
// connections and the server's own already-initiated login can continue.
func (t *Tailscale) CancelTailscaleLogin() {
	t.lifecycleMu.Lock()
	defer t.lifecycleMu.Unlock()
	t.cancelLoginLocked()
}

func (t *Tailscale) cancelLoginLocked() {
	if t.loginCancel != nil {
		t.loginCancel()
		t.releaseLoginClaimLocked()
		t.loginCancel = nil
	}
	t.activeLogin = nil
	t.lastLogin = nil
}

func (t *Tailscale) runLogin(ctx context.Context, cancel context.CancelFunc, id string) {
	defer cancel()
	message := t.watchLogin(ctx, id)
	phase := "complete"
	if ctx.Err() == context.DeadlineExceeded {
		phase, message = "timeout", "Tailscale login timed out"
	} else if message != "" {
		phase = "failed"
	}
	t.lifecycleMu.Lock()
	defer t.lifecycleMu.Unlock()
	if t.activeLogin != nil && t.activeLogin.ID == id {
		t.loginCancel = nil
		t.releaseLoginClaimLocked()
		t.lastLogin = &C.TailscaleOperation{ID: id, Phase: phase, Message: message}
		t.activeLogin = nil
	}
}

// watchLogin returns only fixed messages. LocalAPI and bus errors can contain
// login URLs or control-plane diagnostics that should stay out of responses.
func (t *Tailscale) watchLogin(ctx context.Context, id string) string {
	lc, err := t.startClient(ctx)
	if err != nil {
		return "Could not start the Tailscale client"
	}
	watcher, err := lc.WatchIPNBus(ctx, ipn.NotifyInitialState|ipn.NotifyInitialStatus)
	if err != nil {
		return "Could not subscribe to Tailscale login updates"
	}
	defer watcher.Close()

	initial, err := watcher.Next()
	if err != nil || initial.ErrMessage != nil || initial.InitialStatus == nil {
		return "Could not read the initial Tailscale status"
	}
	original, ok := tailscaleLoginBaseline(ctx, lc, initial.InitialStatus)
	if !ok {
		return "Could not confirm the existing Tailscale node key"
	}
	if err := lc.StartLoginInteractive(ctx); err != nil {
		return "Could not request Tailscale login"
	}
	if initial.InitialStatus.BackendState == ipn.NeedsMachineAuth.String() {
		t.setLoginPhase(id, "waitingApproval", nil)
	}
	for {
		n, err := watcher.Next()
		if err != nil {
			return "Lost the Tailscale login subscription"
		}
		if n.ErrMessage != nil {
			return "Tailscale reported a login error"
		}
		if n.BrowseToURL != nil {
			u, err := url.Parse(*n.BrowseToURL)
			if err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil {
				t.setLoginPhase(id, "waitingUser", n.BrowseToURL)
			}
		}
		if n.State == nil && n.SelfChange == nil && n.LoginFinished == nil {
			continue
		}

		// State and key changes can arrive in either order. Read both from
		// the same current snapshot so stale queued events cannot prove success.
		st, err := lc.StatusWithoutPeers(ctx)
		if err != nil || st == nil {
			return "Could not confirm the Tailscale status"
		}
		switch st.BackendState {
		case ipn.NeedsMachineAuth.String():
			t.setLoginPhase(id, "waitingApproval", nil)
		case ipn.Running.String():
			if current := tailscaleSelfKey(st); !current.IsZero() && current != original {
				return ""
			}
		}
	}
}

// Self comes from the netmap, which may not have arrived on a cold or expired
// node. HaveNodeKey comes from persisted prefs. In that case TailnetLockStatus
// exposes the persisted public key even when tailnet lock is not enabled.
func tailscaleLoginBaseline(ctx context.Context, lc tailscaleLocalClient, st *ipnstate.Status) (key.NodePublic, bool) {
	k := tailscaleSelfKey(st)
	if !k.IsZero() || !st.HaveNodeKey {
		return k, true
	}
	// This method is absent in builds using ts_omit_tailnetlock.
	reader, ok := lc.(interface {
		TailnetLockStatus(context.Context) (*ipnstate.TailnetLockStatus, error)
	})
	if !ok {
		return k, false
	}
	status, err := reader.TailnetLockStatus(ctx)
	if err != nil || status == nil || status.NodeKey == nil || status.NodeKey.IsZero() {
		return k, false
	}
	return *status.NodeKey, true
}

func tailscaleSelfKey(st *ipnstate.Status) key.NodePublic {
	if st.Self == nil {
		return key.NodePublic{}
	}
	return st.Self.PublicKey
}

func (t *Tailscale) setLoginPhase(id, phase string, url *string) {
	t.lifecycleMu.Lock()
	defer t.lifecycleMu.Unlock()
	if op := t.activeLogin; op != nil && op.ID == id {
		op.Phase, op.URL = phase, url
	}
}
