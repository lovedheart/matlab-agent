// Wire protocol types for MATLAB's Embedded Connector.
//
// PROVENANCE (do not edit shapes without re-checking upstream):
//
//	copied from matlab-mcp-server v0.15.0 (commit d1ae560)
//	  internal/adaptors/matlabmanager/matlabsessionclient/embeddedconnector/connector.go  (payload structs)
//	  internal/adaptors/matlabmanager/matlabsessionclient/embeddedconnector/client.go     (endpoint paths, headers)
//
// Absorb checklist: re-diff the two upstream files above against this file,
// then re-run connector golden tests.
package connector

import "encoding/json"

type ConnectorPayload struct {
	Messages ConnectorMessage `json:"messages"`
}

type ConnectorMessage struct {
	Eval          []EvalMessage          `json:"Eval,omitempty"`
	FEval         []FevalMessage         `json:"FEval,omitempty"`
	EvalResponse  []EvalResponseMessage  `json:"EvalResponse,omitempty"`
	FevalResponse []FevalResponseMessage `json:"FEvalResponse,omitempty"`
	Ping          []PingMessage          `json:"Ping,omitempty"`
	PingResponse  []PingResponseMessage  `json:"PingResponse,omitempty"`
}

type EvalMessage struct {
	Code string `json:"mcode"`
}

type EvalResponseMessage struct {
	IsError     bool   `json:"isError"`
	ResponseStr string `json:"responseStr"`
	PromptType  int    `json:"promptType"`
}

type FevalMessage struct {
	Function  string   `json:"function"`
	Arguments []string `json:"arguments"`
	Nargout   int      `json:"nargout"`
}

type FevalResponseMessage struct {
	IsError       bool              `json:"isError"`
	MessageFaults []json.RawMessage `json:"messageFaults"`
	Results       []any             `json:"results"`
}

type PingMessage struct{}

type PingResponseMessage struct {
	MessageFaults []json.RawMessage `json:"messageFaults"`
}

type Fault struct {
	Message string `json:"message"`
}

// LiveEditor response entries (output capture channel), from mcpEval.m.
type LiveEditorResponseEntry struct {
	Type     string            `json:"type"`
	MimeType []string          `json:"mimetype"`
	Value    []json.RawMessage `json:"value"`
	Content  struct {
		Text string `json:"text"`
		Name string `json:"name"`
	} `json:"content"`
}
