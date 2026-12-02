//go:build with_gvisor && !no_tailscale

package outbound

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	C "github.com/metacubex/mihomo/constant"
)

var errTailscaleDirBusy = errors.New(C.TailscaleDirBusyMessage)
var errTailscaleDirResolution = errors.New("Не удалось определить каталог состояния Tailscale")

// The registry owns only small unique tokens. It must never keep a proxy (or
// its finalizer) reachable after the last connection has released it.
var tailscaleDirs = struct {
	sync.Mutex
	owners map[string]map[*byte]bool // token -> observing an explicit login
}{owners: make(map[string]map[*byte]bool)}

type stateDirLease struct {
	path  string
	token *byte
}

// tsnet creates missing directories on first use. Resolve the existing
// prefix, then attach the missing suffix. Broken links and other lookup
// errors must not be mistaken for distinct directories.
func physicalTailscaleDir(path string) (string, error) {
	var missing []string
	for path != "" {
		real, err := filepath.EvalSymlinks(path)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				real = filepath.Join(real, missing[i])
			}
			return real, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			break
		}
		if _, err = os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		parent, leaf := filepath.Split(path)
		// A missing component followed by ".." can lead back through a
		// different symlink. Joining that suffix would only clean it lexically.
		if leaf == ".." {
			break
		}
		if leaf == "" {
			// Strip a trailing separator without cleaning symlink/.. pairs.
			// An unresolved volume root cannot have a usable existing ancestor.
			if len(path) <= len(filepath.VolumeName(path))+1 {
				break
			}
			path = path[:len(path)-1]
		} else {
			missing = append(missing, leaf)
			path = parent
		}
	}
	return "", errTailscaleDirResolution
}

func (t *Tailscale) stateDirLocked() (string, error) {
	if t.dirLease.token != nil {
		return t.dirLease.path, nil
	}
	return physicalTailscaleDir(t.option.StateDir)
}

func (t *Tailscale) TailscaleStateDir() (string, bool, error) {
	t.lifecycleMu.Lock()
	defer t.lifecycleMu.Unlock()
	path, err := t.stateDirLocked()
	if err != nil {
		return "", false, err
	}
	tailscaleDirs.Lock()
	defer tailscaleDirs.Unlock()
	for owner := range tailscaleDirs.owners[path] {
		if owner != t.dirLease.token {
			return path, true, nil
		}
	}
	return path, false, nil
}

// Normal traffic may start a new generation while an old instance is still
// serving connections. Only an active explicit login needs exclusive access.
// Reload drops the observation flag, but the old token continues to veto a
// new explicit login until tsnet has actually closed.
func (t *Tailscale) claimStateDirLocked(interactive bool) error {
	path, err := t.stateDirLocked()
	if err != nil {
		return err
	}
	tailscaleDirs.Lock()
	defer tailscaleDirs.Unlock()
	owners := tailscaleDirs.owners[path]
	for owner, observing := range owners {
		if owner != t.dirLease.token && (interactive || observing) {
			return errTailscaleDirBusy
		}
	}
	if owners == nil {
		owners = make(map[*byte]bool)
		tailscaleDirs.owners[path] = owners
	}
	if t.dirLease.token == nil {
		t.dirLease = stateDirLease{path: path, token: new(byte)}
		// Pin the actual path if the configured alias is later retargeted.
		t.server.Dir = path
	}
	owners[t.dirLease.token] = interactive
	return nil
}

func (t *Tailscale) releaseLoginClaimLocked() {
	if t.dirLease.token == nil {
		return
	}
	tailscaleDirs.Lock()
	tailscaleDirs.owners[t.dirLease.path][t.dirLease.token] = false
	tailscaleDirs.Unlock()
}

func (t *Tailscale) releaseStateDirLocked() {
	if t.dirLease.token == nil {
		return
	}
	tailscaleDirs.Lock()
	owners := tailscaleDirs.owners[t.dirLease.path]
	delete(owners, t.dirLease.token)
	if len(owners) == 0 {
		delete(tailscaleDirs.owners, t.dirLease.path)
	}
	tailscaleDirs.Unlock()
	t.dirLease = stateDirLease{}
}
