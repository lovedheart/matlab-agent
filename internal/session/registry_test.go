package session

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

func tempRegistry(t *testing.T) *Registry {
	t.Helper()
	t.Setenv("MATLAB_AGENT_HOME", t.TempDir())
	r, err := OpenRegistry()
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRegistryAddRemoveList(t *testing.T) {
	r := tempRegistry(t)
	if err := r.Add(entities.Session{ID: 1, PID: os.Getpid(), Port: "1"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Add(entities.Session{ID: 2, PID: 1 << 30, Port: "2"}); err != nil {
		t.Fatal(err)
	}
	ss, err := r.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 2 || ss[0].State != entities.StateRunning || ss[1].State != entities.StateStopped {
		t.Fatalf("unexpected: %+v", ss)
	}
	p3, err := r.Claim(entities.Session{}) // provisional s3
	if err != nil {
		t.Fatal(err)
	}
	if p3.ID != 3 || p3.Dir != r.SessionDir(3) || p3.ClaimToken == "" {
		t.Fatalf("Claim = %+v", p3)
	}
	if ss, _ := r.All(); len(ss) != 3 || ss[2].ID != 3 || ss[2].PID != 0 || ss[2].State != entities.StateStarting {
		t.Fatalf("provisional row: %+v", ss)
	}
	if err := r.Remove(3); err != nil {
		t.Fatal(err)
	}
	if err := r.Remove(1); err != nil {
		t.Fatal(err)
	}
	ss, _ = r.All()
	if len(ss) != 1 || ss[0].ID != 2 {
		t.Fatalf("after remove: %+v", ss)
	}
	fi, _ := os.Stat(filepath.Join(r.root, "sessions.json"))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("registry perms = %v", fi.Mode())
	}
}

func TestRegistryConcurrentAdd(t *testing.T) {
	r := tempRegistry(t)
	var wg sync.WaitGroup
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if err := r.Add(entities.Session{ID: id, PID: os.Getpid()}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	ss, err := r.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(ss) != 20 {
		t.Fatalf("lost writes: %d", len(ss))
	}
}

func TestRegistryCorrupt(t *testing.T) {
	r := tempRegistry(t)
	if err := os.WriteFile(r.Path(), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.All(); err == nil {
		t.Fatal("expected corrupt error")
	}
}

func TestClaimConcurrentDistinctIDs(t *testing.T) {
	// Round-12 F3: allocation+insert must be one flock'd step or two
	// starts share an id (duplicate rows, and cross-purged dirs).
	_ = tempRegistry(t) // point MATLAB_AGENT_HOME at a temp dir
	const n = 8
	var wg sync.WaitGroup
	ids := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Distinct Registry values exercise distinct lock fds.
			rr, err := OpenRegistry()
			if err != nil {
				t.Error(err)
				return
			}
			claimed, err := rr.Claim(entities.Session{})
			if err != nil {
				t.Error(err)
				return
			}
			ids <- claimed.ID
		}()
	}
	wg.Wait()
	close(ids)
	seen := map[int]bool{}
	for id := range ids {
		if seen[id] {
			t.Fatalf("duplicate id %d claimed concurrently", id)
		}
		seen[id] = true
	}
	if len(seen) != n {
		t.Fatalf("claimed %d of %d", len(seen), n)
	}
}
