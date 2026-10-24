// Package connector is the ONLY adapter speaking MATLAB Embedded Connector
// wire format. Endpoint construction mirrors upstream client.go (see
// protocol.go PROVENANCE header).
package connector

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

// ConnectionDetails locates one MATLAB session's connector service.
type ConnectionDetails struct {
	Host           string
	Port           string
	APIKey         string
	CertificatePEM []byte
	BasePath       string // optional URL prefix; empty by default
}

type Client struct {
	details    ConnectionDetails
	httpClient *http.Client
	pingRetry  time.Duration
}

func New(details ConnectionDetails) (*Client, error) {
	// MATLAB serves a self-signed cert generated in the session dir.
	// Import it when present; otherwise fall back to skipping verification
	// (same trust model as upstream, which builds a pool from cert.pem).
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if len(details.CertificatePEM) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(details.CertificatePEM) {
			return nil, fmt.Errorf("failed to import session certificate")
		}
		cfg.RootCAs = pool
	} else {
		cfg.InsecureSkipVerify = true //nolint:gosec // self-signed local service, key-based auth
	}

	return &Client{
		details:    details,
		httpClient: &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}},
		pingRetry:  500 * time.Millisecond,
	}, nil
}

func (c *Client) messageServiceEndpoint(channel string) (string, error) {
	base := fmt.Sprintf("https://%s:%s", c.details.Host, c.details.Port)
	return url.JoinPath(base, c.details.BasePath, "messageservice", "json", channel)
}

func (c *Client) send(ctx context.Context, channel string, payload ConnectorPayload) (ConnectorPayload, error) {
	endpoint, err := c.messageServiceEndpoint(channel)
	if err != nil {
		return ConnectorPayload{}, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return ConnectorPayload{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return ConnectorPayload{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("mwapikey", c.details.APIKey) // upstream client.go:281

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ConnectorPayload{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return ConnectorPayload{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return ConnectorPayload{}, fmt.Errorf("connector request failed: %d %s: %s",
			resp.StatusCode, resp.Status, truncate(string(raw), 400))
	}
	var out ConnectorPayload
	if err := json.Unmarshal(raw, &out); err != nil {
		return ConnectorPayload{}, fmt.Errorf("malformed connector response: %w", err)
	}
	return out, nil
}

// Eval runs code and returns command-window text (Eval channel).
func (c *Client) Eval(ctx context.Context, req entities.EvalRequest) (entities.EvalResponse, error) {
	code := "feature('HotLinks',0);" + req.Code // parity with upstream Eval()
	resp, err := c.send(ctx, "secure", ConnectorPayload{Messages: ConnectorMessage{
		Eval: []EvalMessage{{Code: code}},
	}})
	if err != nil {
		return entities.EvalResponse{}, err
	}
	if len(resp.Messages.EvalResponse) == 0 {
		return entities.EvalResponse{}, fmt.Errorf("no EvalResponse received")
	}
	m := resp.Messages.EvalResponse[0]
	if m.IsError {
		return entities.EvalResponse{ConsoleOutput: m.ResponseStr}, entities.AsMATLABError(m.ResponseStr)
	}
	return entities.EvalResponse{ConsoleOutput: m.ResponseStr}, nil
}

// EvalWithCapture runs code through matlab_mcp.mcpEval (Live Editor capture).
func (c *Client) EvalWithCapture(ctx context.Context, req entities.EvalRequest) (entities.EvalResponse, error) {
	fresp, err := c.FEval(ctx, entities.FEvalRequest{
		Function:   "matlab_mcp.mcpEval",
		Arguments:  []string{req.Code},
		NumOutputs: 1,
	})
	if err != nil {
		return entities.EvalResponse{}, err
	}
	if len(fresp.Outputs) != 1 {
		return entities.EvalResponse{}, fmt.Errorf("unexpected mcpEval output count: %d", len(fresp.Outputs))
	}
	s, ok := fresp.Outputs[0].(string)
	if !ok {
		return entities.EvalResponse{}, fmt.Errorf("unexpected mcpEval output type")
	}
	return parseCapture(s)
}

func (c *Client) FEval(ctx context.Context, req entities.FEvalRequest) (entities.FEvalResponse, error) {
	args := req.Arguments
	if args == nil {
		args = []string{}
	}
	resp, err := c.send(ctx, "secure", ConnectorPayload{Messages: ConnectorMessage{
		FEval: []FevalMessage{{Function: req.Function, Arguments: args, Nargout: req.NumOutputs}},
	}})
	if err != nil {
		return entities.FEvalResponse{}, err
	}
	if len(resp.Messages.FevalResponse) == 0 {
		return entities.FEvalResponse{}, fmt.Errorf("no FEvalResponse received")
	}
	m := resp.Messages.FevalResponse[0]
	if m.IsError {
		return entities.FEvalResponse{}, entities.AsMATLABError(joinFaults(m.MessageFaults))
	}
	return entities.FEvalResponse{Outputs: m.Results}, nil
}

// Ping probes the state channel (upstream pingMATLAB).
func (c *Client) Ping(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	resp, err := c.send(ctx, "state", ConnectorPayload{Messages: ConnectorMessage{
		Ping: []PingMessage{{}},
	}})
	if err != nil {
		return false
	}
	return len(resp.Messages.PingResponse) > 0 && len(resp.Messages.PingResponse[0].MessageFaults) == 0
}

func joinFaults(raw []json.RawMessage) string {
	var sb strings.Builder
	for _, r := range raw {
		var f Fault
		if json.Unmarshal(r, &f) == nil {
			sb.WriteString(f.Message)
			sb.WriteString("\n")
		}
	}
	if sb.Len() == 0 {
		return "MATLAB error"
	}
	return sb.String()
}

func parseCapture(s string) (entities.EvalResponse, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal([]byte(s), &entries); err != nil {
		return entities.EvalResponse{}, fmt.Errorf("failed to parse capture output: %w", err)
	}
	var (
		chunks    []string
		images    [][]byte
		errBuf    strings.Builder
		sawStdout bool
		pName     string
		pBuffer   strings.Builder
		flush   = func() {
			if pName != "" {
				chunks = append(chunks, pBuffer.String())
				pName = ""
				pBuffer.Reset()
			}
		}
	)
	for _, raw := range entries {
		var e LiveEditorResponseEntry
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		switch e.Type {
		case "stream":
			if pName != e.Content.Name {
				flush()
			}
			pName = e.Content.Name
			if e.Content.Name == "stderr" {
				errBuf.WriteString(e.Content.Text)
			} else {
				sawStdout = true
			}
			pBuffer.WriteString(e.Content.Text)
		case "execute_result":
			flush()
			sawStdout = true
			for i, mime := range e.MimeType {
				if i >= len(e.Value) {
					continue
				}
				switch mime {
				case "text/plain":
					var v string
					if json.Unmarshal(e.Value[i], &v) == nil {
						chunks = append(chunks, v)
					}
				case "image/png":
					var v []byte
					if json.Unmarshal(e.Value[i], &v) == nil {
						images = append(images, v)
					}
				}
			}
		}
	}
	flush()
	resp := entities.EvalResponse{ConsoleOutput: strings.Join(chunks, "\n"), Images: images}
	// mcpEval routes 'error' outputs to the stderr stream. Treat stderr-only
	// results as a MATLAB error (parity with the plain Eval channel's
	// isError flag); warnings alongside output stay informational.
	if errBuf.Len() > 0 && !sawStdout {
		resp.Err = strings.TrimSpace(errBuf.String())
	}
	return resp, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

var _ entities.SessionClient = (*Client)(nil)
