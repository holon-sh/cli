package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/protocol"
)

func TestLogin(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, bearer string
		down         bool
	}{
		{name: "identity provider", bearer: "Bearer access-secret"},
		{name: "identity provider unreachable at logout", bearer: "Bearer access-secret", down: true},
		{name: "authentication disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newRunHarness(t)
				var revoked []string
				var down atomic.Bool
				rotates, validUntil := 0, map[string]time.Time{}
				if tc.bearer == "" {
					h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
						writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: testOrigin, UID: "test-installation"}})
					})
				} else {
					h.onAuth = func(r *http.Request) {
						if r.URL.Path == "/revoke" {
							revoked = append(revoked, r.FormValue("token"))
						}
					}
					h.onToken = func(w http.ResponseWriter, r *http.Request) {
						res, access, expires := r.FormValue("resource"), "access-secret", 120
						if res == "" {
							clear(validUntil)
						} else {
							if r.FormValue("refresh_token") != fmt.Sprintf("refresh-%d", rotates) || time.Until(validUntil[res]) > accessSafety {
								t.Errorf("unexpected refresh for %s with %q (want refresh-%d)", res, r.FormValue("refresh_token"), rotates)
							}
							rotates++
							if res != adminAudience(testOrigin) {
								access, expires = res+strings.Repeat("=", 4<<10), 3600
							}
							validUntil[res] = time.Now().Add(time.Duration(expires) * time.Second)
						}
						writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": access, "refresh_token": fmt.Sprintf("refresh-%d", rotates), "expires_in": expires})
					}
				}
				var deletions atomic.Int32
				h.control.on(func(w http.ResponseWriter, r *http.Request) {
					deletions.Add(1)
					if got := r.Header.Get(protocol.HeaderAuthorization); got != tc.bearer {
						t.Errorf("authorization = %q, want %q", got, tc.bearer)
					}
					writeJSON(w, struct{}{})
				}, protocol.ToolDeleteValue)
				h.control.on(func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, map[string]any{"identity": map[string]any{"profile": map[string]any{"email": "dev@example.com"}}})
				}, protocol.ToolGetIdentity)
				base := httptest.NewTestServer(t, h.mux).Client()
				config := commandConfig{Auth: ClientConfig{ConfigDir: t.TempDir(), HTTPClient: httpClient(func(r *http.Request) (*http.Response, error) {
					if down.Load() {
						return nil, errors.New("unreachable")
					}
					return base.Transport.RoundTrip(r)
				})}}
				deleteCmd := []string{"config", "delete", "chat", "REGION", "--env", "prod"}
				var output, progress strings.Builder
				for _, args := range [][]string{{"login", testOrigin}, {"login"}, deleteCmd} {
					ok(t, executeCommand(t.Context(), args, &output, &progress, config))
				}
				if tc.bearer != "" && (!strings.Contains(progress.String(), "ABCD-EFGH") || !strings.Contains(progress.String(), "dev@example.com")) {
					t.Fatalf("login progress: %q", progress.String())
				}
				for _, secret := range []string{"access-secret", "device-secret", "refresh-0", fmt.Sprintf("refresh-%d", rotates)} {
					if strings.Contains(output.String()+progress.String(), secret) {
						t.Fatal("login exposed a credential")
					}
				}
				if tc.bearer != "" && !tc.down {
					session := must(protocol.SessionAudience(testOrigin, protocol.ModeDevelopment, "calm-fox-42"))(t)
					control := must(protocol.HostOrigin(testOrigin, protocol.DevHost, ""))(t)
					checkApp := func(ep, want string) {
						t.Helper()
						if tok := must(config.Auth.AppToken(t.Context(), ep))(t); strings.TrimRight(tok, "=") != want {
							t.Fatalf("%s: token=%.40q, want %q", ep, tok, want)
						}
					}
					checkApp("https://example.com/mcp/app", "")
					for _, ep := range []string{testOrigin + "/mcp/app", session + "/mcp", control + "/mcp", session + "/mcp", control + "/mcp", testOrigin + "/mcp/app"} {
						checkApp(ep, ep)
					}
					for i := range 20 {
						ep := fmt.Sprintf("%s/mcp/app-%02d", session, i)
						checkApp(ep, ep)
					}
					time.Sleep(100 * time.Second)
					ok(t, executeCommand(t.Context(), deleteCmd, nil, nil, config))
					checkApp(session+"/mcp/app-19", session+"/mcp/app-19")
					ok(t, executeCommand(t.Context(), deleteCmd, nil, nil, config))
				}
				down.Store(tc.down)
				if err := executeCommand(t.Context(), []string{"logout"}, nil, nil, config); tc.down != (err != nil) {
					t.Fatalf("logout error = %v, want error %v", err, tc.down)
				}
				down.Store(false)
				if tc.bearer != "" && !tc.down && !slices.Equal(revoked, []string{fmt.Sprintf("refresh-%d", rotates)}) {
					t.Fatalf("revoked tokens = %v", revoked)
				}
				deletions.Store(0)
				if err := executeCommand(t.Context(), deleteCmd, nil, nil, config); (err != nil) != (tc.bearer != "") || (deletions.Load() == 1) != (tc.bearer == "") {
					t.Fatalf("post-logout command: err=%v, deletions=%d", err, deletions.Load())
				}
				time.Sleep(defaultHTTPTimeout)
			})
		})
	}
}

func TestMachineCredentials(t *testing.T) {
	t.Setenv("HOLON_CLIENT_ID", "ci-deployer")
	t.Setenv("HOLON_CLIENT_SECRET", "ci-secret")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://github.example/token?v=1")
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr bool
	}{
		{"valid", 200, `{"access_token":"machine-token","token_type":"Bearer"}`, false},
		{"invalid secret", 401, `{"error":"invalid_client","error_description":"ci-secret"}`, true},
		{"invalid token", 200, `{"access_token":"invalid token ci-secret","token_type":"Bearer"}`, true},
		{"anonymous", 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mux := http.NewServeMux()
				mux.HandleFunc(protocol.APIPathInfo, func(w http.ResponseWriter, r *http.Request) {
					assertOrigin(t, r, "dev."+testHost)
					info := protocol.Info{Installation: protocol.InstallationReference{Origin: testOrigin, UID: "test-installation"}, Version: "test"}
					if tc.status != 0 {
						info.OAuth = &protocol.OAuthInfo{Issuer: "https://identity.example/realm", AdminAudience: adminAudience(testOrigin), CLIClientID: "human-cli"}
					}
					writeJSON(w, info)
				})
				mux.HandleFunc("/realm/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
					assertOrigin(t, r, "identity.example")
					writeJSON(w, map[string]any{"issuer": "https://identity.example/realm", "token_endpoint": "https://identity.example/token"})
				})
				mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
					assertOrigin(t, r, "identity.example")
					if id, secret, _ := r.BasicAuth(); id != "ci-deployer" || secret != "ci-secret" || r.PostFormValue("client_assertion") != "" || r.PostFormValue("scope") != "" {
						t.Error("incorrect machine token request")
					}
					w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				})
				called := false
				newControlFixtures(t, mux).on(func(w http.ResponseWriter, r *http.Request) {
					called = true
					if r.Header.Get(protocol.HeaderAuthorization) != "Bearer machine-token" {
						t.Error("machine token missing")
					}
					writeJSON(w, struct{}{})
				}, protocol.ToolDeleteValue)
				config := commandConfig{Auth: ClientConfig{Origin: testOrigin, HTTPClient: httptest.NewTestServer(t, mux).Client(), ConfigDir: t.TempDir()}}
				var output strings.Builder
				err := executeCommand(t.Context(), []string{"config", "delete", "chat", "REGION", "--env", "prod"}, &output, &output, config)
				if (err != nil) != tc.wantErr || called == tc.wantErr || strings.Contains(fmt.Sprint(err)+output.String(), "ci-secret") || strings.Contains(output.String(), "machine-token") {
					t.Fatalf("error = %v, called = %t, output = %q", err, called, output.String())
				}
				if executeCommand(t.Context(), []string{"logout"}, nil, nil, config) == nil {
					t.Fatal("machine logout succeeded")
				}
				if files, err := os.ReadDir(config.Auth.ConfigDir); err != nil || len(files) != 0 {
					t.Fatalf("machine authentication wrote local credentials: files=%v error=%v", files, err)
				}
			})
		})
	}
}

func TestCommandsSelectAnInstallation(t *testing.T) {
	project := map[string]string{manifestFileName: "origin: project.example\n" + alphaManifest, "other.yaml": "origin: https://other.example/\n" + alphaManifest}
	configDelete := []string{"config", "delete", "alpha", "REGION"}
	session, _ := protocol.SessionAudience("https://project.example", protocol.ModeDevelopment, "s1")
	const saved, none = `{"origin":"https://saved.example"}`, "none"
	for _, tc := range []struct {
		host, resource, contract, saved, info, moved string
		files                                        map[string]string
		args                                         []string
		env                                          map[string]string
	}{
		{args: configDelete, host: "dev.saved.example", info: `{"installation":{"origin":"https://other.example","uid":"installation"},"oauth":null}`},
		{args: configDelete, host: "saved.example", moved: "https://moved.example/"},
		{files: project, args: configDelete, host: "dev.project.example"},
		{files: project, args: []string{"deploy", "--file", "other.yaml"}, host: "dev.other.example"},
		{files: project, args: configDelete, env: map[string]string{"HOLON_ORIGIN": "https://env.example/"}, host: "dev.env.example"},
		{files: project, args: append(configDelete, "--origin", "flag.example"), env: map[string]string{"HOLON_ORIGIN": "env.example"}, host: "dev.flag.example"},
		{files: project, resource: session + "/mcp", host: "project.example"},
		{files: project, resource: "https://dev.project.example/mcp", host: "dev.project.example"},
		{contract: "alpha", host: "admin.saved.example"},
		{files: project, args: configDelete, env: map[string]string{"ACTIONS_ID_TOKEN_REQUEST_URL": "https://github.example/token?v=1"}, host: "dev.project.example"},
		{files: project, args: configDelete, env: map[string]string{"HOLON_CLIENT_ID": "ci", "HOLON_CLIENT_SECRET": "ci-secret"}},
		{files: project, args: configDelete, env: map[string]string{"HOLON_ID_TOKEN": "e30.e30.c2ln"}},
		{args: configDelete, env: map[string]string{"HOLON_CLIENT_ID": "ci-deployer"}},
		{args: configDelete, env: map[string]string{"HOLON_CLIENT_ID": "", "HOLON_CLIENT_SECRET": ""}},
		{files: map[string]string{manifestFileName: "origin: http://project.example\n" + alphaManifest}, args: configDelete},
		{args: append(configDelete, "--origin=")},
		{args: []string{"login", "https://one.example", "--origin", "https://two.example"}},
		{args: configDelete, saved: `{"origin":"acme.example/console"}`},
		{args: configDelete, saved: `{`},
		{args: configDelete, saved: none},
		{files: project, args: []string{"dev", "alpha", "missing"}},
		{files: project, args: []string{"dev", "--ttl", "24h"}},
		{files: project, args: []string{"dev", "--json"}},
		{files: project, args: []string{"dev", "--session", "cli-pr-42"}},
		{files: project, args: []string{"dev", "--detach", "--ttl", "0s"}},
		{files: project, args: []string{"dev", "--detach", "--ttl", "1.5s"}},
		{files: project, args: []string{"dev", "--detach", "--ttl", "192h"}},
		{files: project, args: []string{"dev", "--detach", "--session", ""}},
		{args: []string{"config", "set", "--env", "staging", "chat", "API_URL", "value"}},
		{args: []string{"config", "set", "--session", "production", "chat", "API_URL", "value"}},
		{args: []string{"config", "set", "chat", "not-valid", "value"}},
		{args: []string{"config", "set", "Chat", "API_URL", "value"}},
		{args: []string{"config", "list", ""}},
		{args: []string{"config", "list", "Invalid_App"}},
		{args: []string{"session", "delete", "production"}},
	} {
		t.Run(fmt.Sprint(tc.args, tc.env, tc.saved), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				t.Chdir(t.TempDir())
				testfiles.Write(t, ".", tc.files)
				for name, value := range tc.env {
					t.Setenv(name, value)
				}
				var contacted string
				config := commandConfig{Auth: ClientConfig{
					ConfigDir: t.TempDir(),
					HTTPClient: httpClient(func(r *http.Request) (*http.Response, error) {
						if r.URL.Path != protocol.APIPathInfo {
							t.Errorf("unexpected request %s past installation info", r.URL.Path)
						}
						contacted = r.URL.Host
						rec := httptest.NewRecorder()
						switch {
						case tc.info != "":
							_, _ = io.WriteString(rec, tc.info)
						case tc.moved != "":
							if strings.HasPrefix(r.URL.Host, "dev.") {
								http.NotFound(rec, r)
							} else {
								http.Redirect(rec, r, tc.moved, http.StatusPermanentRedirect)
							}
						default:
							return nil, errors.New("unreachable")
						}
						return rec.Result(), nil
					}),
				}}
				selection := cmp.Or(tc.saved, saved)
				if selection != none {
					testfiles.Write(t, config.Auth.ConfigDir, map[string]string{"config.json": selection})
				}
				var err error
				switch {
				case tc.resource != "":
					_, err = config.Auth.AppToken(t.Context(), tc.resource)
				case tc.contract != "":
					lookup, closeClient := config.Auth.AppContracts("")
					defer closeClient()
					_, err = lookup(t.Context(), tc.contract)
				default:
					err = executeCommand(t.Context(), tc.args, nil, nil, config)
				}
				if contacted != tc.host || err == nil || tc.moved != "" && !strings.Contains(err.Error(), strings.TrimSuffix(tc.moved, "/")) {
					t.Fatalf("contacted %q, err %v; want %q", contacted, err, tc.host)
				}
				if selection != none && testfiles.Read(t, config.Auth.ConfigDir, "config.json") != selection {
					t.Fatal("a command other than a completed login changed the selection")
				}
			})
		})
	}
}

func TestLogsPagination(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var all []protocol.LogRecord
		var requests []logsRequest
		pageSize := 2
		h := newRunHarness(t)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			var req logsRequest
			ok(t, json.NewDecoder(r.Body).Decode(&req))
			requests = append(requests, req)
			start, err := time.Parse(time.RFC3339Nano, req.Since)
			if err != nil {
				http.Error(w, "bad since", http.StatusBadRequest)
				return
			}
			var before time.Time
			if req.Before != "" {
				if before, err = time.Parse(time.RFC3339Nano, req.Before); err != nil || !before.After(start) {
					http.Error(w, "bad before", http.StatusBadRequest)
					return
				}
			}
			var matched []protocol.LogRecord
			for _, item := range all {
				rt, _ := time.Parse(time.RFC3339Nano, item.Time)
				if !rt.Before(start) && (before.IsZero() || rt.Before(before)) {
					matched = append(matched, item)
				}
			}
			if req.Limit < 0 || req.Limit > 1000 {
				http.Error(w, "bad limit", http.StatusBadRequest)
				return
			}
			page := slices.Clone(matched[max(0, len(matched)-min(pageSize, cmp.Or(req.Limit, 200))):])
			left := maxLogPageBytes
			for i, item := range slices.Backward(page) {
				if len(item.Body) >= left {
					page[i].Body, page = item.Body[len(item.Body)-left:], page[i:]
					break
				}
				left -= len(item.Body)
			}
			writeJSON(w, protocol.SessionLogs{Records: page})
		}, protocol.ToolGetLogs)
		h.start(t)
		now := time.Now().UTC().Truncate(time.Second)
		rec := func(offset time.Duration, body string) protocol.LogRecord {
			return protocol.LogRecord{Time: now.Add(offset).Format(time.RFC3339Nano), Severity: "INFO", App: "chat", Body: body}
		}
		all = []protocol.LogRecord{
			rec(-60*time.Minute, "at-start"), rec(-45*time.Minute, "tied-a"), rec(-45*time.Minute, "tied-b"),
			rec(-30*time.Minute, "mid"), rec(-10*time.Minute, "recent"), rec(-1*time.Minute, "newest"),
		}
		wantOrder := func(got string, lines ...string) {
			t.Helper()
			prev := -1
			for _, want := range lines {
				if idx := strings.Index(got, want); strings.Count(got, want) != 1 || idx <= prev {
					t.Fatalf("output = %q, want %q once in order", got, want)
				} else {
					prev = idx
				}
			}
		}

		cursor := now.Add(-30 * time.Minute).Format(time.RFC3339Nano)
		for _, tc := range []struct {
			args, want                       []string
			forbid, wantStderr, forbidStderr string
			minRequests                      int
		}{
			{[]string{"--since", "60m"}, []string{"at-start\n", "tied-a\n", "tied-b\n", "mid\n", "recent\n", "newest\n"}, "", "", "older logs exist", 4},
			{[]string{"--since", "60m", "--limit", strconv.Itoa(math.MaxInt)}, []string{"at-start\n", "tied-a\n", "tied-b\n", "mid\n", "recent\n", "newest\n"}, "", "", "logs", 4},
			{[]string{"--since", "60m", "--limit", "3"}, []string{"mid\n", "recent\n", "newest\n"}, "tied-b", "--since " + now.Add(-60*time.Minute).Format(time.RFC3339Nano) + " --before " + cursor, "", 2},
			{[]string{"--since", "60m", "--limit", "4"}, []string{"tied-b\n", "mid\n", "recent\n", "newest\n"}, "tied-a", "Increase --limit", "--before ", 2},
			{[]string{"--since", "60m", "--before", cursor}, []string{"at-start\n", "tied-a\n", "tied-b\n"}, "mid\n", "", "older logs exist", 2},
		} {
			requests = nil
			var out, stderr bytes.Buffer
			ok(t, executeCommand(t.Context(), append([]string{"logs", "chat", "--env", "prod"}, tc.args...), &out, &stderr, h.run))
			wantOrder(out.String(), tc.want...)
			if tc.forbid != "" && strings.Contains(out.String(), tc.forbid) ||
				tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) ||
				tc.forbidStderr != "" && strings.Contains(stderr.String(), tc.forbidStderr) ||
				len(requests) < tc.minRequests || slices.ContainsFunc(requests[1:], func(r logsRequest) bool { return r.Since != requests[0].Since }) {
				t.Fatalf("%v: out=%q stderr=%q requests=%+v", tc.args, out.String(), stderr.String(), requests)
			}
		}

		pageSize = 1000
		large := strings.Repeat("x", maxLogPageBytes/2)
		for _, tc := range []struct {
			name   string
			tied   []string
			notice bool
		}{
			{"a page holds every tied log", slices.Repeat([]string{"tied"}, 999), false},
			{"more tied logs than a page holds", slices.Repeat([]string{"tied"}, 1001), true},
			{"tied logs larger than a page", []string{large, large, large}, true},
		} {
			all = []protocol.LogRecord{rec(-10*time.Minute, "older")}
			for i, body := range tc.tied {
				all = append(all, rec(-5*time.Minute, body+strconv.Itoa(i)))
			}
			var out, stderr bytes.Buffer
			ok(t, executeCommand(t.Context(), []string{"logs", "chat", "--env", "prod", "--limit", "2000"}, &out, &stderr, h.run))
			if !strings.Contains(out.String(), "older\n") || strings.Contains(stderr.String(), "Logs may be missing at "+all[1].Time) != tc.notice {
				t.Fatalf("%s: read %d lines, stderr=%q", tc.name, strings.Count(out.String(), "\n"), stderr.String())
			}
		}

		long := strings.Repeat("x", maxLogPageBytes*5/8)
		late, live := rec(-2*time.Second, "late"), rec(0, "live")
		burst := slices.Repeat([]protocol.LogRecord{rec(-1*time.Second, "burst")}, maxLogPage-3)
		for i := range burst {
			burst[i].Body += strconv.Itoa(i)
		}
		for _, tc := range []struct {
			name           string
			before, arrive []protocol.LogRecord
			want           []string
		}{
			{
				"a late log at the first printed time", []protocol.LogRecord{rec(-4*time.Second, "omitted"), rec(-2*time.Second, "kept"), rec(-1*time.Second, "latest")},
				[]protocol.LogRecord{late, live},
				[]string{" kept\n", " latest\n", " late\n", " live\n"},
			},
			{
				"a printed log that comes back cut", []protocol.LogRecord{rec(-4*time.Second, "omitted"), rec(-2*time.Second, long+"kept"), rec(-1*time.Second, long+"latest")},
				[]protocol.LogRecord{late, live},
				[]string{"kept\n", "latest\n", " late\n", " live\n"},
			},
			{
				"a late log that ends like a printed one", []protocol.LogRecord{rec(-4*time.Second, "omitted"), rec(-2*time.Second, "too late"), rec(-1*time.Second, "latest")},
				append([]protocol.LogRecord{late, live}, burst...),
				[]string{" too late\n", " latest\n", "chat late\n", " live\n"},
			},
			{
				"a limit that splits one time", []protocol.LogRecord{rec(-2*time.Second, "omitted"), rec(-2*time.Second, "kept"), rec(-1*time.Second, "latest")},
				[]protocol.LogRecord{live},
				[]string{" kept\n", " latest\n", " live\n"},
			},
		} {
			all = tc.before
			ctx, cancel := context.WithCancel(t.Context())
			followed := &observedOutput{onWrite: func(text string) {
				if strings.Contains(text, "live") {
					cancel()
				} else if len(all) == len(tc.before) {
					all = slices.SortedStableFunc(slices.Values(slices.Concat(tc.before, tc.arrive)), func(a, b protocol.LogRecord) int { return strings.Compare(a.Time, b.Time) })
				}
			}}
			if err := executeCommand(ctx, []string{"logs", "chat", "--env", "prod", "--since", "60m", "--limit", "2", "-f"}, followed, nil, h.run); !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: follow = %v", tc.name, err)
			}
			wantOrder(followed.String(), tc.want...)
			if strings.Contains(followed.String(), "omitted") {
				t.Fatalf("%s: replayed omitted log: %q", tc.name, followed.String())
			}
		}

		for _, bad := range [][]string{{"logs", "--env", "prod", "--limit", "0"}, {"logs", "--env", "prod", "--before", "bad"}, {"logs", "--env", "prod", "--before", cursor, "-f"}} {
			if err := executeCommand(t.Context(), bad, nil, nil, h.run); err == nil {
				t.Fatalf("holon %v succeeded unexpectedly", bad)
			}
		}
	})
}

func TestAppCommands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const official, acme = protocol.MCPRegistryOrigin, "https://registry.acme.example"
		const traceback = "Tool 'boom' raised an unexpected exception\nTraceback (most recent call last):\nRuntimeError: boom"
		app := func(name string) protocol.App {
			return protocol.App{
				Name: name, Image: "registry.example/" + name + "@sha256:" + strings.Repeat("a", 64),
				Access: &protocol.AppAccess{Server: &protocol.AccessRule{}},
			}
		}
		called, inherited := app("chat"), app("weather")
		inherited.Inherited = true
		called.Access = &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{"other"}}}
		sessions := []protocol.SessionResponse{
			{Name: "s-one", Revision: "1", Apps: []protocol.App{app("chat"), app("other")}, Endpoints: []protocol.SessionEndpoint{{Name: "chat", URL: "https://s-one.example/chat/mcp"}}},
			{Name: "s-two", Revision: "1", Apps: []protocol.App{called, {Name: "draft", Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}, {Name: "hf", Inherited: true, Remote: &protocol.Remote{URL: "https://huggingface.co/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}, inherited}},
			{Name: "s-three", Revision: "1", Apps: []protocol.App{app("other"), {Name: "hf", Remote: &protocol.Remote{URL: "https://huggingface.co/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}, {Name: "storage", Remote: &protocol.Remote{URL: "https://{ACCOUNT}.blob.example/path?x=1"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
			{Name: "s-empty", Revision: "1", Apps: []protocol.App{}},
		}
		weather, demo, hosted, db := app("weather"), app("demo"), app("hosted"), app("db")
		weather.Bindings = []string{"db"}
		demo.Release, demo.Registries = &protocol.Release{Name: "com.example/demo", Version: "1.0.0"}, []string{acme}
		hosted.Access.Server.OAuth, hosted.Registries = &protocol.OAuthRequirement{Scopes: []string{"app:hosted:read"}}, []string{}
		db.Binding = true
		db.Access = &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}}
		production := protocol.SessionResponse{
			Name: protocol.ProductionName, Revision: "1", Apps: []protocol.App{weather, demo, hosted, db},
			Listings: []protocol.Listing{{App: "weather", Name: "com.example/weather", Version: "1.2.0", Registries: []string{official, acme}}},
		}
		h := newRunHarness(t)
		var updates []string
		var hookFailure string
		const exited = "chat exited with code 139 in session s-one 2 minutes ago."
		died := sessionCompute{Apps: []appCompute{{App: "chat", Notices: []notice{
			{Reason: "exit", LastAt: time.Now().Add(-2 * time.Minute).Format(time.RFC3339), Message: exited, Output: "Error: boom\n    at main (/app/index.js:5:11)"},
		}}}}
		h.control.on(func(w http.ResponseWriter, _ *http.Request) {
			items := []any{sessionAnswer{sessions[0], died}}
			for _, s := range sessions[1:] {
				items = append(items, s)
			}
			writeJSON(w, map[string]any{"items": items})
		}, protocol.ToolListSessions)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			var input protocol.GetSessionRequest
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				return
			}
			if input.Revision != "" {
				removed := protocol.SessionResponse{Name: input.Session, Revision: "3", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}}}
				if hookFailure != "" {
					removed.Operation = &protocol.LifecycleOperation{ID: "remove"}
					removed.Lifecycle = &protocol.LifecycleStatus{ID: "remove", Phase: protocol.PhaseFailed, Hook: "pre-delete", Message: hookFailure}
				}
				writeJSON(w, sessionAnswer{removed, died})
				return
			}
			for _, s := range append(sessions, production) {
				if s.Name == input.Session {
					writeJSON(w, sessionAnswer{s, died})
					return
				}
			}
			http.NotFound(w, r)
		}, protocol.ToolGetSession)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			updates = append(updates, "delete "+toolArgs(r)["session"].(string))
			writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
		}, protocol.ToolDeleteSession)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				Session, ExpectedRevision string
				Remove                    []string
				Desired                   struct{ Apps []map[string]json.RawMessage }
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.ExpectedRevision != "1" {
				t.Errorf("update = %+v, %v", input, err)
			}
			resp, update := protocol.SessionResponse{Name: input.Session, Revision: "2"}, input.Session+" remove="+strings.Join(input.Remove, ",")
			for _, app := range input.Desired.Apps {
				if app["image"] == nil && app["remote"] == nil {
					t.Errorf("updated app without its image: %s", app)
				}
				if app["registries"] == nil {
					resp.Listings = []protocol.Listing{{App: "demo", Name: "com.example/demo", Version: "1.0.0", Registries: []string{official}}}
				}
				delete(app, "image")
				fields, _ := json.Marshal(app)
				update += " " + string(fields)
			}
			updates = append(updates, update)
			writeJSON(w, resp)
		}, protocol.ToolUpdateSession)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			updates = append(updates, strings.TrimSuffix(r.Host, testHost)+" "+toolName(r)+" "+string(body))
			var input protocol.SetEgressRequest
			_ = json.Unmarshal(body, &input)
			writeJSON(w, protocol.EgressResponse{AppEgressPolicy: input.Policy, Revision: "1"})
		}, protocol.ToolSetValue, protocol.ToolDeleteValue, protocol.ToolGetEgress, protocol.ToolSetEgress)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			values := []protocol.ConfigValue{
				{Apps: []string{"chat", "orders"}, Kind: "config", Variable: "REGION", Value: new("us-east1"), UpdatedAt: "2026-12-01T10:00:00Z", UpdatedBy: "dev@example.com"},
				{Session: "s-one", Apps: []string{"chat"}, Kind: "config", Variable: "REGION", Value: new("us\teast1\x1b[31m"), UpdatedBy: "ops\tdev"},
				{Apps: []string{"chat"}, Kind: "secret", Variable: "API_KEY", Value: new("never-print-secret"), UpdatedBy: "ops@example.com"},
			}
			if strings.HasPrefix(r.Host, "admin.") {
				values = []protocol.ConfigValue{
					{Apps: []string{"chat"}, Kind: "config", Variable: "REGION", Value: new("us-west2")},
					{Apps: []string{"chat"}, Kind: "secret", Variable: "API_KEY", UpdatedBy: "admin@example.com"},
				}
			}
			writeJSON(w, protocol.ConfigValues{Values: values})
		}, protocol.ToolListValues)
		h.control.onMatch(map[string]string{"session": "production"}, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"records": []map[string]string{{"time": "2026-11-09T10:00:00.2Z", "app": "alpha", "body": traceback, "traceId": "aaaa"}}})
		}, protocol.ToolGetLogs)
		h.control.onMatch(map[string]string{"session": "s-three"}, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"records": []map[string]string{{"time": "2026-11-09T10:00:00.1Z", "app": "hf", "body": "s-three"}}})
		}, protocol.ToolGetLogs)
		h.start(t)
		now := time.Now().UTC()
		sessions[0].ExpiresAt = now.Add(8*time.Minute + 20*time.Second).Format(time.RFC3339)
		sessions[3].ExpiresAt = now.Add(23*time.Hour + 59*time.Minute).Format(time.RFC3339)
		local := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC).Local().Format("15:04:05")
		columnGap := regexp.MustCompile(` {2,}`)
		for _, tc := range []struct {
			args               []string
			stdin, hookFailure string
			updates, output    []string
			wantErr            bool
			errContains        []string
		}{
			{args: []string{"app", "list"}, output: []string{"SESSION ENV EXPIRES APP URL SOURCE ACCESS EGRESS RESTRICTED\n", "s-one dev 8m chat https://s-one.example/chat/mcp image registry.example/chat@", "s-one dev 8m other - ", "s-two dev - chat", "s-two dev - draft - source", "s-three dev - hf - remote huggingface.co public huggingface.co:443", "s-three dev - storage - remote {ACCOUNT}.blob.example public {ACCOUNT}.blob.example:443", "s-empty dev 23h59m -\n\n" + exited + "\n Error: boom\n at main (/app/index.js:5:11)\n"}},
			{args: []string{"access", "set", "chat", "oauth", "app:chat:read"}, wantErr: true, errContains: []string{"choose a development session with --session: s-one, s-two"}},
			{args: []string{"access", "set", "chat", "oauth", "app:chat:read", "--session", "s-one"}, updates: []string{`s-one remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]}}},"name":"chat"}`}},
			{args: []string{"access", "set", "chat", "oauth", "app:chat:read", "--session", "s-two"}, updates: []string{`s-two remove= {"access":{"server":{"oauth":{"scopes":["app:chat:read"]},"callers":["other"]}},"name":"chat"}`}},
			{args: []string{"access", "set", "hf", "oauth"}, updates: []string{`s-three remove= {"access":{"server":{"oauth":{}}},"name":"hf","remote":{"url":"https://huggingface.co/mcp"}}`}},
			{args: []string{"app", "remove", "chat"}, wantErr: true, errContains: []string{"choose a development session with --session: s-one, s-two"}},
			{args: []string{"app", "remove", "hf"}, updates: []string{"s-three remove=hf"}},
			{args: []string{"app", "remove", "weather"}, wantErr: true, errContains: []string{"app weather is not in any development session", "--env prod"}},
			{args: []string{"app", "remove", "weather", "--env", "prod"}, wantErr: true, errContains: []string{"--yes", "db"}},
			{args: []string{"app", "remove", "weather", "--env", "prod", "--yes"}, updates: []string{"production remove=weather"}, output: []string{"Removed weather from production."}},
			{args: []string{"app", "remove", "hosted", "--env", "prod", "-y"}, updates: []string{"production remove=hosted"}},
			{args: []string{"app", "remove", "chat", "--session", "s-two"}, hookFailure: "BackoffLimitExceeded", updates: []string{"s-two remove=chat"}, wantErr: true, errContains: []string{"pre-delete: BackoffLimitExceeded"}},
			{args: []string{"app", "get", "chat"}, wantErr: true, errContains: []string{"choose a development session with --session: s-one, s-two"}},
			{args: []string{"app", "get", "chat", "--session", "s-one"}, output: []string{"notices:\n - |-\n " + exited + "\n Error: boom\n at main (/app/index.js:5:11)\n"}},
			{args: []string{"app", "get", "hf"}, output: []string{"name: hf\n", "url: https://huggingface.co/mcp\n"}},
			{args: []string{"access", "set", "chat", "public", "--session", "s-one", "--callers", "finance,live"}, updates: []string{`s-one remove= {"access":{"server":{"callers":["finance","live"]}},"name":"chat"}`}},
			{args: []string{"access", "set", "chat", "public", "--session", "s-two", "--callers", ""}, updates: []string{`s-two remove= {"access":{"server":{"callers":[]}},"name":"chat"}`}},
			{args: []string{"access", "set", "chat", "oauth", "--session", "s-two", "--any-caller"}, updates: []string{`s-two remove= {"access":{"server":{"oauth":{}}},"name":"chat"}`}},
			{args: []string{"access", "set", "db", "public", "--env", "prod"}, wantErr: true, errContains: []string{"db is a binding and admits only the platform controller"}},
			{args: []string{"access", "delete", "db/bind", "--env", "prod"}, wantErr: true, errContains: []string{"db is a binding and admits only the platform controller"}},
			{args: []string{"app", "get", "missing"}, wantErr: true},
			{args: []string{"session", "delete", "s-one"}, updates: []string{"delete s-one"}},
			{args: []string{"session", "delete", "s-gone"}},
			{args: []string{"registries", "get", "weather"}, output: []string{"weather com.example/weather 1.2.0 " + official + "\n", "weather com.example/weather 1.2.0 " + acme + "\n"}},
			{args: []string{"registries", "get", "demo"}, output: []string{"demo - - -\n"}},
			{args: []string{"registries", "set", "demo", official, acme}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo","registries":["` + official + `","` + acme + `"]}`}},
			{args: []string{"registries", "set", "demo"}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo","registries":[]}`}},
			{args: []string{"registries", "delete", "demo"}, updates: []string{`production remove= {"access":{"server":{}},"name":"demo"}`}, output: []string{"demo com.example/demo 1.0.0 " + official + "\n"}},
			{args: []string{"registries", "set", "demo", "http://registry.acme.example"}, wantErr: true},
			{args: []string{"deploy", "hosted=https://mcp.example/mcp", "fresh=https://mcp.example/mcp"}, updates: []string{`production remove= {"access":{"server":{"oauth":{}}},"name":"fresh","remote":{"url":"https://mcp.example/mcp"}} {"access":{"server":{"oauth":{"scopes":["app:hosted:read"]}}},"name":"hosted","registries":[],"remote":{"url":"https://mcp.example/mcp"}}`}},
			{
				args:    []string{"config", "set", "alpha", "API_URL", "https://example.test"},
				updates: []string{`dev. set_value {"apps":["alpha"],"kind":"config","variable":"API_URL","value":"https://example.test"}`},
			},
			{
				args:    []string{"config", "delete", "alpha", "API_URL", "--env", "prod"},
				updates: []string{`admin. delete_value {"apps":["alpha"],"kind":"config","variable":"API_URL"}`},
			},
			{
				args:    []string{"egress", "set", "alpha", "api.example.com:443"},
				updates: []string{`admin. get_egress {"app":"alpha"}`, `admin. set_egress {"app":"alpha","expectedRevision":"1","policy":{"allow":[{"host":"api.example.com","ports":[443]}]}}`},
			},
			{
				args:    []string{"egress", "set", "alpha"},
				updates: []string{`admin. get_egress {"app":"alpha"}`, `admin. set_egress {"app":"alpha","expectedRevision":"1","policy":{"allow":[]}}`},
				output:  []string{"no egress"},
			},
			{
				args:    []string{"egress", "delete", "*"},
				updates: []string{`admin. get_egress {"app":"*"}`, `admin. set_egress {"app":"*","expectedRevision":"1","policy":{}}`},
				output:  []string{"none set"},
			},
			{
				args: []string{"secret", "set", "alpha", "API_KEY", "--session", "s-one"}, stdin: "piped-secret\n",
				updates: []string{`dev. set_value {"session":"s-one","apps":["alpha"],"kind":"secret","variable":"API_KEY","value":"piped-secret"}`},
			},
			{args: []string{"secret", "set", "alpha", "API_KEY"}, stdin: "\n", wantErr: true},
			{args: []string{"secret", "set", "alpha", "API_KEY"}, stdin: "sensitive\n\n", wantErr: true},
			{args: []string{"logs", "alpha", "--env", "prod"}, output: []string{local + " alpha " + traceback + " trace_id=aaaa\n"}},
			{args: []string{"logs"}, wantErr: true, errContains: []string{"s-one", "s-two"}},
			{args: []string{"app", "list", "--session", "s-two"}, output: []string{"s-two dev - draft - source public", "s-two prod - hf - remote huggingface.co public huggingface.co:443"}},
			{args: []string{"app", "list", "--env", "prod"}, output: []string{"production prod - weather - image registry.example/weather@"}},
		} {
			updates, hookFailure = nil, tc.hookFailure
			var out bytes.Buffer
			err := executeCommandWithInput(t.Context(), tc.args, strings.NewReader(tc.stdin), &out, nil, h.run)
			if (err != nil) != tc.wantErr || err != nil && strings.Contains(err.Error(), "sensitive") {
				t.Fatalf("holon %v: err=%v, want err=%t", tc.args, err, tc.wantErr)
			}
			for _, want := range tc.errContains {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("holon %v: err=%v, want %q", tc.args, err, want)
				}
			}
			if err != nil && out.Len() != 0 {
				t.Fatalf("holon %v failed after printing %q", tc.args, out.String())
			}
			if !slices.Equal(updates, tc.updates) {
				t.Fatalf("holon %v: updates=%q, want %q", tc.args, updates, tc.updates)
			}
			output := columnGap.ReplaceAllString(out.String(), " ")
			for _, want := range tc.output {
				if !strings.Contains(output, want) {
					t.Fatalf("holon %v: output=%q, want %q", tc.args, output, want)
				}
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		followed := &observedOutput{onWrite: func(string) { cancel() }}
		if err := executeCommand(ctx, []string{"logs", "hf", "-f"}, followed, nil, h.run); !errors.Is(err, context.Canceled) {
			t.Fatalf("follow = %v", err)
		}
		if want := local + "  hf s-three\n"; followed.String() != want {
			t.Fatalf("followed = %q, want %q", followed.String(), want)
		}
		const (
			configHeader = "SCOPE APP VARIABLE VALUE UPDATED UPDATED BY\n"
			secretHeader = "SCOPE APP VARIABLE UPDATED UPDATED BY\n"
		)
		for _, tc := range []struct{ args, want string }{
			{"config list", configHeader + "development chat,orders REGION us-east1 2026-12-01T10:00:00Z dev@example.com\ns-one chat REGION \"us\\teast1\\x1b[31m\" - \"ops\\tdev\"\n"},
			{"config list orders", configHeader + "development chat,orders REGION us-east1 2026-12-01T10:00:00Z dev@example.com\n"},
			{"config list --session s-one", configHeader + "s-one chat REGION \"us\\teast1\\x1b[31m\" - \"ops\\tdev\"\n"},
			{"config list --env prod", configHeader + "production chat REGION us-west2 - -\n"},
			{"secret list", secretHeader + "development chat API_KEY - ops@example.com\n"},
			{"secret list chat --env prod", secretHeader + "production chat API_KEY - admin@example.com\n"},
		} {
			var out bytes.Buffer
			ok(t, executeCommand(t.Context(), strings.Fields(tc.args), &out, nil, h.run))
			if got := columnGap.ReplaceAllString(out.String(), " "); got != tc.want {
				t.Fatalf("holon %s: got %q, want %q", tc.args, got, tc.want)
			}
		}
	})
}

func TestServerJSONSchema(t *testing.T) {
	generated := must(ServerJSONSchema())(t)
	var schema jsonschema.Schema
	ok(t, json.Unmarshal(generated, &schema))
	resolved := must(schema.Resolve(nil))(t)
	ok(t, resolved.Validate(map[string]any{"name": "io.github.acme/app", "version": "1.0.0"}))
	for _, tc := range []struct {
		holon string
		valid bool
	}{
		{`"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0"}},"egress":[{"host":"{API_HOST}","ports":[443]}]`, true},
		{`"requires":{"orders":{"name":"io.github.acme/orders","version":"1.0.0","mayAct":true}}`, true},
		{`"requires":{"orders":{"name":"io.github.acme/orders"}}`, false},
		{`"requires":{"orders":{"url":"https://orders.example/mcp"}}`, true},
		{`"requires":{"orders":{"mayAct":true}}`, true}, {`"requires":{"orders":{}}`, true},
		{`"requires":null`, true}, {`"requires":{},"egress":null`, false}, {`"requires":{},"unknown":true`, false},
		{`"requires":{},"reach":"person"`, true}, {`"requires":{},"reach":"everyone"`, false},
		{`"requires":{},"wellKnown":["oauth-protected-resource"]`, true}, {`"requires":{},"wellKnown":["oauth-protected-resource/mcp"]`, false},
		{`"requires":{},"bindings":["postgres"]`, true}, {`"requires":{},"bindings":["Bad_Name"]`, false},
		{`"requires":{},"bindings":["db","db"]`, false}, {`"binding":true`, true}, {`"binding":"yes"`, false},
	} {
		var value any
		ok(t, json.Unmarshal([]byte(`{"name":"io.github.acme/app","version":"1.0.0","packages":[],"_meta":{"other.publisher":{"custom":true},`+
			`"io.modelcontextprotocol.registry/publisher-provided":{"other.extension":{},"sh.holon":{`+tc.holon+`}}}}`), &value))
		if err := resolved.Validate(value); (err == nil) != tc.valid {
			t.Errorf("%s: valid=%t: %v", tc.holon, tc.valid, err)
		}
	}
	var projSchema jsonschema.Schema
	ok(t, json.Unmarshal(must(ProjectJSONSchema())(t), &projSchema))
	projResolved := must(projSchema.Resolve(nil))(t)
	for _, tc := range []struct {
		doc   string
		valid bool
	}{
		{`{"origin":"acme.holon.tools","apps":[{"name":"api","path":"./api"}]}`, true},
		{`{"origin":"acme.holon.tools"}`, true},
		{`{"apps":[{"path":"./api"}]}`, false},
		{`{"apps":null}`, false},
		{`{"apps":[{"name":"api","unknown":true}]}`, false},
		{`{"unknown":true}`, false},
	} {
		var value any
		ok(t, json.Unmarshal([]byte(tc.doc), &value))
		if err := projResolved.Validate(value); (err == nil) != tc.valid {
			t.Errorf("project %s: valid=%t: %v", tc.doc, tc.valid, err)
		}
	}
}

func TestEgressSummary(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
	}{
		{"https://{ACCOUNT}.blob.example:8443/path?x=1#frag", "{ACCOUNT}.blob.example:8443"},
		{"https://{ACCOUNT}.example:{PORT}/mcp", "{ACCOUNT}.example:{PORT}"},
		{"{BASE_URL}/mcp?next=https://other.example", "{BASE_URL}:443"},
		{"https://user:pass@{ACCOUNT}.example/mcp", "{ACCOUNT}.example:443"},
		{"https://[::1]/mcp", "[::1]:443"},
		{"https://[::1]:8443/mcp", "[::1]:8443"},
		{"https://api.example:/mcp", "api.example:443"},
		{"https://:/mcp", ""},
		{"", ""},
	} {
		if got := egressSummary(protocol.App{Remote: &protocol.Remote{URL: tc.raw}}); got != tc.want {
			t.Errorf("egressSummary(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestMemory(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var set []any
		h := newRunHarness(t)
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			assertOrigin(t, r, "dev."+testHost)
			set = append(set, toolArgs(r)["app"], toolArgs(r)["memory"])
			writeJSON(w, struct{}{})
		}, "set_app_memory")
		h.start(t)
		for _, tc := range []struct {
			args, out, err string
			set            []any
		}{
			{args: "set chat 1GiB", set: []any{"chat", "1Gi"}, out: "chat has 1GiB memory in every development session"},
			{args: "delete chat --env dev", set: []any{"chat", ""}, out: "chat has default memory"},
			{args: "set chat B", err: "the memory is empty"},
			{args: "set Chat! 1GiB", err: `invalid app name "Chat!"`},
			{args: "delete Chat!", err: `invalid app name "Chat!"`},
			{args: "set chat 3GiB --env prod", err: "--set apps.memory.chat=2Gi"},
			{args: "delete chat --env prod", err: "--set apps.memory.chat=2Gi"},
			{args: "set chat 1GiB --env staging", err: "--env must be dev or prod"},
		} {
			set = nil
			var out bytes.Buffer
			err := executeCommand(t.Context(), append([]string{"memory"}, strings.Fields(tc.args)...), &out, nil, h.run)
			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("memory %s: err = %v, want %q", tc.args, err, tc.err)
			}
			if !slices.Equal(set, tc.set) || !strings.Contains(out.String(), tc.out) {
				t.Errorf("memory %s: set %v, out %q", tc.args, set, out.String())
			}
		}
	})
}
