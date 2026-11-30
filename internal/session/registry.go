// Package session: disk registry of CLI-owned MATLAB sessions.
// State dir: $MATLAB_AGENT_HOME or ~/.matlab-agent
//   sessions.json            — [{id,pid,port,apiKey,certFile,dir,...}] (0600)
//   sessions/s<n>/           — cert.pem, connector.securePort, logs
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

type Registry struct {
	root string
}

func Root() string {
	if r := os.Getenv("MATLAB_AGENT_HOME"); r != "" {
		return r
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = os.TempDir()
	}
	return filepath.Join(home, ".matlab-agent")
}

func OpenRegistry() (*Registry, error) {
	r := &Registry{root: Root()}
	if err := os.MkdirAll(filepath.Join(r.root, "sessions"), 0o700); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *Registry) Path() string { return filepath.Join(r.root, "sessions.json") }
func (r *Registry) SessionsDir() string {
	return filepath.Join(r.root, "sessions")
}
func (r *Registry) SessionDir(id int) string {
	return filepath.Join(r.SessionsDir(), fmt.Sprintf("s%d", id))
}

// withLock guards sessions.json with an flock sidecar.
func (r *Registry) withLock(fn func() error) error {
	f, err := os.OpenFile(r.Path()+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn()
}

func (r *Registry) load() ([]entities.Session, error) {
	data, err := os.ReadFile(r.Path())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ss []entities.Session
	if err := json.Unmarshal(data, &ss); err != nil {
		return nil, fmt.Errorf("corrupt registry %s: %w", r.Path(), err)
	}
	return ss, nil
}

func (r *Registry) save(ss []entities.Session) error {
	data, err := json.MarshalIndent(ss, "", "  ")
	if err != nil {
		return err
	}
	tmp := r.Path() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.Path())
}

func (r *Registry) Add(s entities.Session) error {
	return r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		ss = append(ss, s)
		return r.save(ss)
	})
}

func (r *Registry) Remove(id int) error {
	return r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		out := ss[:0]
		for _, s := range ss {
			if s.ID != id {
				out = append(out, s)
			}
		}
		return r.save(out)
	})
}

// Update mutates the session with the given id in place.
func (r *Registry) Update(id int, fn func(*entities.Session)) error {
	return r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		for i := range ss {
			if ss[i].ID == id {
				fn(&ss[i])
				return r.save(ss)
			}
		}
		return fmt.Errorf("session s%d not found", id)
	})
}

// All returns sessions sorted by id with State computed (PID liveness only;
// the Manager adds Ping refinement).
func (r *Registry) All() ([]entities.Session, error) {
	ss, err := r.load()
	if err != nil {
		return nil, err
	}
	for i := range ss {
		ss[i].State = entities.StateStopped
		if alive(ss[i].PID) {
			ss[i].State = entities.StateRunning
		}
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].ID < ss[j].ID })
	return ss, nil
}

// Claim atomically allocates the next id (holding the flock across
// compute+insert, unlike a separate NextID+Add which two concurrent
// `mat start` processes can both win) and inserts a provisional row with
// PID 0. The row proves the id/dir belongs to an in-flight start until the
// real row replaces it via Promote, or Start's cleanup deletes it.
func (r *Registry) Claim(s entities.Session) (int, error) {
	var id int
	err := r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		max := 0
		for _, x := range ss {
			if x.ID > max {
				max = x.ID
			}
		}
		id = max + 1
		s.ID = id
		s.Dir = r.SessionDir(s.ID)
		return r.save(append(ss, s))
	})
	return id, err
}

// Promote fills in the claimed provisional row for id.
func (r *Registry) Promote(id int, fn func(*entities.Session)) error {
	return r.Update(id, fn)
}

func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// Signal 0: existence check; EPERM still means alive.
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}
