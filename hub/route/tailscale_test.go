//go:build with_gvisor && !no_tailscale

package route

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/metacubex/http/httptest"
	"github.com/metacubex/mihomo/adapter"
	"github.com/metacubex/mihomo/adapter/outbound"
	C "github.com/metacubex/mihomo/constant"
	P "github.com/metacubex/mihomo/constant/provider"
	"github.com/metacubex/mihomo/tunnel"
)

// Only Proxies is usable. Calling Initial, Update or Touch would panic.
type loadedProxies struct {
	P.ProxyProvider
	items []C.Proxy
}

func (p loadedProxies) Proxies() []C.Proxy { return p.items }

func TestTailscaleRoutes(t *testing.T) {
	// Never inherit credentials for a real account in this isolated server.
	for _, v := range []string{"TS_AUTHKEY", "TS_AUTH_KEY", "TS_CLIENT_SECRET", "TS_CLIENT_ID", "TS_ID_TOKEN", "TS_AUDIENCE"} {
		t.Setenv(v, "")
	}
	root := t.TempDir()
	oldHome := C.Path.HomeDir()
	C.SetHomeDir(root)
	t.Cleanup(func() { C.SetHomeDir(oldHome) })
	oldProxies, oldProviders := tunnel.Proxies(), tunnel.Providers()
	t.Cleanup(func() { tunnel.UpdateProxies(oldProxies, oldProviders) })
	handler := router(false, "", "", Cors{})
	call := func(method, path, body string, want int) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body.String(), want)
		}
		if strings.HasPrefix(path, "/tailscale/login") && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("operation response is cacheable")
		}
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	parse := func(name, dir string) C.Proxy {
		t.Helper()
		p, err := adapter.ParseProxy(map[string]any{"type": "tailscale", "name": name, "state-dir": dir, "control-url": "http://127.0.0.1:1"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = p.Close() })
		return p
	}
	set := func(top []C.Proxy, loaded ...C.Proxy) {
		m := map[string]C.Proxy{}
		for _, p := range top {
			m[p.Name()] = p
		}
		tunnel.UpdateProxies(m, map[string]P.ProxyProvider{"test": loadedProxies{items: loaded}})
	}
	const get = "/tailscale/status"
	const post = "/tailscale/login"
	const begin = `{"name":"corp"}`
	one := parse("corp", "missing/nested")
	set(nil, one)
	r := call("GET", get, "", 200)
	if r["selection"] != "none" || r["node"] != nil {
		t.Fatal(r)
	}
	if _, err := time.Parse(time.RFC3339Nano, r["observedAt"].(string)); err != nil || !strings.HasSuffix(r["observedAt"].(string), "Z") {
		t.Fatal(r)
	}
	call("POST", post, begin, 404)
	call("GET", post+"/unknown", "", 404)
	for _, body := range []string{"{", "null", "{}", begin + "{}"} {
		call("POST", post, body, 400)
	}

	set([]C.Proxy{one}, one, parse("corp", "different"))
	r = call("GET", get, "", 200)
	n := r["node"].(map[string]any)
	if r["selection"] != "single" || n["name"] != "corp" || n["state"] != "idle" || n["stateDirConflict"] != false {
		t.Fatal(r)
	}
	for _, key := range []string{"loginName", "keyExpiry", "expired", "tailnet", "activeOperationId", "conflictReason"} {
		if v, ok := n[key]; !ok || v != nil {
			t.Fatalf("want null %s, got %v", key, n)
		}
	}
	if tags, ok := n["tags"].([]any); !ok || len(tags) != 0 {
		t.Fatal(n)
	}
	if _, err := os.Stat(filepath.Join(root, "missing")); !os.IsNotExist(err) {
		t.Fatal("status started cold outbound")
	}
	second := parse("other", "elsewhere")
	set([]C.Proxy{one, second})
	r = call("GET", get, "", 200)
	if r["selection"] != "multiple" || r["node"] != nil {
		t.Fatal(r)
	}
	call("POST", post, begin, 409)
	call("POST", post, `{"name":"unknown"}`, 404)

	if err := os.Symlink(root, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"missing/nested", "alias/missing/nested"} {
		set([]C.Proxy{one}, parse("corp", dir))
		n = call("GET", get, "", 200)["node"].(map[string]any)
		if n["stateDirConflict"] != true || n["conflictReason"] == nil {
			t.Fatal(n)
		}
		call("POST", post, begin, 409)
	}
	ambiguous := parse("corp", root+filepath.FromSlash("/missing/../alias/state"))
	set([]C.Proxy{ambiguous})
	if got := call("POST", post, begin, 409); got["message"] != "Не удалось определить каталог состояния Tailscale" {
		t.Fatal(got)
	}
	if got := call("GET", get, "", 200)["node"].(map[string]any); got["state"] != "idle" || got["stateDirConflict"] != true {
		t.Fatal(got)
	}
	if err := os.Symlink("cycle", filepath.Join(root, "cycle")); err != nil {
		t.Fatal(err)
	}
	set([]C.Proxy{one}, parse("provider", "cycle/child"))
	call("POST", post, begin, 409)
	if _, err := os.Stat(filepath.Join(root, "missing")); !os.IsNotExist(err) {
		t.Fatal("conflict started cold outbound")
	}

	// Model an established stream with the same connection and lifetime
	// reference that autoCloseProxyAdapter adds to successful traffic dials.
	set([]C.Proxy{one})
	stream, peer := net.Pipe()
	conn := outbound.NewConn(stream, one)
	conn.(outbound.AddRef).AddRef(one.Adapter())
	defer peer.Close()
	defer conn.Close()
	// A traffic attempt starts the node before the panel registers any login.
	// The cancelled dial exits after local startup, without sending a packet.
	dialCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if c, err := one.DialContext(dialCtx, &C.Metadata{}); err == nil {
		c.Close()
		t.Fatal("cancelled dial succeeded")
	}
	trafficCheck := parse("corp", "alias/missing/nested")
	set([]C.Proxy{trafficCheck})
	if blocked := call("POST", post, begin, 409); blocked["message"] != C.TailscaleDirBusyMessage {
		t.Fatal(blocked)
	}
	set([]C.Proxy{one})
	op := call("POST", post, begin, 202)
	id := op["id"].(string)
	if id == "" || op["phase"] != "waitingUrl" || op["url"] != nil {
		t.Fatal(op)
	}
	if got := call("GET", post+"/"+id, "", 200); got["id"] != id {
		t.Fatal(got)
	}
	// Wait until startup actually owns a live server, not merely a pending reservation.
	readyBy := time.Now().Add(10 * time.Second)
	for {
		status, err := C.TailscaleControl(one.Adapter()).TailscaleStatus(t.Context())
		if err != nil {
			t.Fatalf("isolated tsnet startup: %v", err)
		}
		if status.State != "starting" && status.State != "idle" {
			break
		}
		if time.Now().After(readyBy) {
			t.Fatalf("isolated tsnet startup timed out: %v", status.State)
		}
		time.Sleep(time.Millisecond)
	}
	replacement := parse("corp", "alias/missing/nested")
	set([]C.Proxy{replacement})
	if _, found := C.TailscaleControl(one.Adapter()).TailscaleOperation(id); found {
		t.Fatal("reload left the previous watcher registered")
	}
	call("GET", post+"/"+id, "", 404)
	blocked := call("POST", post, begin, 409)
	if blocked["message"] != "Предыдущее подключение ещё использует этот каталог" {
		t.Fatal(blocked)
	}
	if got := call("GET", get, "", 200)["node"].(map[string]any); got["stateDirConflict"] != true || got["state"] != "idle" {
		t.Fatal(got)
	}
	// New traffic keeps its normal startup behavior while an old stream is
	// still alive. It must not grant interactive login to the new server.
	if c, err := replacement.DialContext(dialCtx, &C.Metadata{}); err == nil {
		c.Close()
		t.Fatal("cancelled replacement dial succeeded")
	}
	nextState, err := C.TailscaleControl(replacement.Adapter()).TailscaleStatus(t.Context())
	if err != nil || nextState.State == "idle" {
		t.Fatalf("traffic did not start replacement: state=%s error=%v", nextState.State, err)
	}
	call("POST", post, begin, 409)
	// Reload and cancelling the operation must leave this stream open.
	go peer.Write([]byte{42})
	b := make([]byte, 1)
	if err := conn.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(b); err != nil || b[0] != 42 {
		t.Fatalf("retained stream: %v %v", b, err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := one.Close(); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(conn)
	next := call("POST", post, begin, 202)
	if next["id"] == id {
		t.Fatal("new generation reused old id")
	}

	// A regular file makes tsnet.Start fail before there is a running server.
	if err := os.WriteFile(filepath.Join(root, "broken"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	broken := parse("corp", "broken")
	set([]C.Proxy{broken})
	failed := call("POST", post, begin, 202)["id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for call("GET", post+"/"+failed, "", 200)["phase"] != "failed" {
		if time.Now().After(deadline) {
			t.Fatal("startup failure did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	set([]C.Proxy{parse("corp", "broken")})
	call("POST", post, begin, 202)

	protected := router(false, "controller-secret", "", Cors{})
	w := httptest.NewRecorder()
	protected.ServeHTTP(w, httptest.NewRequest("GET", get, nil))
	if w.Code != 401 {
		t.Fatalf("unguarded status: %d", w.Code)
	}
}
