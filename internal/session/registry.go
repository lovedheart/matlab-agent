// Package session: disk registry of CLI-owned MATLAB sessions.
// State dir: $MATLAB_AGENT_HOME or ~/.matlab-agent
//
//	sessions.json            — [{id,pid,port,apiKey,certFile,dir,...}] (0600)
//	sessions/s<n>/           — cert.pem, connector.securePort, logs
package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/google/uuid"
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

// RemoveIfStopping deletes the row for id only while it is still a
// stopping tombstone (PID < 0), so the final delete of a pinned cleanup
// can never remove a row that was re-claimed under the same id in the
// meantime. A row that is already gone is success.
func (r *Registry) RemoveIfStopping(id int) error {
	return r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		for i := range ss {
			if ss[i].ID == id {
				if ss[i].PID >= 0 {
					return nil // re-claimed: not ours to delete
				}
				return r.save(append(ss[:i], ss[i+1:]...))
			}
		}
		return nil // already gone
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
		switch {
		case ss[i].PID == 0:
			ss[i].State = entities.StateStarting // provisional row of an in-flight start
		case ss[i].PID < 0:
			ss[i].State = entities.StateStopped // stopping tombstone
		case alive(ss[i].PID):
			ss[i].State = entities.StateRunning
		default:
			ss[i].State = entities.StateStopped
		}
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].ID < ss[j].ID })
	return ss, nil
}

// Claim atomically allocates the next id (holding the flock across
// compute+insert, unlike a separate allocate+Add which two concurrent
// `mat start` processes could win twice) and inserts a provisional row
// (PID 0) stamped with a fresh claim token. The row proves the id and dir
// belong to this in-flight start until PromoteIfMine replaces it or
// ReleaseIfMine retires it.
func (r *Registry) Claim(s entities.Session) (entities.Session, error) {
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
		s.ID = max + 1
		s.Dir = r.SessionDir(s.ID)
		s.ClaimToken = uuid.NewString()
		if s.StartedAt == "" {
			// A claim without a timestamp would sit in the "foreign
			// write" stale bucket immediately; every real claim is now.
			s.StartedAt = time.Now().UTC().Format(time.RFC3339)
		}
		return r.save(append(ss, s))
	})
	return s, err
}

// ClaimedUpdate applies fn to the row for id under the flock ONLY while
// the row still carries the caller's claim token. matched=false means the
// row was pruned and re-claimed by someone else in the meantime: the
// caller must abandon, not mutate or delete the new owner's row.
// keepToken=false marks promotion — the token is cleared, and from then
// on the row belongs to whoever stops the process, not to a token.
func (r *Registry) ClaimedUpdate(id int, token string, keepToken bool, fn func(*entities.Session)) (matched bool, err error) {
	err = r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		for i := range ss {
			if ss[i].ID == id {
				if ss[i].ClaimToken != token {
					return nil // no longer ours: leave it to its new owner
				}
				fn(&ss[i])
				if !keepToken {
					ss[i].ClaimToken = ""
				}
				matched = true
				return r.save(ss)
			}
		}
		return fmt.Errorf("session s%d not found", id)
	})
	return matched, err
}

// ReleaseIfMine deletes the row for id while it carries the caller's
// token. It reports ours=false when a different claim owns the row; a
// row that is already gone counts as ours (crash-pruned residue).
func (r *Registry) ReleaseIfMine(id int, token string) (ours bool, err error) {
	ours = false
	err = r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		for i := range ss {
			if ss[i].ID == id {
				if ss[i].ClaimToken != token {
					return nil // re-claimed: not ours to release
				}
				ours = true
				return r.save(append(ss[:i], ss[i+1:]...))
			}
		}
		ours = true // already gone (pruned after a crash): ours to clean up
		return nil
	})
	return ours, err
}

// DropIfStale deletes the row for id only when it is provably abandoned:
// no row (already gone), a token-less row (pre-claim legacy or foreign
// write), or a claim whose StartedAt is older than grace or unparseable.
// Rows re-claimed after a stale snapshot carry a fresh token+timestamp,
// so a start that began during a sweep is never unclaimed by it.
func (r *Registry) DropIfStale(id int, grace time.Duration) (dropped bool, err error) {
	err = r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		for i := range ss {
			if ss[i].ID == id {
				stale := ss[i].ClaimToken == ""
				if !stale {
					if t, terr := time.Parse(time.RFC3339, ss[i].StartedAt); terr == nil {
						stale = time.Since(t) > grace
					} else {
						stale = true
					}
				}
				if !stale {
					return nil // re-claimed while we swept: not ours
				}
				dropped = true
				return r.save(append(ss[:i], ss[i+1:]...))
			}
		}
		dropped = true // no row at all: a row-less orphan dir is purgeable
		return nil
	})
	return dropped, err
}

// MarkStopping pins the row for id as stopping (PID -1) and reports
// whether it could, but ONLY while the row still matches the caller's
// snapshot (pid+startedAt+claim token). A pinned row keeps its id out of
// Claim's max+1 and the sweep's hands for the whole dir purge, closing
// the free-id→re-claim-under-purge window; false means the row was
// re-claimed, already stopping, or gone — the caller must not purge.
func (r *Registry) MarkStopping(id int, want entities.Session) (bool, error) {
	matched := false
	err := r.withLock(func() error {
		ss, err := r.load()
		if err != nil {
			return err
		}
		for i := range ss {
			if ss[i].ID != id {
				continue
			}
			if ss[i].PID != want.PID || ss[i].StartedAt != want.StartedAt || ss[i].ClaimToken != want.ClaimToken {
				return nil // changed under us: not ours to purge
			}
			ss[i].PID = -1
			// Re-stamp freshness at pin time: an IN-FLIGHT tombstone must
			// not be staleness-selectable for prune (Doctor's PID<=0 branch
			// reads StartedAt); a crash-frozen pin then self-heals at most
			// orphanSweepGrace after the pin, not after the session start.
			ss[i].StartedAt = time.Now().UTC().Format(time.RFC3339)
			matched = true
			return r.save(ss)
		}
		return nil
	})
	return matched, err
}

// Promote finalizes the claimed provisional row for id with the real
// session data, clearing its claim token.
func (r *Registry) Promote(id int, token string, s entities.Session) (bool, error) {
	return r.ClaimedUpdate(id, token, false, func(cur *entities.Session) { *cur = s })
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
