package installationtest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	bridgeproxy "github.com/holon-sh/mcp-bridge/proxy"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/holon-sh/protocol"
)

type controlFixture struct {
	tools   []string
	match   map[string]string
	handler http.HandlerFunc
}

type ControlFixtures struct{ entries []controlFixture }

var statusCodes = map[int]string{
	400: "invalid_request", 403: "forbidden", 404: "not_found",
	409: "conflict", 412: "precondition_failed", 428: "precondition_required",
}

func NewControlFixtures(t *testing.T, mux *http.ServeMux) *ControlFixtures {
	t.Helper()
	fixtures := &ControlFixtures{}
	mux.HandleFunc("POST /mcp", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := func(result any) { WriteJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) }
		switch {
		case req.Method == "server/discover":
			reply(mcp.DiscoverResult{SupportedVersions: []string{bridgeproxy.CurrentVersion}, Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}}})
			return
		case req.Method == "notifications/cancelled" && len(req.ID) == 0:
			w.WriteHeader(http.StatusAccepted)
			return
		case req.Method != "tools/call":
			t.Errorf("unexpected MCP method %s", req.Method)
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Mcp-Name") != req.Params.Name || r.Header.Get("Mcp-Protocol-Version") != bridgeproxy.CurrentVersion {
			t.Error("missing MCP routing metadata")
		}
		var args map[string]any
		_ = json.Unmarshal(req.Params.Arguments, &args)
		for _, fixture := range fixtures.entries {
			if !slices.Contains(fixture.tools, req.Params.Name) {
				continue
			}
			matched := true
			for k, v := range fixture.match {
				matched = matched && args[k] == v
			}
			if !matched {
				continue
			}
			r.Body = io.NopCloser(bytes.NewReader(req.Params.Arguments))
			rec := httptest.NewRecorder()
			fixture.handler(rec, r)
			if rec.Code == 401 || rec.Code == 503 {
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			if rec.Code >= 400 {
				code := statusCodes[rec.Code]
				if code == "" {
					t.Fatalf("unexpected fixture status %d", rec.Code)
				}
				reply(mcp.CallToolResult{IsError: true, StructuredContent: protocol.ErrorResponse{Error: protocol.Error{Code: code, Message: http.StatusText(rec.Code)}}})
				return
			}
			var output any
			if err := json.Unmarshal(rec.Body.Bytes(), &output); err != nil {
				t.Errorf("invalid tool fixture output: %s", rec.Body)
				http.Error(w, "fixture", http.StatusInternalServerError)
				return
			}
			reply(mcp.CallToolResult{StructuredContent: output})
			return
		}
		t.Errorf("unexpected tool %s: %s", req.Params.Name, req.Params.Arguments)
		http.NotFound(w, r)
	})
	return fixtures
}

func (f *ControlFixtures) Handle(tools []string, match map[string]string, handler http.HandlerFunc) {
	f.entries = append(f.entries, controlFixture{tools: tools, match: match, handler: handler})
}

func ToolName(r *http.Request) string { return r.Header.Get("Mcp-Name") }

func ToolArguments(r *http.Request) map[string]any {
	data, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(bytes.NewReader(data))
	var input map[string]any
	_ = json.Unmarshal(data, &input)
	return input
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func HTTPClient(roundTrip func(*http.Request) (*http.Response, error)) *http.Client {
	return &http.Client{Transport: roundTripFunc(roundTrip)}
}

func OriginClient(server *httptest.Server) *http.Client {
	transport := server.Client().Transport
	return HTTPClient(func(r *http.Request) (*http.Response, error) {
		clone := r.Clone(r.Context())
		clone.Host, clone.URL.Host = r.URL.Host, server.Listener.Addr().String()
		return transport.RoundTrip(clone)
	})
}

func AssertOrigin(t *testing.T, request *http.Request, expected string) {
	t.Helper()
	if request.Host != expected {
		t.Errorf("request host = %q, want %q", request.Host, expected)
	}
}

func SessionResponse(resource, endpoint string) map[string]any {
	return map[string]any{
		"name": resource, "revision": "1",
		"endpoints":  []protocol.SessionEndpoint{{Name: "alpha", URL: endpoint}},
		"conditions": []map[string]any{{"type": "Ready", "status": "True", "reason": "Ready", "message": ""}},
	}
}

func MachineAuthServer(t *testing.T, tokenHandler http.HandlerFunc) *httptest.Server {
	t.Helper()
	var server *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
		AssertOrigin(t, r, strings.TrimPrefix(server.URL, "https://"))
		WriteJSON(w, protocol.Info{
			Installation: protocol.InstallationReference{Origin: server.URL, UID: "test-installation"}, Version: "test",
			OAuth: &protocol.OAuthInfo{Issuer: "https://identity.example/realm", AdminAudience: AdminAudience(server.URL), CLIClientID: "human-cli"},
		})
	})
	mux.HandleFunc("/realm/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		AssertOrigin(t, r, "identity.example")
		WriteJSON(w, map[string]any{"issuer": "https://identity.example/realm", "token_endpoint": "https://identity.example/token"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		AssertOrigin(t, r, "identity.example")
		tokenHandler(w, r)
	})
	server = httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	return server
}

func AdminAudience(origin string) string {
	audience, _ := protocol.HostOrigin(origin, protocol.AdminHost, "")
	return audience
}

type ObservedOutput struct {
	mu      sync.Mutex
	buffer  bytes.Buffer
	OnWrite func(string)
}

func (w *ObservedOutput) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buffer.Write(p)
	text := w.buffer.String()
	w.mu.Unlock()
	w.OnWrite(text)
	return n, err
}

func (w *ObservedOutput) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buffer.String()
}

func MountDeviceAuth(t *testing.T, mux *http.ServeMux, issuer func() string,
	check func(*http.Request), expiresIn, interval int64, tokenHandler http.HandlerFunc,
) {
	t.Helper()
	if check == nil {
		check = func(*http.Request) {}
	}
	mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
		check(r)
		WriteJSON(w, protocol.Info{
			Installation: protocol.InstallationReference{Origin: "https://" + r.Host, UID: "test-installation"}, Version: "test",
			OAuth: &protocol.OAuthInfo{Issuer: issuer(), AdminAudience: AdminAudience(strings.TrimSuffix(issuer(), "/")), CLIClientID: "cli-test"},
		})
	})
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		base := strings.TrimSuffix(issuer(), "/")
		WriteJSON(w, map[string]any{
			"issuer": issuer(), "token_endpoint": base + "/token-exchange",
			"device_authorization_endpoint": base + "/device-authorization", "revocation_endpoint": base + "/revoke",
		})
	})
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		check(r)
		if r.FormValue("client_id") != "cli-test" || r.FormValue("token_type_hint") != "refresh_token" || r.FormValue("token") == "" {
			t.Errorf("unexpected revocation form: %s", r.Form.Encode())
		}
	})
	mux.HandleFunc("/device-authorization", func(w http.ResponseWriter, r *http.Request) {
		check(r)
		if r.FormValue("client_id") != "cli-test" || r.Form.Has("resource") || r.FormValue("audience") != "" {
			t.Errorf("unexpected device request form: %s", r.Form.Encode())
		}
		WriteJSON(w, map[string]any{
			"device_code": "device-secret", "user_code": "ABCD-EFGH", "verification_uri": issuer() + "/activate",
			"expires_in": expiresIn, "interval": interval,
		})
	})
	mux.HandleFunc("/token-exchange", func(w http.ResponseWriter, r *http.Request) {
		check(r)
		valid := !r.Form.Has("resource")
		if r.FormValue("grant_type") == "refresh_token" {
			valid = len(r.Form["resource"]) == 1
		}
		if !valid || r.FormValue("audience") != "" {
			t.Errorf("unexpected token request target: %s", r.Form.Encode())
		}
		tokenHandler(w, r)
	})
}

func WriteJSON(w http.ResponseWriter, value any) {
	w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
	_ = json.NewEncoder(w).Encode(value)
}
