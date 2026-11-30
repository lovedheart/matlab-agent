// Package entities holds the stable core of matlab-agent: shared types and
// interfaces only. Adapters (connector, session, matlab) implement these;
// upstream matlab-mcp-server refactors cannot ripple past this package.
package entities

import (
	"context"
	"errors"
	"fmt"
)

// ---- MATLAB wire-facing types (see internal/connector/protocol.go) ----

type EvalRequest struct {
	Code string
}

type EvalResponse struct {
	ConsoleOutput string
	Images        [][]byte
	// Err carries command-window error text detected in capture output
	// (mcpEval routes MATLAB errors to the stderr stream). Empty on success.
	Err string
}

type FEvalRequest struct {
	Function   string
	Arguments  []string
	NumOutputs int
}

type FEvalResponse struct {
	Outputs []any
}

// SessionClient talks to one live MATLAB session.
type SessionClient interface {
	Eval(ctx context.Context, req EvalRequest) (EvalResponse, error)
	EvalWithCapture(ctx context.Context, req EvalRequest) (EvalResponse, error)
	FEval(ctx context.Context, req FEvalRequest) (FEvalResponse, error)
	Ping(ctx context.Context) bool
}

// ---- session management-facing types ----

type SessionState string

const (
	StateRunning SessionState = "running"
	StateStopped SessionState = "stopped"
	// StateStarting labels a provisional registry row (PID 0) of a
	// session still mid-start; never a real session state.
	StateStarting SessionState = "starting"
)

// MaxStartTimeoutSecs bounds every start budget; it must stay below
// session.orphanSweepGrace so a bounded start always promotes or
// releases its provisional row before maintenance reclaims it.
const MaxStartTimeoutSecs = 3600

// Session is a CLI-owned MATLAB session persisted in the registry.
type Session struct {
	ID          int    `json:"id"`
	PID         int    `json:"pid"`
	Port        string `json:"port"`
	APIKey      string `json:"apiKey"`
	CertFile    string `json:"certFile"`
	Dir         string `json:"dir"`
	MATLABRoot  string `json:"matlabRoot"`
	WorkingDir  string `json:"workingDir"`
	StartedAt   string `json:"startedAt"`
	ShowDesktop bool   `json:"showDesktop,omitempty"`
	// ClaimToken identifies the start that provisionally owns a row
	// (PID 0); Promote clears it. Release/promote are refused unless a
	// caller presents it — an id lost mid-boot can no longer be mutated
	// or deleted by its previous owner.
	ClaimToken string       `json:"claimToken,omitempty"`
	State      SessionState `json:"state,omitempty"` // computed by All, not persisted
}

type EnvironmentInfo struct {
	MATLABRoot string `json:"matlab_root"`
	Version    string `json:"version"`
}

// StartSessionRequest describes a new MATLAB to launch.
type StartSessionRequest struct {
	MATLABRoot  string
	WorkingDir  string
	ShowDesktop bool
	TimeoutSecs int
}

// Manager owns the lifecycle of CLI-launched MATLAB sessions.
type Manager interface {
	Start(ctx context.Context, req StartSessionRequest) (Session, error)
	Stop(ctx context.Context, id int) error
	List(ctx context.Context) ([]Session, error)      // registry + liveness
	ListEnvironments() ([]EnvironmentInfo, error)     // installed MATLABs
	ClientFor(id int) (SessionClient, Session, error) // by id
	DefaultClient() (SessionClient, Session, error)   // sole running session
	ResolveSessionID(v string) (int, error)           // "s2"/"2" → 2
}

// ---- errors → process exit codes (0/1/2/3) ----

// MATLABError carries MATLAB command-window error text. Exit 1.
type MATLABError struct{ Msg string }

func (e *MATLABError) Error() string { return e.Msg }

// ErrNoSession: no (default) session available/alive. Exit 3.
var ErrNoSession = errors.New("no running MATLAB session; run: mat start_matlab_session")

// ErrUsage: bad flags/args. Exit 2.
var ErrUsage = errors.New("usage error")

func AsMATLABError(s string) error { return &MATLABError{Msg: s} }

var _ = fmt.Sprintf
