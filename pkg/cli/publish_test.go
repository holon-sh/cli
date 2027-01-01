package cli

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const (
	postgresSettings = `[
		{"name": "DATABASE_HOST", "description": "The Postgres server's host.", "isRequired": true},
		{"name": "DATABASE_URL", "description": "The URL of an admin login with CREATEDB and CREATEROLE, including its sslmode.", "isRequired": true, "isSecret": true},
		{"name": "DEVELOPMENT_DATABASE_HOST", "description": "The host of the server for development sessions, the same as DATABASE_HOST when there is one server.", "isRequired": true},
		{"name": "DEVELOPMENT_DATABASE_URL", "description": "The URL of an admin login of the second server.", "isSecret": true},
		{"name": "DATABASE_CONNECTION_LIMIT", "description": "Maximum concurrent Postgres connections per bound app role, capped at half the server's unreserved connections.", "default": "30"}
	]`
	postgresEgress = `[
		{"host": "{DATABASE_HOST}", "ports": [5432, 6432]},
		{"host": "{DEVELOPMENT_DATABASE_HOST}", "ports": [5432, 6432]}
	]`
	postgresDeclared = `{"settings": ` + postgresSettings + `, "egress": ` + postgresEgress + `}`
	postgresServer   = `{
		"$schema": "https://static.modelcontextprotocol.io/schemas/2025-12-11/server.schema.json",
		"name": "io.github.holon-sh/postgres",
		"title": "Postgres",
		"description": "Give each Holon app its own Postgres database.",
		"version": "0.9.0",
		"_meta": {"io.modelcontextprotocol.registry/publisher-provided": {"sh.holon": {"egress": ` + postgresEgress + `}}},
		"packages": [{
			"registryType": "oci",
			"identifier": "IMAGE",
			"transport": {"type": "streamable-http", "url": "http://localhost:3000/mcp"},
			"environmentVariables": ` + postgresSettings + `
		}]
	}`
)

// described is a server.json with members that Holon does not read.
var described = strings.NewReplacer(`"version": "0.9.0",`, `"version": "0.9.0", "repository": {"url": "https://github.com/holon-sh/postgres", "source": "github", "subfolder": "app"},`,
	`"registryType": "oci",`, `"registryType": "oci", "runtimeHint": "docker",`, `"default": "30"`, `"default": "30", "format": "number"`).Replace(postgresServer)

type stored struct {
	mediaType string
	data      []byte
}

// imageRegistry has images.example answer as an image registry with one image, and returns the image and all it holds.
func imageRegistry(t *testing.T) (image string, held map[string]stored) {
	t.Helper()
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	index := []byte(`{"schemaVersion":2,"manifests":[]}`)
	built := digest.FromBytes(index).String()
	held = map[string]stored{built: {ocispec.MediaTypeImageIndex, index}}
	registry := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		item, found := held[path.Base(r.URL.Path)]
		switch {
		case r.Method == http.MethodPost:
			w.Header().Set("Location", r.URL.Path+"upload")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodPut:
			data, _ := io.ReadAll(r.Body)
			held[digest.FromBytes(data).String()] = stored{r.Header.Get("Content-Type"), data}
			w.WriteHeader(http.StatusCreated)
		case found:
			w.Header().Set("Content-Type", item.mediaType)
			w.Header().Set("Docker-Content-Digest", path.Base(r.URL.Path))
			_, _ = w.Write(item.data)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	network := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = network })
	http.DefaultTransport = clientutil.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "images.example" {
			return network.RoundTrip(r)
		}
		recorder := httptest.NewRecorder()
		registry.ServeHTTP(recorder, r)
		response := recorder.Result()
		response.Request, response.ContentLength = r, int64(recorder.Body.Len())
		return response, nil
	})
	return "images.example/postgres/app@" + built, held
}

func TestPublish(t *testing.T) {
	for _, tc := range []struct {
		name, declared, serverJSON, private, remote, refusal, moved, token, server, wantErr string
		outside, stored                                                                     bool
	}{
		{name: "an app in a public repository", declared: postgresDeclared, private: "false", stored: true},
		{name: "an app in a private repository", declared: postgresDeclared, private: "true", stored: true},
		{name: "an app that is deployed, in a repository that may be private", declared: postgresDeclared, remote: "https://postgres.example/mcp/postgres", stored: true},
		{name: "an app with a server.json", serverJSON: described, private: "false", stored: true},
		{name: "an app with a server.json that declares itself too", serverJSON: described, declared: `{}`, wantErr: "both declare the app"},
		{name: "a server.json with a limit that Holon does not know", serverJSON: strings.Replace(described, "egress", "egres", 1), wantErr: "egres"},
		{name: "a server.json without an image", serverJSON: strings.Replace(described, `"oci"`, `"pypi"`, 1), wantErr: "server.json must have one oci package"},
		{name: "a remote beside a server.json", serverJSON: described, remote: "https://postgres.example/mcp/postgres", wantErr: "leave out --remote"},
		{name: "a remote that is not public", declared: `{}`, remote: "http://127.0.0.1:3000/mcp", wantErr: "must be an HTTPS URL"},
		{name: "a version that the registry has", declared: `{}`, refusal: "cannot publish duplicate version", stored: true, wantErr: "HTTP 400: cannot publish duplicate version"},
		{name: "a registry that sends the sign-in elsewhere", declared: `{}`, moved: "/v0/auth/github-oidc", stored: true, wantErr: "HTTP 307"},
		{name: "a registry that sends the server.json elsewhere", declared: `{}`, moved: "/v0/publish", stored: true, wantErr: "HTTP 307"},
		{name: "a registry that signs in without a token", declared: `{}`, token: `{}`, stored: true, wantErr: "answered the sign-in without a registry_token"},
		{name: "a server whose name has no namespace", server: "postgres", wantErr: "declare the server's name, version and description"},
		{name: "outside GitHub Actions", declared: `{}`, outside: true, stored: true, wantErr: "id-token: write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			image, held := imageRegistry(t)
			var published []byte
			mux := http.NewServeMux()
			elsewhere := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				t.Errorf("another server got %q with the token %q", body, r.Header.Get("Authorization"))
			}))
			t.Cleanup(elsewhere.Close)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.moved {
					http.Redirect(w, r, elsewhere.URL, http.StatusTemporaryRedirect)
					return
				}
				mux.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			mux.HandleFunc("GET /github", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer runner" {
					fmt.Fprintf(w, `{"value":"job for %s"}`, r.URL.Query().Get("audience"))
				}
			})
			mux.HandleFunc("POST /v0/auth/github-oidc", func(w http.ResponseWriter, r *http.Request) {
				if body, _ := io.ReadAll(r.Body); string(body) == `{"oidc_token":"job for `+server.URL+`"}` {
					_, _ = io.WriteString(w, cmp.Or(tc.token, `{"registry_token":"publisher"}`))
				}
			})
			mux.HandleFunc("POST /v0/publish", func(w http.ResponseWriter, r *http.Request) {
				if tc.refusal != "" || r.Header.Get("Authorization") != "Bearer publisher" {
					http.Error(w, tc.refusal, http.StatusBadRequest)
					return
				}
				published, _ = io.ReadAll(r.Body)
				_, _ = w.Write(published)
			})
			t.Chdir(t.TempDir())
			info, capabilities, listed := &mcp.Implementation{Name: cmp.Or(tc.server, "io.github.holon-sh/postgres"), Title: "Postgres", Description: "Give each Holon app its own Postgres database.", Version: "0.9.0"}, &mcp.ServerCapabilities{}, postgresServer
			if tc.serverJSON != "" {
				testfiles.Write(t, ".", map[string]string{"server.json": tc.serverJSON})
				info, listed = &mcp.Implementation{Name: "postgres", Version: "1"}, described
			}
			if tc.declared != "" {
				capabilities.Extensions = map[string]any{"sh.holon/app": json.RawMessage(tc.declared)}
			}
			app := mcp.NewServer(info, &mcp.ServerOptions{Capabilities: capabilities})
			app.AddTool(&mcp.Tool{Name: "bind", InputSchema: json.RawMessage(`{"type":"object"}`)}, nil)
			mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return app }, nil))
			t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "runner")
			t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", map[bool]string{false: server.URL + "/github?v=1"}[tc.outside])
			event := filepath.Join(t.TempDir(), "event.json")
			testfiles.OK(t, os.WriteFile(event, []byte(`{"repository":{"html_url":"https://github.com/holon-sh/postgres","private":`+cmp.Or(tc.private, "null")+`}}`), 0o644))
			t.Setenv("GITHUB_EVENT_PATH", event)

			_, _, err := execute(t.Context(), strings.NewReader(""), "publish", image, server.URL+"/mcp", "--registry", server.URL, "--remote", tc.remote)
			if stored := len(held) > 1; stored != tc.stored {
				t.Errorf("stored a contract with the image = %t, want %t", stored, tc.stored)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || published != nil {
					t.Fatalf("published %q: %v, want %q", published, err, tc.wantErr)
				}
				return
			}
			testfiles.OK(t, err)
			var packages struct{ Packages []struct{ Identifier string } }
			testfiles.OK(t, json.Unmarshal(published, &packages))
			pinned := packages.Packages[0].Identifier
			_, _, contract, err := typegen.ImageDocument(t.Context(), pinned, nil)
			if testfiles.OK(t, err); contract == nil || contract.Identity.String() != "io.github.holon-sh/postgres@0.9.0" || contract.Schema.Tools[0].Name != "bind" {
				t.Errorf("%s has the contract %+v", pinned, contract)
			}
			var got, want map[string]any
			testfiles.OK(t, json.Unmarshal(published, &got))
			testfiles.OK(t, json.Unmarshal([]byte(strings.Replace(listed, "IMAGE", pinned, 1)), &want))
			if tc.private == "false" && tc.serverJSON == "" {
				want["repository"] = map[string]any{"url": "https://github.com/holon-sh/postgres", "source": "github"}
			}
			if tc.remote != "" {
				want["remotes"] = []any{map[string]any{"type": "streamable-http", "url": tc.remote}}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("published %v, want %v", got, want)
			}
		})
	}
}
