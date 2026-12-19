package installation

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/protocol"
)

func assertSavedOrigin(t *testing.T, dir, want string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if want = fmt.Sprintf(`{"origin":%q}`, want); err != nil || string(data) != want {
		t.Fatalf("saved client configuration = %s, %v; want %s", data, err, want)
	}
}

func TestCommandsSelectAnInstallation(t *testing.T) {
	project := map[string]string{manifestFileName: "origin: project.example\n" + alphaManifest, "other.yaml": "origin: https://other.example/\n" + alphaManifest}
	configDelete := []string{"config", "delete", "alpha", "REGION"}
	session, _ := protocol.SessionAudience("https://project.example", protocol.ModeDevelopment, "s1")
	const saved, none = `{"origin":"https://saved.example"}`, "none"
	for _, tc := range []struct {
		host, err, resource, saved, info, moved string
		files                                   map[string]string
		args, env                               []string
	}{
		{args: configDelete, host: "saved.example", info: `{"installation":{"origin":"https://other.example","uid":"installation"},"oauth":null}`, err: "malformed response"},
		{args: configDelete, host: "saved.example", moved: "https://moved.example/", err: "this installation moved to https://moved.example; run holon login https://moved.example"},
		{files: project, args: configDelete, host: "project.example"},
		{files: project, args: []string{"deploy", "--file", "other.yaml"}, host: "other.example"},
		{files: project, args: configDelete, env: []string{"HOLON_ORIGIN=https://env.example/"}, host: "env.example"},
		{files: project, args: append(configDelete, "--origin", "flag.example"), env: []string{"HOLON_ORIGIN=env.example"}, host: "flag.example"},
		{files: project, resource: session + "/mcp", host: "project.example"},
		{files: project, args: configDelete, env: []string{"ACTIONS_ID_TOKEN_REQUEST_URL=https://github.example/token?v=1"}, host: "project.example"},
		{files: project, args: configDelete, env: []string{"HOLON_CLIENT_ID=ci", "HOLON_CLIENT_SECRET=ci-secret"}, err: "set HOLON_ORIGIN"},
		{files: project, args: configDelete, env: []string{"HOLON_ID_TOKEN=e30.e30.c2ln"}, err: "set HOLON_ORIGIN"},
		{args: configDelete, env: []string{"HOLON_CLIENT_ID=ci-deployer"}, err: "requires HOLON_CLIENT_ID and HOLON_CLIENT_SECRET together"},
		{args: configDelete, env: []string{"HOLON_CLIENT_ID=", "HOLON_CLIENT_SECRET="}, err: "requires HOLON_CLIENT_ID and HOLON_CLIENT_SECRET together"},
		{files: map[string]string{manifestFileName: "origin: http://project.example\n" + alphaManifest}, args: configDelete, err: `holon.yaml: origin "http://project.example" is invalid`},
		{args: append(configDelete, "--origin="), err: `origin "" is invalid`},
		{args: []string{"login", "http://acme.example"}, err: `origin "http://acme.example" is invalid: expected HOST[:PORT] or https://HOST[:PORT]`},
		{args: []string{"login", "https://one.example", "--origin", "https://two.example"}, err: "cannot be combined"},
		{args: configDelete, saved: `{"origin":"acme.example/console"}`, err: `origin "acme.example/console" is invalid`},
		{args: configDelete, saved: `{`, err: "read Holon configuration"},
		{args: configDelete, saved: none, err: "no Holon installation selected"},
		{args: configDelete, saved: `{"origin":""}`, err: "no Holon installation selected"},
		{files: project, args: []string{"dev", "alpha", "missing"}, err: `unknown app "missing"`},
		{files: project, args: []string{"dev", "--ttl", "24h"}, err: "--ttl requires --detach"},
		{files: project, args: []string{"dev", "--json"}, err: "--json requires --detach"},
		{files: project, args: []string{"dev", "--session", "cli-pr-42"}, err: "--session requires --detach"},
		{files: project, args: []string{"dev", "--detach", "--ttl", "0s"}, err: "whole seconds"},
		{files: project, args: []string{"dev", "--detach", "--ttl", "1.5s"}, err: "whole seconds"},
		{files: project, args: []string{"dev", "--detach", "--ttl", "192h"}, err: "whole seconds"},
		{files: project, args: []string{"dev", "--detach", "--session", ""}, err: `invalid session name ""`},
		{args: []string{"config", "set", "--env", "staging", "chat", "API_URL", "value"}, err: "--env must be dev or prod"},
		{args: []string{"config", "set", "--session", "production", "chat", "API_URL", "value"}, err: "--session requires a development session"},
		{args: []string{"config", "set", "chat", "not-valid", "value"}, err: `invalid variable name "not-valid"`},
		{args: []string{"config", "set", "Chat", "API_URL", "value"}, err: `invalid app name "Chat"`},
		{args: []string{"session", "delete", "production"}, err: `invalid session name "production"`},
	} {
		t.Run(fmt.Sprint(tc.args, tc.env, tc.saved), func(t *testing.T) {
			t.Chdir(t.TempDir())
			testfiles.Write(t, ".", tc.files)
			var contacted string
			config := commandConfig{Auth: ClientConfig{
				Env: tc.env, ConfigDir: t.TempDir(),
				HTTPClient: installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
					contacted = r.URL.Host
					response := httptest.NewRecorder()
					switch {
					case tc.info != "":
						_, _ = io.WriteString(response, tc.info)
					case tc.moved != "":
						http.Redirect(response, r, tc.moved, http.StatusPermanentRedirect)
					default:
						return nil, errors.New("unreachable")
					}
					return response.Result(), nil
				}),
			}}
			selection := cmp.Or(tc.saved, saved)
			if selection != none {
				testfiles.Write(t, config.Auth.ConfigDir, map[string]string{"config.json": selection})
			}
			var err error
			if tc.resource != "" {
				_, err = config.Auth.AppToken(t.Context(), tc.resource)
			} else {
				err = executeCommand(t.Context(), tc.args, nil, nil, config)
			}
			if contacted != tc.host || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
				t.Fatalf("contacted %q, err %v; want %q, %q", contacted, err, tc.host, tc.err)
			}
			if selection != none && testfiles.Read(t, config.Auth.ConfigDir, "config.json") != selection {
				t.Fatal("a command other than a completed login changed the selection")
			}
		})
	}
}
