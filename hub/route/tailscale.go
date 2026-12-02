package route

import (
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"time"

	"github.com/metacubex/chi"
	"github.com/metacubex/chi/render"
	"github.com/metacubex/http"
	C "github.com/metacubex/mihomo/constant"
	P "github.com/metacubex/mihomo/constant/provider"
	"github.com/metacubex/mihomo/tunnel"
)

func tailscaleRouter() http.Handler {
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			next.ServeHTTP(w, r)
		})
	})
	r.Get("/status", getTailscaleStatus)
	r.Post("/login", beginTailscaleLogin)
	r.Get("/login/{id}", getTailscaleLogin)
	return r
}

type tailscaleNode struct {
	C.TailscaleStatus
	Name             string  `json:"name"`
	StateDirConflict bool    `json:"stateDirConflict"`
	ConflictReason   *string `json:"conflictReason"`
}

func selectTailscale(proxies map[string]C.Proxy) (string, C.Proxy) {
	var selected C.Proxy
	for _, p := range proxies {
		if C.TailscaleControl(p.Adapter()) == nil {
			continue
		}
		if selected != nil {
			return "multiple", nil
		}
		selected = p
	}
	if selected == nil {
		return "none", nil
	}
	return "single", selected
}

// The implicit compatible provider can mirror the top-level object. Provider
// names are independent, so compare physical paths and instance identity.
func tailscaleConflict(selected C.TailscaleController, providers map[string]P.ProxyProvider) error {
	path, busy, err := selected.TailscaleStateDir()
	if err != nil {
		return err
	}
	if busy {
		return errors.New(C.TailscaleDirBusyMessage)
	}
	for _, provider := range providers {
		for _, p := range provider.Proxies() {
			other := C.TailscaleControl(p.Adapter())
			if other == nil || other == selected {
				continue
			}
			otherPath, _, err := other.TailscaleStateDir()
			runtime.KeepAlive(p)
			if err != nil {
				return err
			}
			if otherPath == path {
				return errors.New("Другой узел Tailscale использует этот каталог")
			}
		}
	}
	return nil
}

func getTailscaleStatus(w http.ResponseWriter, r *http.Request) {
	var selected C.Proxy
	var conflict error
	selection := "none"
	tunnel.WithProxyConfig(func(proxies map[string]C.Proxy, providers map[string]P.ProxyProvider) {
		selection, selected = selectTailscale(proxies)
		if selected != nil {
			conflict = tailscaleConflict(C.TailscaleControl(selected.Adapter()), providers)
		}
	})
	var node *tailscaleNode
	if selected != nil {
		// LocalAPI can take seconds. Keep the proxy alive without blocking a
		// reload for the duration of this passive read.
		status, _ := C.TailscaleControl(selected.Adapter()).TailscaleStatus(r.Context())
		node = &tailscaleNode{TailscaleStatus: status, Name: selected.Name()}
		if conflict != nil {
			node.StateDirConflict = true
			node.ConflictReason = new(conflict.Error())
		}
		runtime.KeepAlive(selected)
	}
	render.JSON(w, r, render.M{"selection": selection, "node": node, "observedAt": time.Now().UTC()})
}

func beginTailscaleLogin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name string `json:"name"`
	}
	decoder := json.NewDecoder(r.Body)
	if decoder.Decode(&body) != nil || body.Name == "" || decoder.Decode(new(any)) != io.EOF {
		render.Status(r, http.StatusBadRequest)
		render.JSON(w, r, ErrBadRequest)
		return
	}
	code := http.StatusNotFound
	var response any = ErrNotFound
	tunnel.WithProxyConfig(func(proxies map[string]C.Proxy, providers map[string]P.ProxyProvider) {
		p := proxies[body.Name]
		if p == nil || C.TailscaleControl(p.Adapter()) == nil {
			return
		}
		if selection, _ := selectTailscale(proxies); selection != "single" {
			code, response = http.StatusConflict, newError("Настроено несколько узлов Tailscale")
			return
		}
		ctl := C.TailscaleControl(p.Adapter())
		if err := tailscaleConflict(ctl, providers); err != nil {
			code, response = http.StatusConflict, newError(err.Error())
			return
		}
		op, err := ctl.BeginTailscaleLogin()
		runtime.KeepAlive(p)
		if err != nil {
			code, response = http.StatusConflict, newError(err.Error())
			return
		}
		code, response = http.StatusAccepted, op
	})
	render.Status(r, code)
	render.JSON(w, r, response)
}

func getTailscaleLogin(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var operation C.TailscaleOperation
	var found bool
	tunnel.WithProxyConfig(func(proxies map[string]C.Proxy, _ map[string]P.ProxyProvider) {
		for _, p := range proxies {
			if ctl := C.TailscaleControl(p.Adapter()); ctl != nil {
				operation, found = ctl.TailscaleOperation(id)
				runtime.KeepAlive(p)
				if found {
					return
				}
			}
		}
	})
	if !found {
		render.Status(r, http.StatusNotFound)
		render.JSON(w, r, ErrNotFound)
		return
	}
	render.JSON(w, r, operation)
}
