package route

import (
	"encoding/json"
	"testing"

	"github.com/metacubex/http/httptest"
	"github.com/metacubex/mihomo/tunnel"
)

// This covers the same controller surface in builds without tsnet.
func TestTailscaleControllerCompatibility(t *testing.T) {
	oldProxies, oldProviders := tunnel.Proxies(), tunnel.Providers()
	tunnel.UpdateProxies(nil, nil)
	t.Cleanup(func() { tunnel.UpdateProxies(oldProxies, oldProviders) })
	r := router(false, "", "", Cors{})
	for _, path := range []string{"/version", "/proxies", "/tailscale/status"} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 || !json.Valid(w.Body.Bytes()) {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		if path == "/tailscale/status" {
			var response struct{ Selection string }
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || response.Selection != "none" {
				t.Fatal(w.Body.String())
			}
		}
	}
}
