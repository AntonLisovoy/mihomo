//go:build with_gvisor && !no_tailscale

package outbound

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	C "github.com/metacubex/mihomo/constant"

	"tailscale.com/client/local"
	"tailscale.com/feature/buildfeatures"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// LocalAPI transport inside a synctest bubble. Each notify is decoded by the
// same streaming watcher used in production. Wait drains its work before the
// fixture changes the status returned by the next request.
type loginTransport struct {
	persistedKey *key.NodePublic
	t            *testing.T
	status       ipnstate.Status
	url          string
	watchErr     error
	events       chan ipn.Notify
	reader       *io.PipeReader
	panelStarts  int
}

func (f *loginTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	response := &http.Response{StatusCode: 200, Body: http.NoBody}
	switch r.URL.Path {
	case "/localapi/v0/watch-ipn-bus":
		var mask ipn.NotifyWatchOpt
		if err := mask.UnmarshalText([]byte(r.URL.Query().Get("mask"))); err != nil || mask != ipn.NotifyInitialState|ipn.NotifyInitialStatus {
			f.t.Errorf("unexpected watch mask %v (%v)", mask, err)
		}
		if f.watchErr != nil {
			return nil, f.watchErr
		}
		pr, pw := io.Pipe()
		events := make(chan ipn.Notify, 8)
		f.events, f.reader = events, pr
		go func() {
			defer pw.Close()
			for {
				select {
				case <-r.Context().Done():
					return
				case n := <-events:
					if err := json.NewEncoder(pw).Encode(n); err != nil {
						return
					}
				}
			}
		}()
		response.Body = pr
	case "/localapi/v0/login-interactive":
		f.panelStarts++
		if f.events == nil {
			f.t.Error("login requested before subscription")
		} else if f.url != "" {
			f.events <- ipn.Notify{BrowseToURL: new(f.url)}
		}
		response.StatusCode = 204
	case "/localapi/v0/tka/status":
		if f.panelStarts != 0 {
			f.t.Error("read persisted key after starting interactive login")
		}
		b, err := json.Marshal(ipnstate.TailnetLockStatus{NodeKey: f.persistedKey})
		if err != nil {
			return nil, err
		}
		response.Body = io.NopCloser(strings.NewReader(string(b)))
	case "/localapi/v0/status":
		if r.URL.Query().Get("peers") != "false" {
			f.t.Error("requested peer data")
		}
		b, err := json.Marshal(f.status)
		if err != nil {
			return nil, err
		}
		response.Body = io.NopCloser(strings.NewReader(string(b)))
	default:
		return nil, errors.New("unexpected LocalAPI path")
	}
	return response, nil
}

func TestTailscaleLogin(t *testing.T) {
	oldKey, nextKey := key.NewNode().Public(), key.NewNode().Public()
	status := func(state ipn.State, k key.NodePublic) ipnstate.Status {
		s := ipnstate.Status{BackendState: state.String(), HaveNodeKey: !k.IsZero()}
		if !k.IsZero() {
			s.Self = &ipnstate.PeerStatus{PublicKey: k}
		}
		return s
	}
	const url = "https://auth.example.test/a/private-token"
	run := func(name string, test func(*testing.T, *Tailscale, *loginTransport)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &loginTransport{t: t, status: status(ipn.Running, oldKey)}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ready := make(chan struct{})
				close(ready)
				a := &Tailscale{ctx: ctx, cancel: cancel, startDone: ready, statusClient: &local.Client{Transport: f, OmitAuth: true}}
				test(t, a, f)
			})
		})
	}
	begin := func(t *testing.T, a *Tailscale) string {
		t.Helper()
		op, err := a.BeginTailscaleLogin()
		if err != nil || op.ID == "" {
			t.Fatalf("begin returned %+v, %v", op, err)
		}
		return op.ID
	}
	stage := func(t *testing.T, a *Tailscale, id, phase, wantURL string) C.TailscaleOperation {
		t.Helper()
		synctest.Wait()
		op, ok := a.TailscaleOperation(id)
		if !ok || op.ID != id || op.Phase != phase ||
			(wantURL == "" && op.URL != nil) || (wantURL != "" && (op.URL == nil || *op.URL != wantURL)) {
			t.Fatalf("lookup returned %+v, %v; want %s and URL present=%v", op, ok, phase, wantURL != "")
		}
		return op
	}
	initial := func(t *testing.T, f *loginTransport) {
		t.Helper()
		synctest.Wait()
		if f.events == nil || f.panelStarts != 0 {
			t.Fatalf("expected subscription awaiting first snapshot; starts=%d", f.panelStarts)
		}
		st := f.status
		f.events <- ipn.Notify{InitialStatus: &st}
		synctest.Wait()
		if f.panelStarts != 1 {
			t.Fatalf("panel login calls = %d", f.panelStarts)
		}
	}
	assertReleased := func(t *testing.T, f *loginTransport) {
		t.Helper()
		// Closing the writer alone yields EOF. ErrClosedPipe demonstrates
		// that the watcher explicitly closed the response body.
		if _, err := f.reader.Read(make([]byte, 1)); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("watcher body not released, read error = %v", err)
		}
	}

	run("concurrent callers reattach after begin returns", func(t *testing.T, a *Tailscale, f *loginTransport) {
		var wg sync.WaitGroup
		var ops [2]C.TailscaleOperation
		var errs [2]error
		for i := range ops {
			wg.Go(func() { ops[i], errs[i] = a.BeginTailscaleLogin() })
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil || ops[0].ID == "" || ops[0].ID != ops[1].ID {
			t.Fatalf("concurrent starts returned %+v, %v", ops, errs)
		}
		id := ops[0].ID
		initial(t, f)
		st, err := a.TailscaleStatus(context.Background())
		if err != nil || st.ActiveOperationID == nil || *st.ActiveOperationID != id {
			t.Fatalf("status cannot rediscover operation: %+v %v", st, err)
		}
		// A stale Running notification and the original key cannot prove renewal.
		f.events <- ipn.Notify{State: new(ipn.Running)}
		stage(t, a, id, "waitingUrl", "")
		f.events <- ipn.Notify{SelfChange: &tailcfg.Node{Key: nextKey}}
		stage(t, a, id, "waitingUrl", "")
		f.events <- ipn.Notify{BrowseToURL: new(url)}
		stage(t, a, id, "waitingUser", url)
		f.status = status(ipn.Running, nextKey)
		f.events <- ipn.Notify{SelfChange: &tailcfg.Node{Key: nextKey}}
		stage(t, a, id, "complete", "")
		assertReleased(t, f)
		st, err = a.TailscaleStatus(context.Background())
		if err != nil || st.ActiveOperationID != nil {
			t.Fatalf("completed operation still active: %+v %v", st, err)
		}
	})

	// A profile may have a persisted key before the first netmap supplies
	// Self.PublicKey, including when the persisted session has expired.
	for _, initialState := range []ipn.State{ipn.Starting, ipn.NeedsLogin} {
		run("persisted identity without netmap "+initialState.String(), func(t *testing.T, a *Tailscale, f *loginTransport) {
			if !buildfeatures.HasTailnetLock {
				t.Skip("LocalAPI persisted public key reader is compiled out")
			}
			f.status = ipnstate.Status{HaveNodeKey: true, BackendState: initialState.String()}
			f.persistedKey = &oldKey
			f.url = url
			id := begin(t, a)
			initial(t, f)
			stage(t, a, id, "waitingUser", url)
			if initialState == ipn.Starting {
				f.status = status(ipn.Running, oldKey)
				f.events <- ipn.Notify{State: new(ipn.Running)}
				stage(t, a, id, "waitingUser", url)
			}
			// An expired profile can receive its first netmap only after
			// renewal. Its persisted public key still proves rotation.
			f.status = status(ipn.Running, nextKey)
			f.events <- ipn.Notify{SelfChange: &tailcfg.Node{Key: nextKey}}
			stage(t, a, id, "complete", "")
		})
	}

	run("persisted key missing from LocalAPI", func(t *testing.T, a *Tailscale, f *loginTransport) {
		id := begin(t, a)
		synctest.Wait()
		f.events <- ipn.Notify{InitialStatus: &ipnstate.Status{BackendState: "Starting", HaveNodeKey: true}}
		op := stage(t, a, id, "failed", "")
		if op.Message == "" || f.panelStarts != 0 {
			t.Fatalf("started login without a reliable baseline: %+v calls=%d", op, f.panelStarts)
		}
		assertReleased(t, f)
	})

	run("changed key before running", func(t *testing.T, a *Tailscale, f *loginTransport) {
		id := begin(t, a)
		initial(t, f)
		f.status = status(ipn.Starting, nextKey)
		f.events <- ipn.Notify{SelfChange: &tailcfg.Node{Key: nextKey}}
		stage(t, a, id, "waitingUrl", "")
		f.status = status(ipn.Running, nextKey)
		f.events <- ipn.Notify{State: new(ipn.Running)}
		stage(t, a, id, "complete", "")
	})

	run("cold server replays its existing URL on explicit login", func(t *testing.T, a *Tailscale, f *loginTransport) {
		// Simulate tsnet.Start still in progress. It issues its own login
		// before publishing LocalAPI, when nobody can receive BrowseToURL.
		lc := a.statusClient
		a.startDone = make(chan struct{})
		a.statusClient = nil
		id := begin(t, a)
		stage(t, a, id, "waitingUrl", "")
		if f.events != nil || f.panelStarts != 0 {
			t.Fatal("subscribed or requested panel login before tsnet.Start finished")
		}
		f.status = status(ipn.NeedsLogin, key.NodePublic{})
		f.url = url // tsnet's internal login has already obtained this URL
		a.lifecycleMu.Lock()
		a.statusClient = lc
		close(a.startDone)
		a.lifecycleMu.Unlock()
		initial(t, f) // exactly one subsequent panel request, which replays f.url
		stage(t, a, id, "waitingUser", url)
		f.status = status(ipn.Running, key.NodePublic{})
		f.events <- ipn.Notify{State: new(ipn.Running)}
		stage(t, a, id, "waitingUser", url)
		f.status = status(ipn.NeedsMachineAuth, nextKey)
		f.events <- ipn.Notify{State: new(ipn.NeedsMachineAuth)}
		stage(t, a, id, "waitingApproval", "")
		f.status = status(ipn.Running, nextKey)
		f.events <- ipn.Notify{State: new(ipn.Running)}
		stage(t, a, id, "complete", "")
	})

	run("initial machine approval", func(t *testing.T, a *Tailscale, f *loginTransport) {
		f.status = status(ipn.NeedsMachineAuth, oldKey)
		id := begin(t, a)
		initial(t, f)
		stage(t, a, id, "waitingApproval", "")
	})

	run("error after link fails immediately and allows retry", func(t *testing.T, a *Tailscale, f *loginTransport) {
		f.url = url
		id := begin(t, a)
		initial(t, f)
		stage(t, a, id, "waitingUser", url)
		start := time.Now()
		f.events <- ipn.Notify{ErrMessage: new("private backend error " + url)}
		op := stage(t, a, id, "failed", "")
		if op.Message == "" || strings.Contains(op.Message, "private") || time.Now() != start {
			t.Fatalf("unsafe, empty or delayed error %+v", op)
		}
		assertReleased(t, f)
		f.url = ""
		retry := begin(t, a)
		if retry == id {
			t.Fatal("retry reused the operation ID")
		}
		stage(t, a, retry, "waitingUrl", "")
		stage(t, a, id, "failed", "") // last result remains readable while retrying
		f.events <- ipn.Notify{ErrMessage: new("private error during retry")}
		stage(t, a, retry, "failed", "")
		if _, found := a.TailscaleOperation(id); found {
			t.Fatal("retained two terminal operations")
		}
	})

	run("subscribe failure", func(t *testing.T, a *Tailscale, f *loginTransport) {
		f.watchErr = errors.New("private subscription error")
		op := stage(t, a, begin(t, a), "failed", "")
		if f.panelStarts != 0 || op.Message == "" || strings.Contains(op.Message, "private") {
			t.Fatalf("unsafe subscription failure %+v, starts=%d", op, f.panelStarts)
		}
	})
	run("timeout removes link and releases watcher", func(t *testing.T, a *Tailscale, f *loginTransport) {
		f.url = url
		id := begin(t, a)
		initial(t, f)
		time.Sleep(10*time.Minute - time.Second)
		stage(t, a, id, "waitingUser", url)
		time.Sleep(time.Second)
		stage(t, a, id, "timeout", "")
		assertReleased(t, f)
	})
	run("timeout during shared startup", func(t *testing.T, a *Tailscale, f *loginTransport) {
		a.statusClient = nil
		a.startDone = make(chan struct{})
		defer close(a.startDone)
		id := begin(t, a)
		stage(t, a, id, "waitingUrl", "")
		time.Sleep(10 * time.Minute)
		stage(t, a, id, "timeout", "")
	})
	run("reload drops watcher and result without stopping server", func(t *testing.T, a *Tailscale, f *loginTransport) {
		f.url = url
		id := begin(t, a)
		initial(t, f)
		stage(t, a, id, "waitingUser", url)
		a.CancelTailscaleLogin()
		synctest.Wait()
		assertReleased(t, f)
		if _, found := a.TailscaleOperation(id); found || a.closed || a.ctx.Err() != nil {
			t.Fatal("reload retained old operation or stopped outbound")
		}
	})
	run("close forgets operation", func(t *testing.T, a *Tailscale, f *loginTransport) {
		f.url = url
		id := begin(t, a)
		initial(t, f)
		stage(t, a, id, "waitingUser", url)
		if err := a.Close(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		assertReleased(t, f)
		if _, found := a.TailscaleOperation(id); found {
			t.Fatal("closed outbound returned old operation")
		}
		if _, err := a.BeginTailscaleLogin(); err == nil {
			t.Fatal("closed outbound accepted a new operation")
		}
	})
	run("invalid URLs never reach browser", func(t *testing.T, a *Tailscale, f *loginTransport) {
		id := begin(t, a)
		initial(t, f)
		for _, invalid := range []string{"http://auth.example/login", "javascript:alert(1)", "https:/path", "https://user:pw@auth.test/login"} {
			f.events <- ipn.Notify{BrowseToURL: &invalid}
			stage(t, a, id, "waitingUrl", "")
		}
	})
}
