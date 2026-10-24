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
	if id, _ := r.NextID(); id != 3 {
		t.Fatalf("NextID = %d", id)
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
