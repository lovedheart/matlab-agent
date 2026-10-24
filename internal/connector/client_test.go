package connector

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lovedheart/matlab-agent/internal/entities"
)

// Pre-generated self-signed localhost cert for the mock connector.
var localhostCert, localhostKey = mustLocalhost()

// startMockConnector serves the /messageservice/json/{secure,state} channels
// like MATLAB's Embedded Connector and verifies the mwapikey header.
func startMockConnector(t *testing.T, apiKey string, handler func(channel string, in ConnectorPayload) ConnectorPayload) (ConnectionDetails, func()) {
	t.Helper()

	cert, _ := tls.X509KeyPair(localhostCert, localhostKey)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("mwapikey"); got != apiKey {
			t.Errorf("mwapikey = %q, want %q", got, apiKey)
		}
		var in ConnectorPayload
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		channel := "state"
		if strings.HasSuffix(r.URL.Path, "/secure") {
			channel = "secure"
		}
		out := handler(channel, in)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()

	details := ConnectionDetails{
		Host: "localhost",
		Port: strings.Split(srv.Listener.Addr().String(), ":")[1],
	}
	// srv.TLS listens TLS but StartTLS wraps handler; reuse srv URL port.
	_, port, _ := strings.Cut(srv.Listener.Addr().String(), ":")
	details.Port = port
	return details, srv.Close
}

func TestEvalGoldenRoundTrip(t *testing.T) {
	var gotBody string
	details, close_ := startMockConnector(t, "k123", func(ch string, in ConnectorPayload) ConnectorPayload {
		b, _ := json.Marshal(in)
		gotBody = string(b)
		return ConnectorPayload{Messages: ConnectorMessage{EvalResponse: []EvalResponseMessage{
			{ResponseStr: "ans =\n     2\n", PromptType: 0},
		}}}
	})
	defer close_()
	details.APIKey = "k123"
	// server serves its own test cert; empty PEM → verification skipped (dev path)

	c, err := New(details)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Eval(context.Background(), entities.EvalRequest{Code: "disp(1+1)"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp.ConsoleOutput, "2") {
		t.Fatalf("output = %q", resp.ConsoleOutput)
	}
	// golden request shape (upstream connector.go field names)
	var wire map[string]any
	json.Unmarshal([]byte(gotBody), &wire)
	msgs := wire["messages"].(map[string]any)
	eval := msgs["Eval"].([]any)[0].(map[string]any)
	if eval["mcode"] != "feature('HotLinks',0);disp(1+1)" {
		t.Fatalf("mcode = %v", eval["mcode"])
	}
}

func TestEvalMATLABError(t *testing.T) {
	details, close_ := startMockConnector(t, "k", func(string, ConnectorPayload) ConnectorPayload {
		return ConnectorPayload{Messages: ConnectorMessage{EvalResponse: []EvalResponseMessage{
			{IsError: true, ResponseStr: "Unrecognized function or variable 'foo'."},
		}}}
	})
	defer close_()
	details.APIKey = "k"
	// server serves its own test cert; empty PEM → verification skipped (dev path)
	c, _ := New(details)
	_, err := c.Eval(context.Background(), entities.EvalRequest{Code: "foo"})
	var me *entities.MATLABError
	if !asMATLAB(err, &me) || !strings.Contains(me.Msg, "Unrecognized") {
		t.Fatalf("err = %v", err)
	}
}

func TestPing(t *testing.T) {
	details, close_ := startMockConnector(t, "k", func(ch string, in ConnectorPayload) ConnectorPayload {
		if ch != "state" {
			t.Errorf("ping must use state channel, got %s", ch)
		}
		return ConnectorPayload{Messages: ConnectorMessage{PingResponse: []PingResponseMessage{{}}}}
	})
	defer close_()
	details.APIKey = "k"
	// server serves its own test cert; empty PEM → verification skipped (dev path)
	c, _ := New(details)
	if !c.Ping(context.Background()) {
		t.Fatal("ping should succeed")
	}
}

func asMATLAB(err error, target **entities.MATLABError) bool {
	if e, ok := err.(*entities.MATLABError); ok {
		*target = e
		return true
	}
	return false
}

func mustLocalhost() (certPEM, keyPEM []byte) {
	// Self-signed localhost fixture (test only).
	return []byte(`-----BEGIN CERTIFICATE-----
MIIDHzCCAgegAwIBAgIUCusTRychq2LdR/Odotqq50ZCdwEwDQYJKoZIhvcNAQEL
BQAwFDESMBAGA1UEAwwJbG9jYWxob3N0MB4XDTI2MTAyNDIxMzcxNFoXDTM2MTAy
MTIxMzcxNFowFDESMBAGA1UEAwwJbG9jYWxob3N0MIIBIjANBgkqhkiG9w0BAQEF
AAOCAQ8AMIIBCgKCAQEA3sS2cwDkbGjKfheG5/yBnETQ4atqOl7mQiKi9egfwfLO
saljKxWK8yd8mEYdyinYjzHXmOozc7lGN+TM2reLEcz0FCc3NEWJS/IuUEkOoqWm
cQinKtF4WUkgZDKXpXxkxKwebPD2qqNfMnI2MyCwUbvairKtdmhL4LBcAdaVsF2t
PPaj/ccHnWXtVn2weuyX6jzgyfGaprv6SNDvhpfKegerpQ5tJGKN2jUGS/86bjgX
7g/o9teOhh8T/ylt+Cw7kNi5lY/jv0mDhx1D5Qk8mapEXkP3ypbmIRblpJUr9TjZ
iCKdLtS3/qR2b1UxJiok9rxUpQ5yC675L7930TXiBwIDAQABo2kwZzAdBgNVHQ4E
FgQUL9XdOCok3E4z+N8h7nHwFR3F7hswHwYDVR0jBBgwFoAUL9XdOCok3E4z+N8h
7nHwFR3F7hswDwYDVR0TAQH/BAUwAwEB/zAUBgNVHREEDTALgglsb2NhbGhvc3Qw
DQYJKoZIhvcNAQELBQADggEBAGLhNxotDzv/BO5UceiVGsi3QwBGu46MiB1ssMn1
RPmANHfVGH7zTLmXeacFMcEHdUu9YLZcKoSLsDJ/2TXkiFVIewfU8fSMXQlcQcc1
biqxamnvyo64QNvdECn/R2AS4/Ns2PI3H+I631pOCH547ScOEnTteae2KL9qIalB
Uf407ofZiYH/3+QwIe5hDD98zJkcf++9sryApYL4FHRG5Xzv4YnJHJm4eGv2cuyR
CrtQOCPZ2a8kTfycdF+ASp09SHxWGbk0/RuR5vxKHyV2yKmSf8HTRveQgkXb1jRZ
wCXQW3APhSrvG/rYTsqgmyLYqAKo8LVe7U+t5btQqwPqhD8=
-----END CERTIFICATE-----`), []byte(`-----BEGIN PRIVATE KEY-----
MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKgwggSkAgEAAoIBAQDexLZzAORsaMp+
F4bn/IGcRNDhq2o6XuZCIqL16B/B8s6xqWMrFYrzJ3yYRh3KKdiPMdeY6jNzuUY3
5Mzat4sRzPQUJzc0RYlL8i5QSQ6ipaZxCKcq0XhZSSBkMpelfGTErB5s8Paqo18y
cjYzILBRu9qKsq12aEvgsFwB1pWwXa089qP9xwedZe1WfbB67JfqPODJ8Zqmu/pI
0O+Gl8p6B6ulDm0kYo3aNQZL/zpuOBfuD+j2146GHxP/KW34LDuQ2LmVj+O/SYOH
HUPlCTyZqkReQ/fKluYhFuWklSv1ONmIIp0u1Lf+pHZvVTEmKiT2vFSlDnILrvkv
v3fRNeIHAgMBAAECggEAZNVUolSekGWUdqOumFZG0pWhmOxOnpIzFm94JOfHbDI8
FdXOwgMzzGEst/5Q4J+1WwecB6bG2FReMNGbWkrnI40KVA72IW5yOZKrHQMcoUlq
v9JDXJHJMFz10PTHiIv4Tr973CLr/AwL/JkO6HCc7rohr1M2Shjmc5NQajKXueas
24ef8RDNKHF2d0KBoydmod2Rh/ms6RLMDwGYFAgDV+cAA3BYcUH0QteB32O6uk1W
fg1ZvW7Gdj4yTjWzu0LPfNkLR7DKCxPRj7CCiJvpRkeodaIL2NpNf7eyvY7kyr2b
Qa7qa06pM/FfAFHyk30JVTK855mRgHhbQrMyd+7p2QKBgQDyZyV4vHlNh08sYeVd
kxc4ak92U+FereR0M6+NTr++vgn4fQ37g5v0NkF9/+dEBxnTBuWr5M9lNWicCfVw
OQRlUsXQK7T+JzA18Dv2pZwP8/l8T0b+x98ra/O38IqpmXAEVRe7hSBlW6owkR+w
6VV2SYkU0QazmDPMg3u1Yxh+6QKBgQDrQ555I0Yjq5mR677PPRrJ/ncO9n/llLHw
jPVyymmTh6yHOxrohloixB78c5ZS8LqqTxUmJaomFmqz1AM8xmvsmMKj4pg4fT+O
2AfNR3LI6RTitrAEKCyaxczJGCebJGzIWNgTpAZ3Q94TTL6qIJ+IXMLEXeWEYWuM
VZC5KjUjbwKBgDy0D/I4YLhFllIrAeF5IGuEU/nx75JiQb/H4cKlYedGeAC+cG33
+2og3C3NlAC5NoJeS83MMxPJWDUbWVeNL8if/eGv0FeFQNGBI8MUngxwsJ2szL6p
Fv4svo/lsRPf1OmA1bykDgTT+77F2QXYqQpCSA3qep8nEnG4y5YVBuFhAoGBALBR
3EpTmnSPXigTs8yjshkjIl3Pdmk8uONc8XOXqeqMq0wqiu8sCg+2RrbTdh0xF+Ue
Ie6WGeAzusKNqeN5nlcS4gVrhMQJcoH+/FHoM2nJ7gJAAskKxus0RVeNR9mpQfIh
S8fkjYgDEEQMp3TfwFC1nK8I5EQDs1PYqP9tV6f3AoGBAI46/yohCZ/pXFYNPMHN
uVeGfcWFMR+5g0vtxDUD5uNa2PaJxZQYp3zPmwyDHC300eBVeMZWkO+qglEM1hKP
wbgRAv3LvvcoaXsUATcAGB6d2IlooyJcUIf5FDKbHPGirNcstLwUYyAzhVT8g0pg
+39OMWErlm+xBjkgvB4Zcltm
-----END PRIVATE KEY-----`)
}
