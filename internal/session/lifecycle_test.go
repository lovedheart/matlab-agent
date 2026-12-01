package session

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

func TestClaimOwnershipTokens(t *testing.T) {
	r := tempRegistry(t)
	p, err := r.Claim(entities.Session{StartedAt: time.Now().UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	if p.ClaimToken == "" {
		t.Fatal("claim carried no token")
	}
	// A wrong token must mutate nothing and delete nothing.
	if ok, err := r.ClaimedUpdate(p.ID, "nope", true, func(s *entities.Session) { s.PID = 9 }); err != nil || ok {
		t.Fatalf("wrong-token update: ok=%v err=%v", ok, err)
	}
	if ok, _ := r.ReleaseIfMine(p.ID, "nope"); ok {
		t.Fatal("wrong token released the row")
	}
	// The right token updates while keeping the claim...
	if ok, err := r.ClaimedUpdate(p.ID, p.ClaimToken, true, func(s *entities.Session) { s.PID = 5 }); err != nil || !ok {
		t.Fatalf("own update: ok=%v err=%v", ok, err)
	}
	// ...and promotion finalizes the row and clears the token.
	if ok, err := r.Promote(p.ID, p.ClaimToken, entities.Session{ID: p.ID, PID: 5, Port: "1"}); err != nil || !ok {
		t.Fatalf("promote: ok=%v err=%v", ok, err)
	}
	if ok, _ := r.ReleaseIfMine(p.ID, p.ClaimToken); ok {
		t.Fatal("promoted row is releasable by the old claim token")
	}
	// DropIfStale: fresh claims stay, stale claims go, absent rows are
	// purgeable (row-less orphan dirs).
	fresh, err := r.Claim(entities.Session{})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := r.DropIfStale(fresh.ID, time.Hour); err != nil || d {
		t.Fatalf("fresh claim dropped: %v %v", d, err)
	}
	stale, err := r.Claim(entities.Session{StartedAt: time.Now().UTC().Add(-3 * time.Hour).Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := r.DropIfStale(stale.ID, time.Hour); err != nil || !d {
		t.Fatalf("stale claim kept: %v %v", d, err)
	}
	if d, err := r.DropIfStale(999, time.Hour); err != nil || !d {
		t.Fatalf("row-less id not droppable: %v %v", d, err)
	}
}

func TestClaimTokensUnique(t *testing.T) {
	r := tempRegistry(t)
	a, err := r.Claim(entities.Session{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Claim(entities.Session{})
	if err != nil {
		t.Fatal(err)
	}
	if a.ClaimToken == "" || a.ClaimToken == b.ClaimToken {
		t.Fatalf("tokens not unique: %q %q", a.ClaimToken, b.ClaimToken)
	}
}

func TestDoctorProvisionalFreshness(t *testing.T) {
	t.Setenv("MATLAB_AGENT_HOME", t.TempDir())
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := m.reg.Claim(entities.Session{})
	if err != nil {
		t.Fatal(err)
	}
	pruned, matlabs, err := m.Doctor()
	if err != nil || len(pruned) != 0 || len(matlabs) != 0 {
		t.Fatalf("fresh provisional: pruned=%v live=%v err=%v", pruned, matlabs, err)
	}
	if err := m.reg.Update(fresh.ID, func(s *entities.Session) {
		s.StartedAt = time.Now().UTC().Add(-3 * time.Hour).Format(time.RFC3339)
	}); err != nil {
		t.Fatal(err)
	}
	pruned, _, err = m.Doctor()
	if err != nil || len(pruned) != 1 || pruned[0] != fresh.ID {
		t.Fatalf("stale provisional: pruned=%v err=%v", pruned, err)
	}
	if err := m.Prune(); err != nil {
		t.Fatal(err)
	}
	if ss, _ := m.reg.All(); len(ss) != 0 {
		t.Fatalf("prune left rows: %+v", ss)
	}
}

func TestPruneSweepStrictNames(t *testing.T) {
	t.Setenv("MATLAB_AGENT_HOME", t.TempDir())
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-3 * time.Hour)
	for _, name := range []string{"7", "s07", "s", "scratch", "s42"} {
		d := filepath.Join(m.reg.SessionsDir(), name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Prune(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"7", "s07", "s", "scratch"} {
		if _, err := os.Stat(filepath.Join(m.reg.SessionsDir(), name)); err != nil {
			t.Fatalf("foreign dir %s was swept", name)
		}
	}
	if _, err := os.Stat(filepath.Join(m.reg.SessionsDir(), "s42")); !os.IsNotExist(err) {
		t.Fatal("stale orphan s42 survived the sweep")
	}
}

func TestMarkStoppingGuards(t *testing.T) {
	r := tempRegistry(t)
	p, err := r.Claim(entities.Session{})
	if err != nil {
		t.Fatal(err)
	}
	bad := p
	bad.PID = 999 // snapshot differs from the row
	if ok, err := r.MarkStopping(p.ID, bad); err != nil || ok {
		t.Fatalf("MarkStopping on mismatched snapshot: ok=%v err=%v", ok, err)
	}
	if ok, err := r.MarkStopping(p.ID, p); err != nil || !ok {
		t.Fatalf("MarkStopping on matching snapshot: ok=%v err=%v", ok, err)
	}
	ss, _ := r.All()
	if ss[0].PID != -1 || ss[0].State != entities.StateStopped {
		t.Fatalf("pinned row: %+v", ss[0])
	}
	// Pin re-stamps StartedAt: an in-flight tombstone is never
	// staleness-selectable for prune (F15-A).
	if since, perr := time.Parse(time.RFC3339, ss[0].StartedAt); perr != nil || time.Since(since) > time.Minute {
		t.Fatalf("pin did not re-stamp StartedAt: %q", ss[0].StartedAt)
	}
	// A second actor's snapshot (pre-pin PID) must not match the tombstone.
	if ok, _ := r.MarkStopping(p.ID, p); ok {
		t.Fatal("second pin of the same row matched")
	}
	// RemoveIfStopping refuses a re-claimed row and accepts the tombstone.
	if err := r.RemoveIfStopping(p.ID); err != nil {
		t.Fatal(err)
	}
	if ss, _ := r.All(); len(ss) != 0 {
		t.Fatalf("tombstone survived RemoveIfStopping: %+v", ss)
	}
	reclaimed, err := r.Claim(entities.Session{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveIfStopping(reclaimed.ID); err != nil {
		t.Fatal(err)
	}
	if ss, _ := r.All(); len(ss) != 1 || ss[0].PID != 0 {
		t.Fatalf("RemoveIfStopping ate a re-claimed row: %+v", ss)
	}
}

// TestPruneRespectsReclaim replays round-14 F14-3: a dead-row verdict is
// stale the moment the id is re-claimed and promoted; the pinned purge
// must refuse it and leave the live session's dir alone.
func TestPruneRespectsReclaim(t *testing.T) {
	t.Setenv("MATLAB_AGENT_HOME", t.TempDir())
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	victim, err := m.reg.Claim(entities.Session{StartedAt: "2020-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.reg.SessionDir(victim.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	verdict, _, err := m.doctorRows() // victim row is stale-provisional
	if err != nil || len(verdict) != 1 {
		t.Fatalf("verdict: %v err=%v", verdict, err)
	}
	// Reclaim + promote the same id before the purge runs.
	if _, err := m.reg.ReleaseIfMine(victim.ID, victim.ClaimToken); err != nil {
		t.Fatal(err)
	}
	fresh, err := m.reg.Claim(entities.Session{})
	if err != nil || fresh.ID != victim.ID {
		t.Fatalf("reclaim: %+v err=%v", fresh, err)
	}
	fresh.PID = os.Getpid() // "live" promoted session on the recycled id
	if ok, err := m.reg.Promote(fresh.ID, fresh.ClaimToken, fresh); err != nil || !ok {
		t.Fatalf("promote: ok=%v err=%v", ok, err)
	}
	if err := m.pruneDead(verdict); err != nil {
		t.Fatal(err)
	}
	rows, _ := m.reg.All()
	if len(rows) != 1 || rows[0].PID != os.Getpid() {
		t.Fatalf("prune ate the re-claimed row: %+v", rows)
	}
	if _, err := os.Stat(m.reg.SessionDir(fresh.ID)); err != nil {
		t.Fatalf("prune purged the re-claimed dir: %v", err)
	}
}

// TestStopIgnoresForeignRowDir replays F14-2: a hand-written row may
// name any purge path; only the canonical sessions/s<id> dir gets wiped.
func TestStopIgnoresForeignRowDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MATLAB_AGENT_HOME", home)
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(home, "victim")
	if err := os.MkdirAll(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	row := entities.Session{ID: 1, PID: 4194304, Dir: victim,
		StartedAt: time.Now().UTC().Format(time.RFC3339)}
	if err := m.reg.Add(row); err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatal("foreign row.Dir was purged")
	}
	if rows, _ := m.reg.All(); len(rows) != 0 {
		t.Fatalf("row survived stop: %+v", rows)
	}
}

// TestPinnedTombstoneNotPruneSelectable replays round-15 F15-A: a dead
// old session pinned mid-stop must vanish from the prune verdict (pin
// re-stamps StartedAt), while a crash-frozen pin still ages out.
func TestPinnedTombstoneNotPruneSelectable(t *testing.T) {
	t.Setenv("MATLAB_AGENT_HOME", t.TempDir())
	m, err := NewManager()
	if err != nil {
		t.Fatal(err)
	}
	row, err := m.reg.Claim(entities.Session{StartedAt: "2020-01-01T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.reg.SessionDir(row.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if ok, err := m.reg.MarkStopping(row.ID, row); err != nil || !ok {
		t.Fatalf("pin: ok=%v err=%v", ok, err)
	}
	verdict, _, err := m.doctorRows()
	if err != nil || len(verdict) != 0 {
		t.Fatalf("in-flight tombstone prune-selectable: %v err=%v", verdict, err)
	}
	// Simulate a crash-frozen pin: age the tombstone past grace.
	if err := m.reg.Update(row.ID, func(s *entities.Session) {
		s.StartedAt = time.Now().UTC().Add(-3 * time.Hour).Format(time.RFC3339)
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Prune(); err != nil {
		t.Fatal(err)
	}
	if rows, _ := m.reg.All(); len(rows) != 0 {
		t.Fatalf("frozen tombstone survived prune: %+v", rows)
	}
	if _, err := os.Stat(m.reg.SessionDir(row.ID)); !os.IsNotExist(err) {
		t.Fatal("frozen tombstone dir survived prune")
	}
}
