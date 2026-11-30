package session

import (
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
