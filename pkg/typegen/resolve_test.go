package typegen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
)

type hostTransport map[string]http.RoundTripper

func (h hostTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if transport, ok := h[r.URL.Host]; ok {
		return transport.RoundTrip(r)
	}
	return nil, fmt.Errorf("unexpected request host: %s", r.URL.Host)
}

func liveServer(t *testing.T, name, version string, events bool) *httptest.Server {
	t.Helper()
	var options *mcp.ServerOptions
	if events {
		options = &mcp.ServerOptions{Capabilities: &mcp.ServerCapabilities{}}
		options.Capabilities.AddExtension(eventsExtension, nil)
	}
	server := mcp.NewServer(&mcp.Implementation{Name: name, Version: version, Description: name}, options)
	if options != nil {
		pages := map[string]*listEventsResult{
			"":  {Events: []Event{{Name: "order.shipped", Input: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`), Payload: json.RawMessage(`{"type":"string"}`)}}, NextCursor: "2"},
			"2": {Events: []Event{{Name: "order.opened", Input: json.RawMessage(`{"type":"object"}`), Payload: json.RawMessage(`{}`)}}},
		}
		if err := mcp.AddReceivingCustomMethod(server, "events/list", func(_ context.Context, _ *mcp.ServerSession, params *listEventsParams) (*listEventsResult, error) {
			return pages[params.Cursor], nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`)
	server.AddTool(&mcp.Tool{Name: "read", InputSchema: schema, OutputSchema: schema}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		t.Error("contract discovery executed a tool")
		return &mcp.CallToolResult{}, nil
	})
	for _, r := range []*mcp.Resource{{URI: "orders://typed", Name: "typed", Meta: mcp.Meta{"sh.holon/outputSchema": map[string]any{"type": "string"}}}, {URI: "orders://untyped", Name: "untyped"}} {
		server.AddResource(r, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			t.Error("contract discovery read a resource")
			return &mcp.ReadResourceResult{}, nil
		})
	}
	s := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(s.Close)
	return s
}

func liveServerBehind(t *testing.T, check func(authorization string) bool) *httptest.Server {
	t.Helper()
	live := liveServer(t, "orders", "99", true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch auth := r.Header.Get("Authorization"); {
		case check(auth):
			live.Config.Handler.ServeHTTP(w, r)
		case r.Header.Get("Mcp-Method") == "":
			http.Error(w, "bad request", http.StatusBadRequest)
		case auth == "":
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		default:
			http.Error(w, "forbidden", http.StatusForbidden)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func tokenlessServer(t *testing.T) *httptest.Server {
	t.Helper()
	return liveServerBehind(t, func(auth string) bool {
		if auth != "" {
			t.Errorf("received %q", auth)
		}
		return true
	})
}

func TestEndpointToken(t *testing.T) {
	endpoint := liveServerBehind(t, func(auth string) bool { return auth == "Bearer good-value" }).URL + "/mcp/orders"
	for _, test := range []struct {
		name, alias, env, signedIn, want string
		signInErr                        error
	}{
		{"refused", "my-docs", "MY_DOCS_MCP_TOKEN=bad-value", "good-value", "HTTP 403; the token came from MY_DOCS_MCP_TOKEN", nil},
		{"missing", "docs", "OTHER_MCP_TOKEN=good-value", "", "HTTP 401; if it needs a token, set DOCS_MCP_TOKEN", nil},
		{"no alias", "", "DOCS_MCP_TOKEN=good-value", "", "HTTP 401; if it needs a token, write ALIAS=URL and set ALIAS_MCP_TOKEN", nil},
		{"signed in", "", "", "good-value", "", nil},
		{"signed in and refused", "", "", "bad-value", "HTTP 403; the token came from signing in", nil},
		{"signed out", "", "", "", "not signed in", errors.New("not signed in")},
	} {
		t.Run(test.name, func(t *testing.T) {
			signedIn := false
			signIn := func(_ context.Context, resource string) (string, error) {
				if signedIn || resource != endpoint {
					t.Errorf("signed in again or for %s", resource)
				}
				signedIn = true
				return test.signedIn, test.signInErr
			}
			doc, err := ResolveDocument(t.Context(), Source{Alias: test.alias, Server: Endpoint(endpoint)}, Options{Env: []string{test.env}, SignIn: signIn})
			if test.want != "" {
				assertErr(t, err, test.want)
				if strings.Contains(err.Error(), "-value") {
					t.Fatalf("leaked token in %v", err)
				}
			} else if err != nil || len(doc.Schema.Tools) != 1 {
				t.Fatalf("ResolveDocument = %+v, %v", doc, err)
			}
		})
	}
	server := liveServerBehind(t, func(auth string) bool { return auth == "Bearer good-value" })
	consumer := func(alias string) Consumer {
		return Consumer{Name: alias, Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: alias, Server: Endpoint(server.URL)}}}
	}
	_, err := Prepare(t.Context(), []Consumer{consumer("signed"), consumer("unsigned")}, Options{Env: []string{"SIGNED_MCP_TOKEN=good-value"}})
	assertErr(t, err, "set UNSIGNED_MCP_TOKEN")

	other := tokenlessServer(t).URL
	named := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("named origin received %q", r.Header.Get("Authorization"))
		}
		http.Redirect(w, r, other, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(named.Close)
	t.Setenv("DOCS_MCP_TOKEN", "secret")
	_, err = ResolveDocument(t.Context(), Source{Alias: "docs", Server: Endpoint(named.URL)}, Options{HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}})
	noErr(t, err)
}

func TestRegistrySourceResolution(t *testing.T) {
	identity := Identity{Name: "example.com/orders", Version: "1.0.0"}
	live := tokenlessServer(t)
	var record string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/v0.1/servers/example.com%2Forders/versions/1.0.0" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"server":` + record + `}`))
	}))
	t.Cleanup(server.Close)
	base := `{"name":"example.com/orders","version":"1.0.0","description":"Orders"`
	remote := `,"remotes":[{"type":"streamable-http","url":"` + live.URL + `"}]`
	oci := `,"packages":[{"registryType":"oci","identifier":"images.example/orders:1.0.0"}]`
	wrongIdentity := ordersMetadata()
	wrongIdentity.Identity.Name = "example.com/other"
	docker := filepath.Join(t.TempDir(), ".docker")
	put(t, docker, "config.json", `{"auths":{"images.example":{"auth":"`+base64.StdEncoding.EncodeToString([]byte("user:secret"))+`"}}}`)
	original := append([]byte(" "), mustJSON(t, ordersMetadata())...)
	for _, test := range []struct {
		name, record, tool string
		image              *http.Client
		env                []string
	}{
		{"oci before remote", base + oci + remote + `}`, "lookup", nil, nil},
		{"docker config creds", base + oci + `}`, "lookup", imageClient(t, ordersMetadata(), true, false), []string{"DOCKER_CONFIG=" + docker}},
		{"HOME creds", base + oci + `}`, "lookup", imageClient(t, ordersMetadata(), true, false), []string{"HOME=" + filepath.Dir(docker), "DOCKER_CONFIG="}},
		{"oci fallback to remote", base + oci + remote + `}`, "read", imageClient(t, nil, false, false), nil},
		{"oci identity mismatch", base + oci + `}`, "", imageClient(t, wrongIdentity, false, false), nil},
		{"corrupt oci blob", base + oci + `}`, "", imageClient(t, ordersMetadata(), false, true), nil},
		{"oci error propagates", base + `,"packages":[{"registryType":"oci","identifier":"orders:1.0.0"},{"registryType":"oci","identifier":"images.example/orders:1.0.0"}]` + remote + `}`, "", nil, nil},
		{"neither", base + `,"packages":[{"registryType":"npm","identifier":"orders"}]}`, "", nil, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			record = test.record
			img := test.image
			if img == nil {
				img = imageClient(t, ordersMetadata(), false, false)
			}
			client := &http.Client{Transport: hostTransport{
				strings.TrimPrefix(server.URL, "https://"): server.Client().Transport,
				strings.TrimPrefix(live.URL, "http://"):    http.DefaultTransport,
				"images.example":                           img.Transport,
			}}
			ref := protocol.RegistryRef{Name: identity.Name, Version: identity.Version, Registry: server.URL}
			c := Consumer{Name: "caller", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Alias: "orders", Server: Registry(ref)}}}
			prepared, err := Prepare(t.Context(), []Consumer{c}, Options{HTTPClient: client, Env: append([]string{"DOCKER_CONFIG=" + t.TempDir(), "ORDERS_MCP_TOKEN=secret"}, test.env...)})
			if test.tool == "" {
				if err == nil {
					t.Fatal("Prepare resolved the source")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			refDigest := prepared.Metadata()["caller"].Requires["orders"]
			doc := prepared.Documents()[refDigest]
			if doc == nil || doc.Identity != identity || len(doc.Schema.Tools) != 1 || doc.Schema.Tools[0].Name != test.tool {
				t.Fatalf("Prepare pinned %s as %+v", refDigest, doc)
			}
			if test.tool == "lookup" && (refDigest != digest.FromBytes(original).String() || !bytes.Equal(doc.Data, original)) {
				t.Fatal("dependency was not pinned to the registry's blob bytes")
			}
		})
	}
}

func TestEndpointSourcesAreNamedByTheServer(t *testing.T) {
	live := liveServer(t, "Orders Live", "99", true)
	meta, err := ResolveDocument(t.Context(), Source{Server: Endpoint(live.URL)}, Options{HTTPClient: live.Client()})
	noErr(t, err)
	if meta.Identity != (Identity{Name: "Orders Live", Version: "99"}) {
		t.Fatalf("live contract = %+v", meta)
	}
	bareServer := liveServer(t, "bare", "", false)
	bare, err := ResolveDocument(t.Context(), Source{Server: Endpoint(bareServer.URL)}, Options{HTTPClient: bareServer.Client()})
	noErr(t, err)
	if bare.Identity != (Identity{Name: "bare", Version: "0.0.0"}) {
		t.Fatalf("unversioned contract = %+v", bare)
	}
	outputs := map[string]string{}
	for _, r := range meta.Schema.Resources {
		outputs[r.URI] = string(r.Output)
	}
	if outputs["orders://typed"] != `{"type":"string"}` || outputs["orders://untyped"] != `{}` {
		t.Fatalf("resource schemas: %v", outputs)
	}
	if want := `[{"name":"order.opened","inputSchema":{"type":"object"},"payloadSchema":{}},{"name":"order.shipped","inputSchema":{"type":"object","properties":{"id":{"type":"string"}}},"payloadSchema":{"type":"string"}}]`; string(mustJSON(t, meta.Schema.Events)) != want || bare.Schema.Events != nil {
		t.Fatalf("events = %s, bare = %v", mustJSON(t, meta.Schema.Events), bare.Schema.Events)
	}
	prepared, err := Prepare(t.Context(), []Consumer{{Name: "app", Dir: t.TempDir(), Targets: []string{TargetPy}, Sources: []Source{{Server: Endpoint(live.URL)}}}}, Options{HTTPClient: live.Client()})
	noErr(t, err)
	if ref := prepared.Metadata()["app"].Requires["orders-live"]; prepared.Documents()[ref] == nil {
		t.Fatalf("alias not derived from serverInfo: %+v", prepared.Metadata()["app"].Requires)
	}
}
