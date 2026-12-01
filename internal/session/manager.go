// Session manager: launches detached MATLABs (protocol-compatible with
// matlab-mcp-server's local session) and reconnects via the registry.
//
// PROVENANCE: startupCode / env vars / polling mirror matlab-mcp-server
// v0.15.0 (d1ae560):
//
//	localmatlabsession.go        startupCode, env wiring
//	processdetails.go            MW_* env vars, StartupFlag
//	directory/directory.go       securePort polling + mcp_startup_error.txt
package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/lovedheart/matlab-agent/internal/connector"
	"github.com/lovedheart/matlab-agent/internal/entities"
	"github.com/lovedheart/matlab-agent/internal/matlab"
)

// startupCode mirrors upstream but loads assets vendored into the session dir.
const startupCode = "sessionPath = getenv('MW_MCP_SESSION_DIR');addpath(fullfile(sessionPath,'assets'));matlab_mcp.initializeMCP(); clear sessionPath;"

const (
	pollInterval  = 500 * time.Millisecond
	startupBuffer = 90 * time.Second

	// orphanSweepGrace (well above entities.MaxStartTimeoutSecs, the
	// bounded start budget) is how long doctor --prune leaves a row-less
	// or provisional s<n>/ dir alone, so a session mid-boot is never
	// purged by a concurrent maintenance run.
	orphanSweepGrace = 2 * time.Hour
)

type Manager struct {
	reg *Registry
	// PreStopCleanup runs inside Stop after the process is confirmed
	// gone but BEFORE the registry row is removed — while the id is still
	// owned and cannot be recycled under the cleanup. tools wires the
	// desktop-title strip here.
	PreStopCleanup func(ctx context.Context, id int, dir string)
}

func NewManager() (*Manager, error) {
	reg, err := OpenRegistry()
	if err != nil {
		return nil, err
	}
	return &Manager{reg: reg}, nil
}

// ---- lifecycle ----

func (m *Manager) Start(ctx context.Context, req entities.StartSessionRequest) (sess entities.Session, err error) {
	root := req.MATLABRoot
	if root == "" {
		envs, err := matlab.Discover()
		if err != nil || len(envs) == 0 {
			return entities.Session{}, fmt.Errorf("no MATLAB installation found; pass --matlab-root")
		}
		root = envs[0].MATLABRoot
	}
	exe := filepath.Join(root, "bin", matlab.ExecutableName())
	if _, err := os.Stat(exe); err != nil {
		return entities.Session{}, fmt.Errorf("MATLAB executable not found under %s", root)
	}

	// Validate the start budget BEFORE claiming or launching: a rejected
	// request must leave no row, no dir, and no started MATLAB behind.
	timeout := req.TimeoutSecs
	if timeout <= 0 {
		timeout = int(startupBuffer / time.Second)
	}
	if timeout > entities.MaxStartTimeoutSecs {
		return entities.Session{}, fmt.Errorf("%w: timeout %ds exceeds the %ds maximum", entities.ErrUsage, timeout, entities.MaxStartTimeoutSecs)
	}

	// Claim the id atomically (compute+insert under one flock) with a
	// fresh claim token: the row (PID 0) proves this start owns id+dir,
	// so doctor --prune never wipes a booting session's files and no
	// other process can mutate or delete the row while we hold the
	// token.
	prov := entities.Session{
		StartedAt:   time.Now().UTC().Format(time.RFC3339),
		MATLABRoot:  root,
		ShowDesktop: req.ShowDesktop,
	}
	prov, err = m.reg.Claim(prov)
	if err != nil {
		return entities.Session{}, fmt.Errorf("claim session id: %w", err)
	}
	id, dir, token := prov.ID, prov.Dir, prov.ClaimToken
	// On any failure the claim is ours to release — but only while it
	// still is ours; a row re-claimed by another start (and with it the
	// dir) must survive this path untouched.
	defer func() {
		if err != nil {
			if ours, rerr := m.reg.ReleaseIfMine(id, token); rerr == nil && ours {
				_ = os.RemoveAll(dir)
			}
		}
	}()
	// The id may be recycled from an older session; purge leftover state
	// (connector.securePort, mcp_startup_error.txt, certs, watcher pidfile)
	// so waitForConnector can never observe the PREVIOUS session's files.
	if err := os.RemoveAll(dir); err != nil {
		return entities.Session{}, fmt.Errorf("clear stale session dir %s: %w", dir, err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "assets"), 0o700); err != nil {
		return entities.Session{}, err
	}
	if err := writeAssets(filepath.Join(dir, "assets")); err != nil {
		return dir0(), fmt.Errorf("failed to stage MATLAB assets: %w", err)
	}

	certFile := filepath.Join(dir, "cert.pem")
	keyFile := filepath.Join(dir, "cert.key")
	if err := generateSelfSignedCert(certFile, keyFile); err != nil {
		return dir0(), fmt.Errorf("failed to generate connector certificate: %w", err)
	}

	apiKey := uuid.NewString()
	workingDir := req.WorkingDir
	if workingDir == "" {
		workingDir, _ = os.Getwd()
	}

	env := append(os.Environ(),
		"MATLAB_LOG_DIR="+dir,
		"MW_MCP_SESSION_DIR="+dir,
		`MW_DIAGNOSTIC_DEST="filedir=`+dir+`"`,
		"MWAPIKEY="+apiKey,
		"MW_CERTFILE="+certFile,
		"MW_PKEYFILE="+keyFile,
	)

	flags := startupFlags(req.ShowDesktop)
	args := append(flags, "-r", startupCode) // upstream StartupFlag appends -r + code

	logOut, err := os.Create(filepath.Join(dir, "matlab_stdout.log"))
	if err != nil {
		return dir0(), err
	}
	defer logOut.Close()
	logErr, err := os.Create(filepath.Join(dir, "matlab_stderr.log"))
	if err != nil {
		return dir0(), err
	}
	defer logErr.Close()

	cmd := exec.Command(exe, args...)
	cmd.Dir = workingDir
	cmd.Env = env
	cmd.Stdout = logOut
	cmd.Stderr = logErr
	// MATLAB exits when stdin reaches EOF; upstream keeps a pipe open in the
	// long-lived watchdog. A FIFO opened O_RDWR gives MATLAB a stdin that
	// blocks forever and survives this process exiting (MATLAB dups the fd).
	stdinPath := filepath.Join(dir, "stdin.fifo")
	if err := mkfifo(stdinPath); err != nil {
		return dir0(), err
	}
	stdin, err := os.OpenFile(stdinPath, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return dir0(), err
	}
	defer stdin.Close()
	cmd.Stdin = stdin
	// Detach: survive CLI exit, own process group (replaces upstream watchdog).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if err := cmd.Start(); err != nil {
		return dir0(), fmt.Errorf("failed to launch MATLAB: %w", err)
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }() // reap; process otherwise orphaned by setsid
	// Record the pid into our provisional row — token-checked, and fatal:
	// a live MATLAB whose row still says PID 0 would be invisible to
	// liveness checks and reclaimable by maintenance.
	if matched, uerr := m.reg.ClaimedUpdate(id, token, true, func(s *entities.Session) { s.PID = pid }); uerr != nil || !matched {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		if uerr == nil {
			uerr = fmt.Errorf("claim for s%d lost during start", id)
		}
		return entities.Session{}, uerr
	}

	port, _, err := waitForConnector(ctx, dir, timeout, pid)
	if err != nil {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		return entities.Session{}, err // deferred cleanup releases row+dir
	}

	s := entities.Session{
		ID:          id,
		PID:         pid,
		Port:        port,
		APIKey:      apiKey,
		CertFile:    certFile,
		Dir:         dir,
		MATLABRoot:  root,
		WorkingDir:  workingDir,
		StartedAt:   time.Now().UTC().Format(time.RFC3339),
		ShowDesktop: req.ShowDesktop,
		State:       entities.StateRunning,
	}
	if matched, perr := m.reg.Promote(id, token, s); perr != nil || !matched {
		// The row was pruned and re-claimed: we must not leave a running,
		// unregistered MATLAB holding the connector port.
		_ = syscall.Kill(pid, syscall.SIGKILL)
		if perr == nil {
			perr = fmt.Errorf("claim for s%d lost before promotion", id)
		}
		return entities.Session{}, perr
	}
	return s, nil
}

func (m *Manager) Stop(ctx context.Context, id int) error {
	s, err := m.get(id)
	if err != nil {
		return err
	}
	if s.PID <= 0 {
		// Provisional row (still starting, or crash residue): we have no
		// liveness proof, so never strip titles or purge — Doctor
		// reclaims it via StartedAt once stale.
		return fmt.Errorf("session s%d is still starting (or crash residue); not stopping", id)
	}
	if alive(s.PID) {
		if c, cerr := m.client(s); cerr == nil {
			_, _ = c.Eval(ctx, entities.EvalRequest{Code: "exit()"}) // graceful
		}
		for i := 0; i < 20 && alive(s.PID); i++ {
			time.Sleep(250 * time.Millisecond)
		}
		if alive(s.PID) {
			_ = syscall.Kill(s.PID, syscall.SIGTERM) // fallback
			time.Sleep(time.Second)
		}
		if alive(s.PID) {
			return fmt.Errorf("session s%d (pid %d) did not exit", id, s.PID)
		}
	}
	// Pin the row (PID -1) while it still matches what we read, BEFORE
	// deleting anything: the pin keeps the id unclaimable across the purge
	// (Claim's max+1 skips it) and proves ownership — a row re-claimed or
	// pinned by another actor is left to its owner instead of purged.
	matched, merr := m.reg.MarkStopping(id, s)
	if merr != nil {
		return merr
	}
	if !matched {
		return fmt.Errorf("session s%d changed during stop; row left to its owner", id)
	}
	if m.PreStopCleanup != nil {
		m.PreStopCleanup(ctx, id, m.reg.SessionDir(id))
	}
	// Purge the canonical dir only: a row's Dir field is data, not a
	// license to delete whatever path it declares.
	_ = os.RemoveAll(m.reg.SessionDir(id)) // session over: purge reusable state
	return m.reg.RemoveIfStopping(id)      // pinned row only: a re-claimed id is left alone
}

func (m *Manager) List(ctx context.Context) ([]entities.Session, error) {
	ss, err := m.reg.All()
	if err != nil {
		return nil, err
	}
	// Refine "running" with a connector Ping so half-dead sessions show truth.
	for i := range ss {
		if ss[i].State != entities.StateRunning {
			continue
		}
		c, err := m.client(ss[i])
		if err != nil || !c.Ping(ctx) {
			ss[i].State = entities.StateStopped
		}
	}
	return ss, nil
}

func (m *Manager) ListEnvironments() ([]entities.EnvironmentInfo, error) {
	return matlab.Discover()
}

func (m *Manager) ClientFor(id int) (entities.SessionClient, entities.Session, error) {
	s, err := m.get(id)
	if err != nil {
		return nil, entities.Session{}, err
	}
	if !alive(s.PID) {
		return nil, s, fmt.Errorf("%w: s%d (pid %d) is not running", entities.ErrNoSession, id, s.PID)
	}
	c, err := m.client(s)
	if err != nil {
		return nil, s, err
	}
	return c, s, nil
}

// DefaultClient resolves the --session flag or the sole running session.
func (m *Manager) DefaultClient() (entities.SessionClient, entities.Session, error) {
	ss, err := m.List(context.Background())
	if err != nil {
		return nil, entities.Session{}, err
	}
	var running []entities.Session
	for _, s := range ss {
		if s.State == entities.StateRunning {
			running = append(running, s)
		}
	}
	if len(running) == 0 {
		return nil, entities.Session{}, entities.ErrNoSession
	}
	if len(running) > 1 {
		ids := make([]string, len(running))
		for i, s := range running {
			ids[i] = fmt.Sprintf("s%d", s.ID)
		}
		return nil, entities.Session{}, fmt.Errorf("%w: multiple sessions running (%s), pass --session",
			entities.ErrNoSession, strings.Join(ids, ", "))
	}
	c, s, err := m.ClientFor(running[0].ID)
	return c, s, err
}

// ResolveSessionID interprets a --session value ("s2" / "2").
func (m *Manager) ResolveSessionID(v string) (int, error) {
	v = strings.TrimPrefix(strings.TrimSpace(v), "s")
	var id int
	if _, err := fmt.Sscanf(v, "%d", &id); err != nil || id <= 0 {
		return 0, fmt.Errorf("%w: invalid session %q (expected s<n>)", entities.ErrUsage, v)
	}
	return id, nil
}

// Doctor reports registry entries whose PID is gone; prune deletes them.
func (m *Manager) Doctor() (pruned []int, matlabs []entities.Session, err error) {
	rows, matlabs, err := m.doctorRows()
	for _, s := range rows {
		pruned = append(pruned, s.ID)
	}
	return pruned, matlabs, err
}

// doctorRows is Doctor returning the full dead-row snapshots: Prune must
// pin against exactly what the verdict saw, so a re-claimed row (new
// pid/startedAt/token) can never match the stale snapshot.
func (m *Manager) doctorRows() (pruned []entities.Session, matlabs []entities.Session, err error) {
	ss, err := m.reg.All()
	if err != nil {
		return nil, nil, err
	}
	for _, s := range ss {
		if s.PID <= 0 {
			// Provisional row of an in-flight (or crashed mid-claim)
			// start, or a stopping tombstone. A bounded start promotes
			// or releases well inside orphanSweepGrace; staleness keys
			// off the row's StartedAt, never the filesystem — a
			// not-yet-created dir or a transient stat error must not
			// mark a live boot stale. Unparseable StartedAt (foreign
			// write) counts as stale.
			stale := true
			if t, terr := time.Parse(time.RFC3339, s.StartedAt); terr == nil {
				stale = time.Since(t) > orphanSweepGrace
			}
			if stale {
				pruned = append(pruned, s)
			}
			continue
		}
		if !alive(s.PID) {
			pruned = append(pruned, s)
		} else {
			matlabs = append(matlabs, s)
		}
	}
	return pruned, matlabs, nil
}

func (m *Manager) Prune() error {
	pruned, _, err := m.doctorRows()
	if err != nil {
		return err
	}
	// Purge each judged-dead row only while the row still matches that
	// verdict (MarkStopping): pinning first keeps the id unclaimable
	// across the RemoveAll and refuses rows a concurrent stop/re-claim
	// changed since Doctor looked. A pinned row is then deleted, so the
	// id frees only after its dir is gone.
	if err := m.pruneDead(pruned); err != nil {
		return err
	}
	live := map[string]bool{}
	if rows, err := m.reg.All(); err == nil {
		for _, s := range rows {
			live[fmt.Sprintf("s%d", s.ID)] = true
		}
	} else {
		return err
	}
	// Row-less orphan dirs (crash between Claim and dir creation, or an
	// interrupted cleanup): sweep ONLY the registry's own s<digits>
	// shape — strict round-trip so foreign names like `7`, `s07` or
	// `scratch` are never touched — and only past the grace period.
	// DropIfStale re-checks at delete time, so an id re-claimed after
	// Doctor's snapshot (fresh token+StartedAt) survives this sweep.
	es, err := os.ReadDir(m.reg.SessionsDir())
	if err != nil {
		return err
	}
	for _, e := range es {
		if !e.IsDir() {
			continue
		}
		stem, hasS := strings.CutPrefix(e.Name(), "s")
		if !hasS {
			continue // foreign name (e.g. `7`, `2024`, `scratch`)
		}
		n, cerr := strconv.Atoi(stem)
		if cerr != nil || n <= 0 || strconv.Itoa(n) != stem || live[e.Name()] {
			continue // not s<digits> round-trip, or a registered/in-flight session
		}
		if fi, ierr := e.Info(); ierr == nil && time.Since(fi.ModTime()) < orphanSweepGrace {
			continue // too young to call orphaned
		}
		dropped, derr := m.reg.DropIfStale(n, orphanSweepGrace)
		if derr != nil {
			return derr
		}
		if !dropped {
			continue // re-claimed by a fresh start while we swept
		}
		_ = os.RemoveAll(filepath.Join(m.reg.SessionsDir(), e.Name()))
	}
	return nil
}

// pruneDead pins-purges-deletes rows Doctor judged dead. MarkStopping
// refuses rows changed since the verdict (re-claimed, or pinned by a
// concurrent stop), so a healthy session re-claimed mid-sweep survives.
func (m *Manager) pruneDead(pruned []entities.Session) error {
	for _, s := range pruned {
		matched, merr := m.reg.MarkStopping(s.ID, s)
		if merr != nil {
			return merr
		}
		if !matched {
			continue // re-claimed or being stopped elsewhere: not ours
		}
		_ = os.RemoveAll(m.reg.SessionDir(s.ID)) // canonical only (row Dir is data, not a purge order)
		if err := m.reg.RemoveIfStopping(s.ID); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) get(id int) (entities.Session, error) {
	ss, err := m.reg.All()
	if err != nil {
		return entities.Session{}, err
	}
	for _, s := range ss {
		if s.ID == id {
			return s, nil
		}
	}
	return entities.Session{}, fmt.Errorf("%w: no registered session s%d", entities.ErrNoSession, id)
}

func (m *Manager) client(s entities.Session) (*connector.Client, error) {
	certPEM, _ := os.ReadFile(s.CertFile)
	return connector.New(connector.ConnectionDetails{
		Host: "localhost", Port: s.Port, APIKey: s.APIKey, CertificatePEM: certPEM,
	})
}

// ---- helpers ----

func startupFlags(showDesktop bool) []string {
	if showDesktop {
		return []string{"-desktop"}
	}
	return []string{"-nosplash", "-softwareopengl", "-nodesktop"}
}

// waitForConnector polls connector.securePort / cert.pem, surfacing MATLAB
// startup errors early (upstream directory.go behaviour). pid makes a death
// between "port file written" and "listener bound" fail fast instead of
// burning the full startup timeout.
func waitForConnector(ctx context.Context, dir string, timeoutSecs, pid int) (string, []byte, error) {
	timeout := time.Duration(timeoutSecs) * time.Second
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	portFile := filepath.Join(dir, "connector.securePort")
	certFile := filepath.Join(dir, "cert.pem")
	errFile := filepath.Join(dir, "mcp_startup_error.txt")
	dialer := net.Dialer{Timeout: 500 * time.Millisecond}

	for {
		if data, err := os.ReadFile(errFile); err == nil {
			return "", nil, fmt.Errorf("MATLAB startup failed: %s", firstLine(string(data)))
		}
		if !alive(pid) {
			return "", nil, fmt.Errorf("MATLAB (pid %d) exited before the connector came up: %s", pid, lastLines(filepath.Join(dir, "matlab_stderr.log"), 4))
		}
		portData, perr := os.ReadFile(portFile)
		certData, cerr := os.ReadFile(certFile)
		if perr == nil && cerr == nil && strings.TrimSpace(string(portData)) != "" && len(certData) > 0 {
			port := strings.TrimSpace(string(portData))
			// MATLAB writes connector.securePort before the HTTPS
			// listener binds; dial-probe (ctx-aware, and on the same
			// "localhost" the connector client will dial, so a
			// single-family bind probes identically) so callers
			// never see connection-refused on the first eval.
			if conn, derr := dialer.DialContext(ctx, "tcp", net.JoinHostPort("localhost", port)); derr == nil {
				conn.Close()
				return port, certData, nil
			}
		}
		select {
		case <-ctx.Done():
			// Start() deletes this dir on failure, so quote the stderr
			// log's tail now — pointing at a path about to vanish helps no one.
			return "", nil, fmt.Errorf("timed out after %ds waiting for MATLAB connector; stderr tail: %s", timeoutSecs, lastLines(filepath.Join(dir, "matlab_stderr.log"), 4))
		case <-time.After(pollInterval):
		}
	}
}

// lastLines returns up to n trailing lines of a file, reading only a bounded
// tail window (a wedged MATLAB can spew a multi-MB stderr; the message goes
// into a tool error, not a log viewer).
func lastLines(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return "(no stderr log)"
	}
	defer f.Close()
	const window = 64 << 10
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil || size == 0 {
		return "(no stderr log)"
	}
	start := max(int64(0), size-window)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return "(no stderr log)"
	}
	data := make([]byte, min(size-start, window))
	if _, err := io.ReadFull(f, data); err != nil {
		return "(no stderr log)"
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return "(no stderr log)"
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for i, l := range lines {
		// One spewed progress bar can be the whole window; keep the message short.
		if len(l) > 300 {
			lines[i] = l[:300] + "…"
		}
	}
	return strings.Join(lines, " | ")
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func mkfifo(path string) error {
	if err := syscall.Mkfifo(path, 0o600); err != nil && !errors.Is(err, syscall.EEXIST) {
		return err
	}
	return nil
}

func dir0() entities.Session { return entities.Session{} }

// generateSelfSignedCert writes cert.pem/cert.key; MATLAB's connector serves
// this pair (upstream passes MW_CERTFILE/MW_PKEYFILE and only reads cert back).
func generateSelfSignedCert(certFile, keyFile string) error {
	if _, err := os.Stat(certFile); err == nil {
		return nil
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	tmpl := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "matlab-agent"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	write := func(path string, block *pem.Block) error {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer f.Close()
		return pem.Encode(f, block)
	}
	if err := write(certFile, &pem.Block{Type: "CERTIFICATE", Bytes: der}); err != nil {
		return err
	}
	return write(keyFile, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}
