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

	// maxStartTimeoutSecs bounds every start budget; orphanSweepGrace (>=
	// the bound plus slack) is how long doctor --prune leaves a
	// row-less or provisional s<n>/ dir alone, so a session mid-boot is
	// never purged by a concurrent maintenance run.
	maxStartTimeoutSecs = 3600
	orphanSweepGrace    = 2 * time.Hour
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

	// Claim the id atomically (compute+insert under one flock): separate
	// NextID+Add calls let two concurrent starts pick the same id. The
	// provisional row (PID 0) also proves the dir belongs to an in-flight
	// start, so doctor --prune's orphan sweep never wipes a booting
	// session's certs/port.
	prov := entities.Session{
		StartedAt:   time.Now().UTC().Format(time.RFC3339),
		MATLABRoot:  root,
		ShowDesktop: req.ShowDesktop,
	}
	id, err := m.reg.Claim(prov)
	if err != nil {
		return entities.Session{}, fmt.Errorf("claim session id: %w", err)
	}
	dir := m.reg.SessionDir(id)
	// On any failure the claimed id and its dir are ours to release; the
	// success path leaves the promoted row in place.
	defer func() {
		if err != nil {
			_ = m.reg.Remove(id)
			_ = os.RemoveAll(dir)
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
	// Fill the PID into the provisional row so Doctor/Prune judge this
	// boot by process liveness instead of the pid-0 provisional rule.
	_ = m.reg.Update(id, func(s *entities.Session) { s.PID = pid })

	timeout := req.TimeoutSecs
	if timeout <= 0 {
		timeout = int(startupBuffer / time.Second)
	}
	if timeout > maxStartTimeoutSecs {
		// The prune sweep's grace for provisional rows is only sound while
		// start budgets are bounded.
		timeout = maxStartTimeoutSecs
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
	if err := m.reg.Promote(id, func(cur *entities.Session) { *cur = s }); err != nil {
		return s, err
	}
	return s, nil
}

func (m *Manager) Stop(ctx context.Context, id int) error {
	s, err := m.get(id)
	if err != nil {
		return err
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
	// Cleanup while the row still exists: an id freed by Remove below is
	// immediately recyclable by a concurrent Start, and the title strip +
	// watcher kill key on "(Session ID: n)".
	if m.PreStopCleanup != nil {
		m.PreStopCleanup(ctx, id, s.Dir)
	}
	if s.Dir != "" {
		_ = os.RemoveAll(s.Dir) // session over: purge reusable state
	}
	return m.reg.Remove(id)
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
	ss, err := m.reg.All()
	if err != nil {
		return nil, nil, err
	}
	for _, s := range ss {
		if s.PID <= 0 {
			// Provisional row of an in-flight (or crashed mid-claim) start:
			// fresh ones are neither prunable nor live MATLABs; stale ones
			// are crash residue to reclaim.
			if fi, serr := os.Stat(s.Dir); serr != nil || time.Since(fi.ModTime()) > orphanSweepGrace {
				pruned = append(pruned, s.ID)
			}
			continue
		}
		if !alive(s.PID) {
			pruned = append(pruned, s.ID)
		} else {
			matlabs = append(matlabs, s)
		}
	}
	return pruned, matlabs, nil
}

func (m *Manager) Prune() error {
	pruned, _, err := m.Doctor()
	if err != nil {
		return err
	}
	for _, id := range pruned {
		dir := m.reg.SessionDir(id)
		if err := m.reg.Remove(id); err != nil {
			return err
		}
		_ = os.RemoveAll(dir) // registry entry gone; nothing may reuse these files
	}
	// Row-less orphan dirs (crash between id claim and dir creation, or
	// an interrupted stop before cleanup moved into Stop). Safe now: every
	// in-flight start holds a provisional row, and the grace period
	// protects anything younger than a bounded start budget. Only the
	// registry's own `s<digits>` naming is touched — never e.g. `scratch`.
	ss, err := m.reg.All()
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, s := range ss {
		live[fmt.Sprintf("s%d", s.ID)] = true
	}
	es, err := os.ReadDir(m.reg.SessionsDir())
	if err != nil {
		return err
	}
	for _, e := range es {
		if !e.IsDir() {
			continue
		}
		n, cerr := strconv.Atoi(strings.TrimPrefix(e.Name(), "s"))
		if cerr != nil || n <= 0 || live[e.Name()] {
			continue // not a session dir, or a registered/in-flight one
		}
		if fi, ierr := e.Info(); ierr == nil && time.Since(fi.ModTime()) < orphanSweepGrace {
			continue // too young to call orphaned
		}
		_ = os.RemoveAll(filepath.Join(m.reg.SessionsDir(), e.Name()))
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
