//go:build with_gvisor && !no_tailscale

package outbound

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"tailscale.com/tsnet"
)

func TestTailscaleConcurrentDirectoryClaims(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future", "state")
	var nodes [2]*Tailscale
	var wg sync.WaitGroup
	var errs [2]error
	start := make(chan struct{})
	for i := range nodes {
		nodes[i] = &Tailscale{option: TailscaleOption{StateDir: path}, server: &tsnet.Server{}}
		wg.Go(func() { <-start; errs[i] = nodes[i].claimStateDirLocked(true) })
	}
	close(start)
	wg.Wait()
	if errs[1] == nil {
		nodes[0], nodes[1] = nodes[1], nodes[0]
		errs[0], errs[1] = errs[1], errs[0]
	}
	winner, other := nodes[0], nodes[1]
	defer winner.releaseStateDirLocked()
	defer other.releaseStateDirLocked()
	if errs[0] != nil || !errors.Is(errs[1], errTailscaleDirBusy) {
		t.Fatal(errs)
	}
	if err := other.claimStateDirLocked(false); !errors.Is(err, errTailscaleDirBusy) {
		t.Fatalf("traffic overtook active login: %v", err)
	}
	winner.releaseLoginClaimLocked()
	if err := other.claimStateDirLocked(false); err != nil {
		t.Fatalf("traffic blocked by idle owner: %v", err)
	}
	if err := other.claimStateDirLocked(true); !errors.Is(err, errTailscaleDirBusy) {
		t.Fatalf("login ignored previous server: %v", err)
	}
	winner.releaseStateDirLocked()
	if err := other.claimStateDirLocked(true); err != nil {
		t.Fatalf("login denied after old server exited: %v", err)
	}
}

func TestTailscaleUnresolvedParentDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "real"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	// Do not use filepath.Join here: cleaning the input would erase exactly
	// the unresolved parent traversal we need to exercise.
	path := root + filepath.FromSlash("/missing/../alias/state")
	node := &Tailscale{option: TailscaleOption{StateDir: path}, server: &tsnet.Server{}}
	defer node.releaseStateDirLocked()
	if err := node.claimStateDirLocked(true); !errors.Is(err, errTailscaleDirResolution) {
		t.Fatalf("ambiguous path acquired claim %q, error %v", node.dirLease.path, err)
	}
	if node.dirLease.token != nil || node.server.Dir != "" {
		t.Fatal("ambiguous path reserved or configured the server")
	}
}
