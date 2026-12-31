package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

func TestRunPreparationFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, command, pkg, prefix, edit, failure, want string
		files                                           map[string]string
		result                                          *runtimecontract.BuildResult
		wantBuilds, starts                              bool
	}{
		{name: "start script", command: "dev", pkg: `{"private":true,"main":"index.js"}`},
		{name: "registry off", command: "deploy", prefix: "registry.example/apps", want: "this installation keeps its images in another"},
		{name: "registry off in dev", command: "dev", prefix: "registry.example/apps", want: "runs only image: apps"},
		{name: "unsupported recipe", command: "deploy", files: map[string]string{"bun.lock": ""}, want: "install with npm or pnpm; ship it as an image: app"},
		{name: "contract diagnostic", command: "deploy", wantBuilds: true, result: &runtimecontract.BuildResult{ExitCode: 2, Error: "server.js: the server raised ValueError"}, want: "server.js: the server raised ValueError"},
		{name: "build failure", command: "deploy", wantBuilds: true, failure: `{"error":{"code":"invalid_request","message":"the install or build failed: exit status 1"},"output":"npm error missing: fixture-package\n"}`, want: "npm error missing: fixture-package"},
		{name: "type check", command: "deploy", wantBuilds: true, result: &runtimecontract.BuildResult{ExitCode: 2, Output: "server.js(1,7): error TS2322: Type 'string' is not assignable to type 'number'.\n"}, want: "server.js(1,7): error TS2322"},
		{name: "source changed", command: "deploy", wantBuilds: true, edit: "logic.ts"},
		{name: "an app that does not start", command: "deploy", starts: true, files: map[string]string{"server.js": "throw new Error(\"no database\");\n"}, want: "no database"},
		{name: "an app that does not start in dev", command: "dev", starts: true, files: map[string]string{"server.js": "throw new Error(\"no database\");\n"}, want: "no database"},
		{name: "two entries", command: "deploy", files: map[string]string{"app.js": ""}, want: "rename the helper, or name the entry"},
		{name: "two entries in dev", command: "dev", files: map[string]string{"app.js": ""}, want: "rename the helper, or name the entry"},
		{name: "a server.json", command: "deploy", files: map[string]string{"server.json": "{}"}, want: "server.json is no longer read"},
		{name: "a server.json in dev", command: "dev", files: map[string]string{"server.json": "{}"}, want: "server.json is no longer read"},
		{name: "a member that Holon does not know", command: "deploy", files: map[string]string{"server.js": "// " + answering("alpha", `"egres":[]`) + "\n"}, want: "egres"},
		{name: "a member of the wrong type", command: "dev", files: map[string]string{"server.js": "// " + answering("alpha", `"egress":{}`) + "\n"}, want: "egress"},
		{name: "egress to a setting that is not declared", command: "deploy", files: map[string]string{"server.js": "// " + answering("alpha", `"egress":[{"host":"{HOST}","ports":[443]}]`) + "\n"}, want: "egress hosts may name only declared, non-secret inputs"},
		{name: "egress to a secret", command: "dev", files: map[string]string{"server.js": "// " + answering("alpha", `"egress":[{"host":"{HOST}","ports":[443]}],"settings":[{"name":"HOST","isSecret":true}]`) + "\n"}, want: "egress hosts may name only declared, non-secret inputs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				testfiles.Write(t, root, map[string]string{"package.json": cmp.Or(tc.pkg, sourcePackage), "server.js": `export const mcp = 1`})
				testfiles.Write(t, root, tc.files)
				h := newRunHarness(t)
				builds := serveBuilds(t, h)
				builds.failure, builds.result = tc.failure, tc.result
				if tc.edit != "" {
					builds.duringBuild = func() { testfiles.Write(t, root, map[string]string{tc.edit: "edited"}) }
				}
				h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: testOrigin, UID: "test-installation"}, ImageRepositoryPrefix: tc.prefix})
				})
				h.control.on(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, protocol.SessionResponse{}) }, protocol.ToolGetSession)
				if tc.prefix != "" {
					h.control.on(http.NotFound, protocol.ToolUploadGrant)
				}
				h.start(t)
				if tc.starts {
					h.read = startApp(t)
				}
				var stderr bytes.Buffer
				if err := executeCommand(t.Context(), []string{tc.command, "alpha=" + root}, nil, &stderr, h.run); err == nil || tc.want != "" && !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error=%v stderr=%q, want %q", err, stderr.String(), tc.want)
				}
				builds.mu.Lock()
				defer builds.mu.Unlock()
				if builds.sessions != 0 || builds.deleted != 0 {
					t.Fatalf("source build created %d sessions (deleted %d), want 0", builds.sessions, builds.deleted)
				}
				if (len(builds.calls) != 0) != tc.wantBuilds {
					t.Fatalf("build calls = %d, want calls=%t", len(builds.calls), tc.wantBuilds)
				}
			})
		})
	}
}

func TestRunDeployLifecycle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		checkout := t.TempDir()
		root := filepath.Join(checkout, "prod")
		declared := strings.Replace(answering("prod", `"settings":[{"name":"TOKEN","isSecret":true,"isRequired":true}],"requires":{"worker":{}}`),
			`"description":"App"`, `"description":"App","icons":[{"src":"https://example.com/icon.png","theme":"light"}]`, 1)
		testfiles.Write(t, root, map[string]string{
			"server.js": "export const mcp = 1\n// " + declared + "\n", "pnpm-lock.yaml": "", ".holon/app.txt": "application file",
			"package.json": `{"private":true,"packageManager":"pnpm@10.34.9","scripts":{"build":"vite build"},"dependencies":{"holon-sh":"^0.0.1"}}`,
		})
		var mu sync.Mutex
		var existing, loseResponse bool
		var desired, written []protocol.App
		var sent *protocol.Revision
		var conflict, rolloutFailure, failedOperation string
		revision := 7
		h := newRunHarness(t)
		worker := h.registry.add("source", "manifests", ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", []ocispec.Descriptor{h.registry.addImage("source", ocispec.ImageConfig{}, "original image")}, nil))
		manifestPath := filepath.Join(root, "holon.yaml")
		ok(t, os.WriteFile(manifestPath, []byte("apps:\n  - name: prod\n    mount: /\n    path: .\n  - name: worker\n    image: registry.example/source@"+worker.Digest.String()+"\n"), 0o644))
		builds := serveBuilds(t, h)
		h.control.onMatch(map[string]string{"session": "production"}, func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch toolName(r) {
			case protocol.ToolGetSession:
				if !existing {
					http.NotFound(w, r)
					return
				}
				if loseResponse && toolArgs(r)["revision"] != nil {
					t.Error("deploy waited for a deployment that was already ready")
				}
				conds := []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}}
				if rolloutFailure != "" {
					conds = []protocol.Condition{
						{Type: protocol.ConditionReady, Status: "False", Reason: protocol.ReasonProgressDeadline, Message: "prod: unready replacement"},
						{Type: protocol.ConditionAvailable, Status: "True"},
					}
				}
				session := protocol.SessionResponse{Name: "production", UID: "production-uid", Apps: desired, Generation: int64(revision), Revision: strconv.Itoa(revision), Conditions: conds}
				if failedOperation != "" && toolArgs(r)["revision"] != nil {
					session.Apps, session.Operation = nil, &protocol.LifecycleOperation{ID: failedOperation}
					session.Lifecycle = &protocol.LifecycleStatus{ID: failedOperation, Phase: protocol.PhaseFailed, Message: "prod: no such file"}
				}
				writeJSON(w, session)
			case protocol.ToolGetAppContract:
				writeJSON(w, json.RawMessage(servedContract))
			case protocol.ToolUpdateSession:
				var input protocol.UpdateSessionRequest
				if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
					t.Error(err)
					return
				}
				sent = input.Desired.Revision
				if i := slices.IndexFunc(desired, func(a protocol.App) bool { return a.Name == conflict }); i >= 0 {
					desired[i].Port, revision, conflict = desired[i].Port+1, revision+1, ""
				}
				if existing && input.ExpectedRevision != strconv.Itoa(revision) || !existing && !input.CreateOnly {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				written = input.Desired.Apps
				desired = append(slices.DeleteFunc(desired, func(a protocol.App) bool {
					return slices.ContainsFunc(written, func(u protocol.App) bool { return u.Name == a.Name })
				}), written...)
				existing = true
				revision++
				if loseResponse {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				accepted := protocol.SessionResponse{
					Name: "production", UID: "production-uid", Apps: desired, Generation: int64(revision), Revision: strconv.Itoa(revision),
					Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "False", Reason: "Provisioning"}},
				}
				if failedOperation != "" {
					accepted.Operation = &protocol.LifecycleOperation{ID: "deploy"}
					accepted.Lifecycle = &protocol.LifecycleStatus{ID: "previous", Phase: protocol.PhaseFailed}
				}
				writeJSON(w, accepted)
			}
		}, protocol.ToolGetSession, protocol.ToolGetAppContract, protocol.ToolUpdateSession)
		h.start(t)
		var output, diagnostics bytes.Buffer
		ok(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "hosted=https://mcp.example/mcp", "prod", "worker"}, &output, &diagnostics, h.run))
		mu.Lock()
		initial := slices.Clone(desired)
		mu.Unlock()
		builds.mu.Lock()
		if len(builds.calls) != 1 || builds.sessions != 1 || builds.deleted != 1 {
			t.Fatalf("%d build calls, %d inspect sessions, deleted %d times", len(builds.calls), builds.sessions, builds.deleted)
		}
		build := builds.calls[0]
		if !build.spec.Page || len(build.spec.Architectures) != 0 ||
			build.spec.Labels["io.modelcontextprotocol.server.name"] != "io.github.acme/prod" ||
			string(build.files[".holon/app.txt"]) != "application file" ||
			!bytes.Contains(build.spec.Dependencies["worker"], []byte(`"lookup"`)) {
			t.Fatalf("build call %+v", build)
		}
		builds.mu.Unlock()
		index := deployedIndex(t, h.registry, initial[slices.IndexFunc(initial, func(a protocol.App) bool { return a.Name == "prod" })].Image)
		if len(index.Manifests) != 3 || !reflect.DeepEqual(index.Manifests[:2], build.manifests) || index.Manifests[2].ArtifactType != ociimage.ContractMediaType || index.Annotations[ociimage.DigestAnnotation] == "" ||
			!reflect.DeepEqual(index.Manifests[2].Platform, &ocispec.Platform{OS: "unknown", Architecture: "unknown"}) {
			t.Fatalf("image index %+v", index)
		}
		prod := h.registry.fetch("holon/upload/prod")
		record, executable, err := appartifact.Read(t.Context(), prod, h.registry.release(t, "prod"))
		if err != nil || record.AppName != "prod" || !strings.HasSuffix(initial[1].Image, "@"+executable.Digest.String()) ||
			len(record.Runtime.Icons) != 1 || record.Runtime.Icons[0].Source != "https://example.com/icon.png" {
			t.Fatalf("release record %+v: %v", record, err)
		}
		if input := record.Runtime.Env["TOKEN"]; !input.IsSecret || !input.IsRequired {
			t.Fatal("secret declaration was lost")
		}
		if source, err := appartifact.SourceLayer(t.Context(), prod, executable); err != nil || source.Digest != digest.FromString("system") {
			t.Fatalf("source layer %+v: %v", source, err)
		}
		if _, err := appartifact.SourceLayer(t.Context(), h.registry.fetch("source"), worker); !errors.Is(err, appartifact.ErrNoSource) {
			t.Fatalf("source layer of an image holon deploy did not build: %v", err)
		}
		if _, err := appartifact.SourceLayer(t.Context(), prod, index.Manifests[0]); !errors.Is(err, appartifact.ErrNoSource) {
			t.Fatalf("source layer of a plain manifest: %v", err)
		}
		if strings.Contains(diagnostics.String(), "Timing ") || !strings.Contains(diagnostics.String(), "prod: ready") || strings.ContainsAny(diagnostics.String(), "\x1b\r") {
			t.Fatalf("compact deployment output: %q", diagnostics.String())
		}
		wantOutput := "Ready MCP tools (all apps) " + testOrigin + "/mcp hosted MCP " + testOrigin + "/mcp/hosted " +
			"prod Browser " + testOrigin + "/ MCP " + testOrigin + "/mcp/prod worker MCP " + testOrigin + "/mcp/worker"
		if strings.Join(strings.Fields(output.String()), " ") != wantOutput {
			t.Fatalf("endpoint = %q", output.String())
		}
		output.Reset()
		diagnostics.Reset()
		git(t, checkout, "init")
		git(t, checkout, "add", ".")
		git(t, checkout, "commit", "-m", "deploy")
		head := git(t, checkout, "rev-parse", "HEAD")
		testfiles.Write(t, checkout, map[string]string{"notes.md": "outside the app"})
		mu.Lock()
		desired[1].Image = strings.Replace(initial[1].Image, "registry.example/holon/upload/prod", "old-registry.example/prod", 1)
		mu.Unlock()
		ok(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "--verbose"}, &output, &diagnostics, h.run))
		if !strings.Contains(diagnostics.String(), "Timing ") {
			t.Fatalf("verbose deployment hid timings: %q", diagnostics.String())
		}
		mu.Lock()
		if desired[1].Image != initial[1].Image {
			t.Errorf("deployment retained an obsolete repository: %s", desired[1].Image)
		}
		if !reflect.DeepEqual(sent, &protocol.Revision{Commit: head}) {
			t.Errorf("deploy from a clean checkout sent revision %+v, want commit %s", sent, head)
		}
		mu.Unlock()
		testfiles.Write(t, root, map[string]string{"notes.md": "inside the app"})
		for _, app := range []string{"prod", "worker"} {
			mu.Lock()
			conflict = app
			mu.Unlock()
			if err := executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "prod"}, &output, nil, h.run); err == nil || !strings.Contains(err.Error(), "another deploy changed "+app) {
				t.Fatalf("a deploy of prod, which requires worker, during one of %s: %v", app, err)
			}
		}
		mu.Lock()
		if !reflect.DeepEqual(sent, &protocol.Revision{Commit: head, Dirty: true}) {
			t.Errorf("deploy from a changed checkout sent revision %+v, want commit %s and dirty", sent, head)
		}
		mu.Unlock()
		for _, sc := range []struct{ name, operation, msg string }{
			{"progress deadline", "", "prod: unready replacement"},
			{"rolled back", "deploy", "prod: no such file"},
		} {
			mu.Lock()
			rolloutFailure, failedOperation = sc.name, sc.operation
			mu.Unlock()
			output.Reset()
			if err := executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, h.run); err == nil || !strings.Contains(err.Error(), sc.msg) {
				t.Fatalf("%s: rollout result: %v", sc.name, err)
			}
			if output.Len() != 0 {
				t.Fatalf("%s: failed rollout printed endpoints: %q", sc.name, output.String())
			}
		}
		for _, sc := range []string{"disjoint update", "lost accepted response"} {
			mu.Lock()
			desired, existing, rolloutFailure, failedOperation, loseResponse = slices.Clone(initial), true, "", "", sc == "lost accepted response"
			if sc == "disjoint update" {
				conflict = "prod"
			}
			mu.Unlock()
			rc := h.run
			rc.RegistryHTTPClient = httpClient(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("no access to unrelated application images")
			})
			if err := executeCommand(t.Context(), []string{"deploy", "hosted=https://updated.example/mcp"}, nil, nil, rc); err != nil {
				t.Fatalf("%s: %v", sc, err)
			}
			mu.Lock()
			if len(written) != 1 || written[0].Name != "hosted" || written[0].Remote == nil || written[0].Remote.URL != "https://updated.example/mcp" {
				t.Fatalf("%s: selected deployment wrote %#v, want only the updated hosted app", sc, written)
			}
			mu.Unlock()
		}
	})
}

func TestConcurrentProductionChanges(t *testing.T) {
	for _, command := range []string{"deploy hosted=https://example.com/deployed", "app remove hosted --env prod --yes"} {
		for _, tc := range []struct {
			changed, want string
			status        int
		}{
			{"hosted", "deployment was superseded", 200},
			{"other", "<nil>", 200},
			{"failing", "<nil>", 200},
			{"canceled", "canceled, but the update may still roll out", 200},
			{"canceled", "canceled, but the update may still roll out", 503},
			{"canceled", "Conflict\ncontext canceled", 409},
			{"before update", "context canceled", 0},
		} {
			t.Run(fmt.Sprint(command, tc), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					app := func(name, path string) protocol.App {
						return protocol.App{Name: name, Remote: &protocol.Remote{URL: "https://example.com/" + path}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}
					}
					session := protocol.SessionResponse{Name: protocol.ProductionName, Revision: "1", Apps: []protocol.App{app("hosted", "original"), app("other", "original")}, Endpoints: []protocol.SessionEndpoint{{Name: "hosted"}}}
					session.Releases = []protocol.InstalledRelease{{Name: "hosted", Installed: new(app("hosted", "original"))}}
					replace := func(name string, apps ...protocol.App) {
						session.Apps = append(slices.DeleteFunc(session.Apps, func(a protocol.App) bool { return a.Name == name }), apps...)
					}
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					var fetched atomic.Bool
					h := newRunHarness(t)
					if tc.status == 0 && strings.HasPrefix(command, "app ") {
						h.onToken = func(w http.ResponseWriter, _ *http.Request) {
							if fetched.Load() {
								cancel()
								time.Sleep(time.Second)
							}
							writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access-token", "refresh_token": "refresh-token"})
						}
					}
					h.control.on(func(w http.ResponseWriter, r *http.Request) {
						if tc.changed == "canceled" && session.Conditions != nil {
							cancel()
							<-r.Context().Done()
						}
						fetched.Store(true)
						writeJSON(w, session)
						if session.Lifecycle != nil {
							session.Lifecycle.Phase = protocol.PhaseFailed
						}
					}, protocol.ToolGetSession)
					h.control.on(func(w http.ResponseWriter, r *http.Request) {
						if tc.status == 0 {
							t.Error("update sent after cancellation")
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
						var input protocol.UpdateSessionRequest
						ok(t, json.NewDecoder(r.Body).Decode(&input))
						replace("hosted", input.Desired.Apps...)
						session.Operation = &protocol.LifecycleOperation{ID: "finished before the next read"}
						w.WriteHeader(tc.status)
						writeJSON(w, session)
						replace(tc.changed, app(tc.changed, "concurrent"))
						session.Operation, session.Lifecycle = &protocol.LifecycleOperation{ID: "concurrent"}, &protocol.LifecycleStatus{ID: "concurrent", App: tc.changed, Phase: map[string]string{"failing": protocol.PhaseFailed}[tc.changed]}
						session.Releases = nil
						for _, deployed := range input.Desired.Apps {
							session.Releases = append(session.Releases, protocol.InstalledRelease{Name: deployed.Name, Installed: &deployed})
						}
						session.Conditions = []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}}
					}, protocol.ToolUpdateSession)
					h.start(t)
					stderr := &observedOutput{onWrite: func(text string) {
						if tc.status == 0 && strings.Contains(text, "hosted: deploying") {
							cancel()
						}
					}}
					if err := executeCommand(ctx, strings.Fields(command), nil, stderr, h.run); fmt.Sprint(err) != tc.want {
						t.Fatalf("error = %v, want %s", err, tc.want)
					}
				})
			})
		}
	}
}

func TestUpdateConflicts(t *testing.T) {
	app := func(name, scope string, requires ...string) protocol.App {
		return protocol.App{Name: name, Remote: &protocol.Remote{URL: "https://example.com/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{Scopes: []string{scope}}}}, Requires: requires}
	}
	session := func(revision, phase, hosted, worker, other string) protocol.SessionResponse {
		s := protocol.SessionResponse{
			Name: protocol.ProductionName, UID: "production-uid", Revision: revision,
			Apps: []protocol.App{app("hosted", hosted, "worker"), app("worker", worker), app("other", other)},
		}
		if phase != "" {
			s.Operation, s.Lifecycle = &protocol.LifecycleOperation{ID: "op"}, &protocol.LifecycleStatus{ID: "op", Phase: phase}
		}
		return s
	}
	const running, succeeded, failed = "Running", protocol.PhaseSucceeded, protocol.PhaseFailed
	type states = []protocol.SessionResponse
	replaced := session("3", running, "v1", "v1", "v1")
	replaced.UID = "new"
	for _, tc := range []struct {
		name         string
		status       int
		states       states
		want, writes string
	}{
		{"another app changes", 409, states{session("2", running, "v1", "v1", "v2"), session("3", running, "v1", "v1", "v2"), session("4", succeeded, "v1", "v1", "v2")}, "<nil>", "14"},
		{"the app changes", 409, states{session("2", running, "v2", "v1", "v1"), session("3", "", "v2", "v1", "v1")}, "another deploy changed hosted while", "1"},
		{"the update goes live", 409, states{session("2", running, "v3", "v1", "v1"), session("3", succeeded, "v3", "v1", "v1")}, "<nil>", "1"},
		{"the session is replaced", 409, states{session("2", running, "v1", "v1", "v1"), replaced}, "execution identity changed", "1"},
		{"another deploy fails and rolls back to the update", 409, states{session("2", failed, "v3", "v1", "v1")}, "Conflict", "1"},
		{"nothing changed", 409, states{session("1", "", "v1", "v1", "v1")}, "Conflict", "1"},
		{"a required app changes too, rejected", 412, states{session("2", succeeded, "v3", "v2", "v1")}, "another deploy changed hosted, worker while", "1"},
		{"a required app changes too, lost response", 503, states{session("2", succeeded, "v3", "v2", "v1")}, "<nil>", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var writes string
				production := session("1", "", "v1", "v1", "v1")
				h := newRunHarness(t)
				h.control.on(func(w http.ResponseWriter, r *http.Request) {
					if toolArgs(r)["revision"] != nil {
						production, tc.states = tc.states[0], tc.states[1:]
					}
					writeJSON(w, production)
				}, protocol.ToolGetSession)
				h.control.on(func(w http.ResponseWriter, r *http.Request) {
					var input protocol.UpdateSessionRequest
					ok(t, json.NewDecoder(r.Body).Decode(&input))
					if writes += input.ExpectedRevision; len(tc.states) == 0 {
						writeJSON(w, production)
						return
					}
					production, tc.states = tc.states[0], tc.states[1:]
					w.WriteHeader(tc.status)
				}, protocol.ToolUpdateSession)
				h.start(t)
				err := executeCommand(t.Context(), strings.Fields("access set hosted oauth v3 --env prod"), nil, nil, h.run)
				if !strings.Contains(fmt.Sprint(err), tc.want) || writes != tc.writes {
					t.Fatalf("err = %v, writes = %s, want %s and %s", err, writes, tc.want, tc.writes)
				}
			})
		})
	}
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	return strings.TrimSpace(string(must(cmd.Output())(t)))
}

func TestLogsReadBackToSince(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var records []protocol.LogRecord
		for i, minutes := range []time.Duration{50, 40, 40, 30, 10} {
			at := time.Now().UTC().Add(-minutes * time.Minute)
			records = append(records, protocol.LogRecord{Time: at.Format(time.RFC3339Nano), Body: strings.Repeat("x", 30<<10) + string(rune('a'+i))})
		}
		records[1].TraceID, records[3].TraceID = "trace", "trace"
		h := newRunHarness(t)
		h.control.on(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, newestLogs(t, r, records)) }, protocol.ToolGetLogs)
		h.start(t)
		read := func(want string, args ...string) string {
			t.Helper()
			var stdout, stderr bytes.Buffer
			ok(t, executeCommand(t.Context(), append([]string{"logs", "--env", "prod"}, args...), &stdout, &stderr, h.run))
			got := ""
			for line := range strings.Lines(stdout.String()) {
				got += string(line[strings.LastIndex(line, "x")+1])
			}
			if got != want {
				t.Fatalf("logs %v = %q, want %q", args, got, want)
			}
			return regexp.MustCompile(`--since \S+ --before \S+`).FindString(stderr.String())
		}
		if older := read("abcde", "--since", "1h"); older != "" {
			t.Fatalf("complete logs named older ones: %s", older)
		}
		older := read("cde", "--since", "1h", "--limit", "3")
		read("abc", strings.Fields(older)...)
		read("bd", "--since", "1h", "--trace", "trace")
		read("c", "--since", "1h", "--text", "xc")
	})
}

func TestStreamLogsResumesAfterOutages(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var loggedIn bool
		var refreshes int
		var polls []string
		var records []protocol.LogRecord
		large := strings.Repeat("x", 30<<10)
		var base time.Time
		logAt := func(offset time.Duration, body string) protocol.LogRecord {
			return protocol.LogRecord{Time: base.Add(offset).Format(time.RFC3339Nano), Severity: "INFO", App: "alpha", Body: body}
		}
		h := newRunHarness(t)
		h.onToken = func(w http.ResponseWriter, _ *http.Request) {
			if !loggedIn {
				writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "expired", "refresh_token": "refresh", "expires_in": 60})
				return
			}
			if refreshes++; refreshes == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access", "expires_in": 3600})
		}
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			polls = append(polls, toolArgs(r)["since"].(string))
			page := newestLogs(t, r, records)
			if len(polls) == 1 {
				records = append(slices.Insert(records, 2, logAt(-4*time.Second, "late")), logAt(-2*time.Second, large+"burst a"), logAt(-2*time.Second, large+"burst b"), logAt(-time.Second, large+"resumed"))
			}
			writeJSON(w, page)
		}, protocol.ToolGetLogs)
		h.start(t)
		loggedIn = true
		time.Sleep(time.Hour)
		base = time.Now().UTC().Truncate(time.Second)
		records = []protocol.LogRecord{logAt(-5*time.Second, "omitted"), logAt(-4*time.Second, "started"), logAt(-3*time.Second, "multi-line\n  continued")}
		output := &observedOutput{onWrite: func(text string) {
			if strings.Contains(text, "resumed") {
				records = append(records, logAt(0, large+"tied a"), logAt(0, large+"tied b"))
			}
			if strings.Contains(text, "tied b") {
				cancel()
			}
		}}
		started := time.Now().Add(-5 * time.Minute)
		if err := executeCommand(ctx, []string{"logs", "--session", "alpha", "--since", "5m", "--limit", "2", "-f"}, output, nil, h.run); !errors.Is(err, context.Canceled) {
			t.Fatalf("stream error = %v", err)
		}
		first, _ := time.Parse(time.RFC3339Nano, polls[0])
		last, _ := time.Parse(time.RFC3339Nano, polls[len(polls)-1])
		if !first.Equal(started) || !last.After(started) {
			t.Fatalf("polled since = %q, started = %s", polls, started.Format(time.RFC3339Nano))
		}
		got := output.String()
		if strings.Contains(got, "omitted") {
			t.Fatal("output included a log that --limit omitted")
		}
		prev := -1
		for _, line := range []string{"started\n", "multi-line\n  continued\n", "late\n", "burst a\n", "burst b\n", "resumed\n", "tied a\n", "tied b\n"} {
			if idx := strings.Index(got, line); strings.Count(got, line) != 1 || idx <= prev {
				t.Fatalf("output = %q, want %q once and in order", got, line)
			} else {
				prev = idx
			}
		}
	})
}

func TestDetachedDevLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name, wantError string
		flags           []string
		seconds         int64
		stored          *protocol.AppAccess
	}{
		{name: "ready", flags: []string{"--ttl", "168h"}, seconds: 604800},
		{name: "JSON", flags: []string{"--json", "--ttl", "1s"}, seconds: 1},
		{name: "failed named session", flags: []string{"--session", "gentle-otter-482"}, seconds: 86400, wantError: "pre-deploy hook failed", stored: &protocol.AppAccess{Server: &protocol.AccessRule{}}},
		{name: "another app cannot start", seconds: 86400},
		{name: "cancelled startup", seconds: 86400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newRunHarness(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var deleted atomic.Bool
				created := protocol.SessionResponse{Name: "gentle-otter-482", UID: "preview-uid", Revision: "1", Generation: 1, ExpiresAt: "2030-01-02T00:00:00Z"}
				access := &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}
				if tc.stored != nil {
					access, created.Apps = tc.stored, []protocol.App{{Name: "echo", Remote: &protocol.Remote{URL: "https://upstream.example/mcp"}, Access: tc.stored}}
				}
				h.control.on(func(w http.ResponseWriter, r *http.Request) {
					var req protocol.AppsRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TTLSeconds == nil || *req.TTLSeconds != tc.seconds || len(req.Apps) != 1 || !reflect.DeepEqual(req.Apps[0].Access, access) {
						t.Errorf("detached request: %#v, %v", req, err)
					}
					created.Apps = req.Apps
					switch tc.name {
					case "JSON":
						created.Apps = append(created.Apps, protocol.App{Name: "agent"})
						created.Releases, created.Endpoints = []protocol.InstalledRelease{{Name: "echo", Installed: &req.Apps[0]}}, []protocol.SessionEndpoint{{Name: "echo"}}
					case "another app cannot start":
						created.Apps, created.Operation = append(created.Apps, protocol.App{Name: "agent"}), &protocol.LifecycleOperation{ID: "agent"}
					case "ready":
						created.Apps, created.Operation = append(created.Apps, protocol.App{Name: "other", Image: "registry.example/other:v1"}), &protocol.LifecycleOperation{ID: "deploy"}
					}
					writeJSON(w, created)
				}, protocol.ToolCreateSession)
				h.control.onMatch(map[string]string{"session": "gentle-otter-482"}, func(w http.ResponseWriter, r *http.Request) {
					if toolArgs(r)["revision"] != nil {
						time.Sleep(20 * time.Second)
					}
					ready := created
					ready.Endpoints = []protocol.SessionEndpoint{{Name: "echo", URL: "https://preview.example/mcp/echo"}}
					ready.Releases = []protocol.InstalledRelease{{Name: "echo", Installed: &created.Apps[0]}}
					ready.Conditions = []protocol.Condition{{Type: protocol.ConditionReady, Status: "True"}}
					switch tc.name {
					case "ready":
						ready.Apps = append(slices.Clone(created.Apps[:1]), protocol.App{Name: "other", Image: "registry.example/other:v2"})
						ready.Lifecycle = &protocol.LifecycleStatus{ID: "deploy", Phase: protocol.PhaseSucceeded}
						if toolArgs(r)["revision"] == "1" {
							ready.Revision, ready.Lifecycle = "2", &protocol.LifecycleStatus{ID: "deploy", Hook: "post-deploy", App: "echo"}
						}
					case "cancelled startup":
						cancel()
						ready.Conditions, ready.Releases = nil, nil
					case "another app cannot start":
						ready.Lifecycle = &protocol.LifecycleStatus{ID: "agent", App: "agent", Phase: protocol.PhaseFailed}
					case "failed named session":
						ready.Releases[0].Installed = &protocol.App{Name: "echo"}
						ready.Operation = &protocol.LifecycleOperation{ID: "pre-deploy"}
						ready.Lifecycle = &protocol.LifecycleStatus{ID: "pre-deploy", Phase: "Failed", Message: "pre-deploy hook failed"}
					}
					writeJSON(w, ready)
				}, protocol.ToolGetSession)
				h.control.onMatch(map[string]string{"session": "gentle-otter-482"}, func(w http.ResponseWriter, r *http.Request) {
					if args := toolArgs(r); args["skipHooks"] != true || args["expectedRevision"] != "1" {
						t.Errorf("cleanup must bypass hooks at the current revision: %v", args)
					}
					deleted.Store(true)
					writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
				}, protocol.ToolDeleteSession)
				h.mux.HandleFunc("HEAD /echo/", func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get("Authorization") != "Bearer https://"+r.Host {
						w.WriteHeader(http.StatusUnauthorized)
					}
				})
				h.start(t)
				var output, progress bytes.Buffer
				err := executeCommand(ctx, append([]string{"dev", "echo=https://upstream.example/mcp", "--detach"}, tc.flags...), &output, &progress, h.run)
				switch {
				case tc.name == "cancelled startup":
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("cancelled startup = %v", err)
					}
				case tc.wantError != "":
					if err == nil || !strings.Contains(err.Error(), tc.wantError) {
						t.Fatalf("failed startup = %v", err)
					}
				case tc.name == "JSON":
					ok(t, err)
					var result struct {
						protocol.SessionResponse
						Pages []protocol.SessionEndpoint
					}
					if err := json.Unmarshal(output.Bytes(), &result); err != nil {
						t.Fatalf("stdout must contain only JSON: %v, output=%s", err, output.String())
					}
					audience, _ := protocol.SessionAudience(testOrigin, "gentle-otter-482")
					if len(result.Endpoints) != 1 || result.Endpoints[0].URL != "https://preview.example/mcp/echo" ||
						!reflect.DeepEqual(result.Pages, []protocol.SessionEndpoint{{Name: "echo", URL: audience + "/echo/"}}) {
						t.Fatalf("detached JSON = %+v", result)
					}
					if building, ready := `{"app":"echo","state":"building"}`+"\n", `{"app":"echo","state":"ready","seconds":`; !strings.Contains(progress.String(), building) || !strings.Contains(progress.String(), ready) || strings.Contains(progress.String(), "(15s)") {
						t.Fatalf("progress = %s", progress.String())
					}
				default:
					if err != nil || !strings.Contains(output.String(), "Expires  2030-01-02T00:00:00Z") || strings.Contains(progress.String(), "Running post-deploy for echo (15s)\n") != (tc.name == "ready") {
						t.Fatalf("detached session = %v, output=%s, progress=%s", err, output.String(), progress.String())
					}
				}
				if deleted.Load() != (tc.name == "cancelled startup") {
					t.Fatalf("session cleanup: deleted=%v, error=%v", deleted.Load(), err)
				}
			})
		})
	}
}

func TestDeployTypesCallsToAppsOnTheInstallation(t *testing.T) {
	t.Parallel()
	var built typegen.Served
	ok(t, json.Unmarshal([]byte(servedContract), &built))
	pinned := must(built.Document("pokeapi"))(t)
	for _, tc := range []struct {
		name, contract                       string
		status                               int
		untyped, deployed, declared, wantErr bool
		image                                bool
	}{
		{name: "an app the deployment runs is read however long its catalog", contract: strings.Replace(servedContract, `"name":"lookup"`, `"name":"lookup","description":"`+strings.Repeat("a", 1<<20)+`"`, 1), deployed: true},
		{name: "a contract that changed on the installation stops the deployment", contract: strings.Replace(servedContract, `"lookup"`, `"search"`, 1), deployed: true, wantErr: true},
		{name: "an app in neither place stops the deployment of a caller that types no calls to it", status: http.StatusNotFound, untyped: true, wantErr: true},
		{name: "or of an image without a descriptor that was built against it", status: http.StatusNotFound, image: true, wantErr: true},
		{name: "an app the deployment runs is not read when the caller types no calls to it", status: http.StatusNotFound, untyped: true, deployed: true},
		{name: "a contract the deployer cannot read does not stop the deployment", status: http.StatusForbidden, deployed: true},
		{name: "a remote the deployment names never stops the deployment of a caller built against it", declared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newRunHarness(t)
				doc := descriptorDocument("checkout")
				meta := &typegen.Metadata{Identity: typegen.Identity{Name: doc["name"].(string), Version: doc["version"].(string)}, Requires: map[string]string{"pokeapi": pinned.Digest}}
				docs := []*typegen.Document{pinned}
				if tc.untyped {
					meta.Requires, docs = nil, nil
				}
				var production []protocol.App
				if tc.deployed {
					production = []protocol.App{{Name: "pokeapi", Remote: &protocol.Remote{URL: "https://pokeapi.example/mcp"}}}
				}
				image := publishTypeMetadata(t, h.registry, testRegistry, "checkout", meta, docs...)
				doc["packages"].([]any)[0].(map[string]any)["identifier"] = image
				doc["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": map[string]any{"requires": map[string]any{"pokeapi": map[string]any{"url": "https://pokeapi.example/mcp"}}}}}
				h.registry.onRequest = func(w http.ResponseWriter, r *http.Request) bool {
					catalog := r.Host == "catalog.example"
					if catalog {
						writeJSON(w, map[string]any{"server": doc})
					}
					return catalog
				}
				args := []string{"deploy", "checkout=https://catalog.example/v0.1/servers/" + url.PathEscape(doc["name"].(string)) + "/versions/" + doc["version"].(string)}
				if tc.image {
					file := filepath.Join(t.TempDir(), "holon.yaml")
					ok(t, os.WriteFile(file, []byte("apps:\n- name: checkout\n  image: "+image+"\n"), 0o600))
					args = []string{"deploy", "--file", file}
				}
				if tc.declared {
					args = append(args, "pokeapi=https://pokeapi.example/mcp")
				}
				h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: testOrigin, UID: "test-installation"}})
				})
				h.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "pokeapi"}, func(w http.ResponseWriter, _ *http.Request) {
					if tc.status != 0 {
						w.WriteHeader(tc.status)
						return
					}
					writeJSON(w, json.RawMessage(tc.contract))
				}, protocol.ToolGetAppContract)
				deployed := serveProduction(t, h, production...)
				h.start(t)
				err := executeCommand(t.Context(), args, nil, nil, h.run)
				if updated := !reflect.DeepEqual(*deployed, production); (err != nil) != tc.wantErr || updated == tc.wantErr {
					t.Fatalf("deploy = %v, updated = %t; want err=%t", err, updated, tc.wantErr)
				}
				if apps := *deployed; !tc.declared && !tc.wantErr && (len(apps) != 1 || apps[0].Name != "checkout" || apps[0].Access.Server.OAuth != nil) {
					t.Errorf("updated apps = %+v, want only checkout, public without an identity provider", apps)
				}
			})
		})
	}
}

func publishTypeMetadata(t *testing.T, fixture *imageRegistry, registry, repository string, metadata *typegen.Metadata, documents ...*typegen.Document) string {
	t.Helper()
	own := must(typegen.NewDocument(metadata))(t)
	layers := []ocispec.Descriptor{fixture.add(repository, "blobs", ociimage.ContractMediaType, own.Data)}
	for _, doc := range documents {
		layers = append(layers, fixture.add(repository, "blobs", ociimage.ContractMediaType, doc.Data))
	}
	artifact := fixture.addManifest(repository, ociimage.ContractMediaType, fixture.add(repository, "blobs", ocispec.MediaTypeEmptyJSON, []byte("{}")), layers, nil)
	artifact.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	index := fixture.add(repository, "manifests", ocispec.MediaTypeImageIndex,
		ociimage.IndexBytes("", []ocispec.Descriptor{fixture.addImage(repository, ocispec.ImageConfig{}, "original image"), artifact}, map[string]string{ociimage.DigestAnnotation: own.Digest}))
	return registry + "/" + repository + "@" + index.Digest.String()
}

func TestDeployBindings(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, manifest string, existing ...protocol.App) (*runHarness, *buildFixture, string, *[]protocol.App) {
		t.Helper()
		root := t.TempDir()
		testfiles.Write(t, root, pythonApp("db", "db", ""))
		testfiles.Write(t, root, pythonApp("consumer", "consumer", `"bindings":["db"]`))
		testfiles.Write(t, root, map[string]string{
			"holon.yaml": manifest, "consumer/hooks/pre-deploy.py": "def run() -> None:\n    pass\n",
			"consumer/pyproject.toml": "[project]\nname = \"consumer\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n",
		})
		h := newRunHarness(t)
		builds := serveBuilds(t, h)
		deployed := serveProduction(t, h, existing...)
		h.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "db"}, func(w http.ResponseWriter, r *http.Request) {
			if len(*deployed) == 0 {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, json.RawMessage(servedContract))
		}, protocol.ToolGetAppContract)
		h.start(t)
		return h, builds, filepath.Join(root, "holon.yaml"), deployed
	}

	t.Run("valid deploy propagates bindings, their contracts and hook files", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h, builds, file, deployed := setup(t, "apps:\n  - name: db\n    path: db\n  - name: consumer\n    path: consumer\n")
			var stdout bytes.Buffer
			ok(t, executeCommand(t.Context(), []string{"deploy", "--file", file, "consumer"}, &stdout, nil, h.run))
			byName := map[string]protocol.App{}
			for _, a := range *deployed {
				byName[a.Name] = a
			}
			if byName["db"].Access == nil || !reflect.DeepEqual(byName["db"].Access, byName["consumer"].Access) || !slices.Equal(byName["consumer"].Bindings, []string{"db"}) || !strings.Contains(stdout.String(), "/db/") {
				t.Fatalf("deployed=%+v stdout=%q", byName, stdout.String())
			}
			builds.mu.Lock()
			i := slices.IndexFunc(builds.calls, func(c buildCall) bool { return c.spec.App == "consumer" })
			assembled := builds.calls[i]
			sessions := builds.sessions
			builds.mu.Unlock()
			if sessions != 0 {
				t.Fatalf("source deploy created %d sessions, want 0", sessions)
			}
			if len(assembled.files["hooks/pre-deploy.py"]) == 0 || !bytes.Contains(assembled.spec.Dependencies["db"], []byte("STORE_URL")) {
				t.Fatalf("consumer build = %+v", assembled)
			}
			for _, check := range []struct {
				app      string
				bindings []string
			}{{"db", nil}, {"consumer", []string{"db"}}} {
				rec, _, err := appartifact.Read(t.Context(), h.registry.fetch("holon/upload/"+check.app), h.registry.release(t, check.app))
				if err != nil || !slices.Equal(rec.Runtime.Bindings, check.bindings) {
					t.Fatalf("%s record = %+v, %v", check.app, rec.Runtime, err)
				}
			}
			ok(t, executeCommand(t.Context(), []string{"deploy", "--file", file, "consumer"}, nil, nil, h.run))
			if apps := *deployed; len(apps) != 1 || apps[0].Name != "consumer" {
				t.Fatalf("with db in production, a deploy of consumer sent %+v", apps)
			}
		})
	})

	for _, tc := range []struct {
		name, wantErr string
		existing      []protocol.App
	}{
		{"a remote app cannot be bound", "binding consumer.db is a remote app", []protocol.App{{Name: "db", Remote: &protocol.Remote{URL: "https://db.example/mcp"}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
		{"an app that is nowhere cannot be bound", "db is neither an app in this project nor on the installation", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h, builds, file, _ := setup(t, "apps:\n  - name: consumer\n    path: consumer\n", tc.existing...)
				if err := executeCommand(t.Context(), []string{"deploy", "--file", file}, nil, nil, h.run); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("deploy err = %v, want %s", err, tc.wantErr)
				}
				if len(builds.calls) != 0 {
					t.Fatalf("a refused deploy built %+v", builds.calls)
				}
			})
		})
	}
}

func TestTypesGenerateFromInstallation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writeApp := func(t *testing.T, dir, req string) {
			testfiles.Write(t, dir, map[string]string{
				"server.py": `from mcp.server import MCPServer
from mcp.server.extension import Extension
class Declared(Extension):
    identifier = "sh.holon/app"
    def settings(self):
        return {"requires": {"` + req + `": {}}, "bindings": ["db"]}
server = MCPServer("io.github.acme/consumer", version="1.0.0", description="App", extensions=[Declared()])
`,
				"pyproject.toml": "[project]\nname = \"consumer\"\ndependencies = [\"mcp\"]\n", "package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
			})
			testfiles.Write(t, filepath.Join(dir, "node_modules", "holon-sh"), map[string]string{"package.json": `{"name":"holon-sh","version":"0.0.1"}`})
		}
		h := newRunHarness(t)
		h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
			if toolArgs(r)["app"] == "missing" {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, json.RawMessage(servedContract))
		}, protocol.ToolGetAppContract)
		h.start(t)

		otherCWD, standalone := t.TempDir(), t.TempDir()
		testfiles.Write(t, otherCWD, map[string]string{"holon.yaml": "origin: https://wrong.example\napps:\n  - name: other\n    path: .\n"})
		writeApp(t, standalone, "hosted")
		t.Chdir(otherCWD)
		ok(t, executeCommand(t.Context(), []string{"types", "generate", standalone}, nil, nil, h.run))
		if data := testfiles.Read(t, standalone, "generated/holon-sh/tools/hosted/index.mjs"); !strings.Contains(data, "lookup") {
			t.Fatalf("standalone client missing lookup: %s", data)
		}
		if types := testfiles.Read(t, standalone, "generated/holon-sh/index.d.mts"); !strings.Contains(types, "STORE_URL") {
			t.Fatalf("standalone values missing STORE_URL: %s", types)
		}

		workspace := t.TempDir()
		project, sibling := filepath.Join(workspace, "project"), filepath.Join(workspace, "sibling")
		testfiles.Write(t, project, map[string]string{"holon.yaml": "origin: " + testOrigin + "\napps:\n  - name: consumer\n    path: consumer\n  - name: sibling\n    path: ../sibling\n"})
		writeApp(t, filepath.Join(project, "consumer"), "hosted")
		writeApp(t, sibling, "hosted")
		t.Chdir(project)
		testfiles.Write(t, h.run.Auth.ConfigDir, map[string]string{"config.json": `{"origin":"https://wrong.example"}`})
		for _, target := range []string{"./consumer", "../sibling"} {
			ok(t, executeCommand(t.Context(), []string{"types", "generate", target}, nil, nil, h.run))
			if data := testfiles.Read(t, filepath.Join(project, target), "generated/holon-sh/tools/hosted/index.mjs"); !strings.Contains(data, "lookup") {
				t.Fatalf("%s client missing lookup: %s", target, data)
			}
		}
		if err := executeCommand(t.Context(), []string{"types", "generate", standalone}, nil, nil, commandConfig{Auth: ClientConfig{ConfigDir: t.TempDir()}}); err == nil || !strings.Contains(err.Error(), "holon login") || !strings.Contains(err.Error(), "-s") {
			t.Fatalf("offline err = %v", err)
		}

		writeApp(t, filepath.Join(project, "consumer"), "missing")
		if err := executeCommand(t.Context(), []string{"types", "generate", project}, nil, nil, h.run); err == nil || !strings.Contains(err.Error(), "neither an app in this project nor on the installation") {
			t.Fatalf("missing app err = %v", err)
		}
	})
}

func TestDeployTopologicalDependencyWaves(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		checkoutContract := `{"serverInfo":{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"inspect","inputSchema":{"type":"object"}}]}]}}}`
		var served typegen.Served
		ok(t, json.Unmarshal([]byte(servedContract), &served))
		workerMeta := &typegen.Metadata{
			Identity: typegen.Identity{Name: "example.com/worker", Version: "1.0.0"},
			Schema:   must(served.Document("worker"))(t).Schema,
		}
		h := newRunHarness(t)
		workerImage := publishTypeMetadata(t, h.registry, testRegistry, "worker", workerMeta)
		root := t.TempDir()
		testfiles.Write(t, root, map[string]string{
			"holon.yaml":                 "apps:\n  - name: orders\n    path: apps/orders\n  - name: worker\n    image: " + workerImage + "\n  - name: checkout\n    path: apps/checkout\n  - name: checkout-preview\n    path: apps/checkout\n",
			"apps/orders/package.json":   `{"private":true,"type":"module","dependencies":{"@modelcontextprotocol/server":"^2.6.0"}}`,
			"apps/orders/server.ts":      `import { McpServer } from "@modelcontextprotocol/server"; export default new McpServer({ name: "example.com/orders", version: "1.0.0", description: "Orders" });`,
			"apps/checkout/package.json": `{"private":true,"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`,
			"apps/checkout/server.ts":    "import { App } from \"holon-sh\"; export default new App({});\n// " + answering("checkout", `"requires":{"orders":{},"worker":{}}`) + "\n",
		})
		builds := serveBuilds(t, h)
		ordersDoc := contractDocJSON(t, "orders", servedContract)
		checkoutDoc := contractDocJSON(t, "checkout", checkoutContract)
		builds.resultByApp = map[string]*runtimecontract.BuildResult{
			"orders":           {Contract: ordersDoc},
			"checkout":         {Contract: checkoutDoc},
			"checkout-preview": {Contract: checkoutDoc},
		}
		deployed := serveProduction(t, h)
		h.start(t)
		ok(t, executeCommand(t.Context(), []string{"deploy", "--file", filepath.Join(root, "holon.yaml")}, nil, nil, h.run))
		for _, app := range *deployed {
			if !strings.Contains(app.Image, "/holon/upload/"+app.Name+"@sha256:") {
				t.Errorf("%s runs %s, which is not in its own repository", app.Name, app.Image)
			}
		}

		builds.mu.Lock()
		if builds.sessions != 0 || len(builds.calls) != 3 || builds.calls[0].spec.App != "orders" {
			t.Fatalf("sessions=%d calls=%+v, want 0 sessions and orders built first in 3 single-pass calls", builds.sessions, builds.calls)
		}
		for _, call := range builds.calls[1:] {
			if !bytes.Equal(call.spec.Dependencies["orders"], ordersDoc) || len(call.spec.Dependencies["worker"]) == 0 {
				t.Fatalf("%s dependencies = %+v, want orders and static worker contracts", call.spec.App, call.spec.Dependencies)
			}
		}
		builds.mu.Unlock()

		// A source app that stops publishing a contract must still be checked against callers' expectations.
		ordersParsed := must(typegen.ParseDocument(ordersDoc))(t)
		callerImage := publishTypeMetadata(t, h.registry, testRegistry, "caller", &typegen.Metadata{
			Identity: typegen.Identity{Name: "example.com/caller", Version: "1.0.0"},
			Requires: map[string]string{"orders": ordersParsed.Digest},
		}, ordersParsed)
		builds.resultByApp["orders"] = &runtimecontract.BuildResult{}
		emptyManifest := filepath.Join(root, "empty.yaml")
		ok(t, os.WriteFile(emptyManifest, []byte("apps:\n  - name: orders\n    path: apps/orders\n  - name: caller\n    image: "+callerImage+"\n"), 0o644))
		if err := executeCommand(t.Context(), []string{"deploy", "--file", emptyManifest}, nil, nil, h.run); err == nil || !strings.Contains(err.Error(), "no published contract") {
			t.Fatalf("deploy with empty source contract = %v, want no published contract error", err)
		}
	})
}

func TestDeployFindsApps(t *testing.T) {
	const originOnly = "origin: " + testOrigin + "\n"
	project := func(files ...map[string]string) []map[string]string { return files }
	manifest := func(text string) map[string]string { return map[string]string{manifestFileName: text} }
	web, orders := pythonApp("web", "orders", `"requires":{"orders":{}}`), pythonApp("orders", "orders", "")
	for _, tc := range []struct {
		name    string
		files   []map[string]string
		gitRepo bool
		// deploys maps each deploy, its folder and then its arguments, to the apps it deploys.
		deploys map[string]string
	}{
		{"every folder with an app is deployed", project(web, orders), false, map[string]string{".": "orders web", ". web": "orders web", ". web=./orders": "web"}},
		{"holon.yaml need only name the installation", project(manifest(originOnly), web, orders), false, map[string]string{".": "orders web", "orders": "orders", "web": "orders web"}},
		{"an app in a checkout is named by its folder and brings the siblings it requires", project(web, orders), true, map[string]string{"web": "orders web"}},
		{"holon.yaml that lists apps deploys no other", project(manifest("apps:\n  - name: web\n    path: web\n"), web, orders, pythonApp("web/orders", "nested-orders", "")), false, map[string]string{".": "web", "web": "web"}},
		{"a source is deployed from anywhere", project(orders, map[string]string{"empty/README": ""}), false, map[string]string{"empty orders=../orders": "orders"}},
		{"a broken holon.yaml above the app is reported", project(manifest("origin: [invalid\n"), orders), false, map[string]string{"orders": ""}},
	} {
		for deploy, want := range tc.deploys {
			t.Run(tc.name+" "+deploy, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					root := must(filepath.EvalSymlinks(t.TempDir()))(t)
					for _, files := range tc.files {
						testfiles.Write(t, root, files)
					}
					if tc.gitRepo {
						git(t, root, "init")
					}
					h := newRunHarness(t)
					serveBuilds(t, h)
					deployed := serveProduction(t, h)
					h.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "orders"}, func(w http.ResponseWriter, _ *http.Request) {
						writeJSON(w, json.RawMessage(servedContract))
					}, protocol.ToolGetAppContract)
					h.start(t)
					if tc.files[0][manifestFileName] == originOnly {
						testfiles.Write(t, h.run.Auth.ConfigDir, map[string]string{"config.json": `{"origin":"https://wrong.example"}`})
					}
					args := strings.Fields(deploy)
					t.Chdir(filepath.Join(root, args[0]))
					err := executeCommand(t.Context(), append([]string{"deploy"}, args[1:]...), nil, nil, h.run)
					if want == "" {
						if err == nil || !strings.Contains(err.Error(), manifestFileName) {
							t.Fatalf("error = %v, want one naming %s", err, manifestFileName)
						}
						return
					}
					ok(t, err)
					var names []string
					for _, app := range *deployed {
						names = append(names, app.Name)
					}
					if slices.Sort(names); strings.Join(names, " ") != want {
						t.Fatalf("deployed %v, want %s", names, want)
					}
				})
			})
		}
	}
}

func TestDeployDeclaresWhatTheAppsAnswer(t *testing.T) {
	const declared = `{"settings":[{"name":"HOST"},{"name":"TOKEN"}],"egress":[{"host":"{HOST}","ports":[443]}],"requires":{"orders":{}}}`
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		testfiles.Write(t, root, map[string]string{
			manifestFileName:          "apps:\n- name: orders\n  path: orders\n- name: python\n  path: python\n- name: typescript\n  path: typescript\n",
			"orders/package.json":     sourcePackage,
			"orders/server.ts":        `import { McpServer } from "@modelcontextprotocol/server"; export default new McpServer({ name: "example.com/orders", version: "1.0.0", description: "Orders" });`,
			"typescript/package.json": sourcePackage,
			"typescript/server.ts":    `import { McpServer } from "@modelcontextprotocol/server"; export default new McpServer({ name: "example.com/typescript", version: "1.0.0", description: "App" }, { capabilities: { extensions: { "sh.holon/app": ` + declared + ` } } });`,
			"python/pyproject.toml":   alphaProject,
			"python/uv.lock":          alphaLock,
			"python/server.py":        "from mcp.server import MCPServer\nfrom mcp.server.extension import Extension\nclass Declared(Extension):\n    identifier = 'sh.holon/app'\n    def settings(self):\n        return " + declared + "\nserver = MCPServer('example.com/python', version='1.0.0', description='App', extensions=[Declared()])\n",
		})
		h := newRunHarness(t)
		serveBuilds(t, h)
		deployed := serveProduction(t, h)
		h.start(t)
		h.read = startApp(t)
		ok(t, executeCommand(t.Context(), []string{"deploy", "--file", filepath.Join(root, manifestFileName)}, nil, nil, h.run))
		for _, app := range *deployed {
			want := protocol.BuildRuntime{Port: 3000, Env: map[string]protocol.Input{}, EnvTemplates: map[string]protocol.Template{}, Args: []protocol.Template{}}
			if app.Name != "orders" {
				want.Env = map[string]protocol.Input{"HOST": {}, "TOKEN": {}}
				want.Egress, want.Requires = protocol.Egress{{Host: "{HOST}", Ports: []int32{443}}}, []string{"orders"}
			}
			if got, want := string(must(json.Marshal(app.BuildRuntime))(t)), string(must(json.Marshal(want))(t)); got != want {
				t.Errorf("%s runs with %s, want %s", app.Name, got, want)
			}
		}
		if len(*deployed) != 3 {
			t.Fatalf("deployed %+v", *deployed)
		}
	})
}

// Holon starts the apps, so this machine needs neither their toolchains nor their dependencies, and need not run Linux.
func TestDevAndDeployStartNoAppOnThisMachine(t *testing.T) {
	t.Setenv("PATH", "")
	t.Cleanup(func() { build.Default.GOOS = runtime.GOOS })
	build.Default.GOOS = "darwin"
	files := []map[string]string{pythonApp("orders", "orders", ""), {
		manifestFileName:          "apps:\n- name: orders\n  path: orders\n- name: shop\n  path: shop\n- name: web\n  path: web\n",
		"web/package.json":        sourcePackage,
		"web/server.ts":           callingServer + "// " + answering("web", `"requires":{"orders":{}}`) + "\n",
		"shop/go.mod":             "module example.com/shop\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
		"shop/cmd/calls_linux.go": "package cmd\n\nimport _ \"example.com/shop/holon/orders\"\n",
		"shop/server.go": "package main\n// " + answering("shop", `"requires":{"orders":{}}`) + `
import (
	_ "example.com/shop/cmd"
	holon "github.com/holon-sh/sdk-go"
)
var app = holon.NewApp(holon.AppConfig{Requires: map[string]holon.Requirement{"orders": {}}})
`,
	}}
	check := func(t *testing.T, h *runHarness, apps []protocol.App) {
		t.Helper()
		h.mu.Lock()
		defer h.mu.Unlock()
		var reads []string
		for _, spec := range h.reads {
			reads = append(reads, fmt.Sprintf("%s lists %d with %d contracts", spec.App, len(spec.Read), len(spec.Dependencies)))
		}
		slices.Sort(reads)
		if want := []string{"orders lists 0 with 0 contracts", "orders lists 3 with 0 contracts", "shop lists 0 with 1 contracts", "web lists 0 with 0 contracts"}; !slices.Equal(reads, want) {
			t.Errorf("Holon was asked for %q, want %q", reads, want)
		}
		for _, name := range []string{"shop", "web"} {
			if app := apps[slices.IndexFunc(apps, func(a protocol.App) bool { return a.Name == name })]; !slices.Equal(app.Requires, []string{"orders"}) {
				t.Errorf("%s runs as %+v", name, app)
			}
		}
	}
	t.Run("deploy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := t.TempDir()
			for _, some := range files {
				testfiles.Write(t, root, some)
			}
			h := newRunHarness(t)
			builds := serveBuilds(t, h)
			deployed := serveProduction(t, h)
			h.start(t)
			ok(t, executeCommand(t.Context(), []string{"deploy", "--file", filepath.Join(root, manifestFileName)}, nil, nil, h.run))
			check(t, h, *deployed)
			for _, build := range builds.calls {
				if !slices.ContainsFunc(h.reads, func(read runtimecontract.BuildSpec) bool {
					return read.App == build.spec.App && read.SourceDigest == build.spec.SourceDigest
				}) {
					t.Errorf("%s was built from another source than it was read from", build.spec.App)
				}
			}
		})
	})
	t.Run("dev", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newReloadFixture(t, true, files...)
			f.start()
			f.watching()
			ok(t, f.stop())
			check(t, f.harness, f.served)
		})
	})
}

// A Go app compiles only with the contracts of the apps that it calls, and those of a new project are not on the installation.
func TestGoAppCallsAnImageOfItsProject(t *testing.T) {
	var served typegen.Served
	ok(t, json.Unmarshal([]byte(servedContract), &served))
	stored := must(served.Document("worker"))(t)
	project := func(t *testing.T, root string, h *runHarness, contract bool) {
		image := testRegistry + "/bare@" + h.registry.addImage("bare", ocispec.ImageConfig{}, "original image").Digest.String()
		if contract {
			image = publishTypeMetadata(t, h.registry, testRegistry, "worker", stored.Metadata)
		}
		testfiles.Write(t, root, map[string]string{
			manifestFileName: "apps:\n- name: shop\n  path: shop\n- name: worker\n  image: " + image + "\n",
			"shop/go.mod":    "module example.com/shop\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
			"shop/app.go": "package main\n// " + answering("shop", `"requires":{"worker":{}}`) + `
import (
	_ "example.com/shop/holon/worker"
	holon "github.com/holon-sh/sdk-go"
)
var app = holon.NewApp(holon.AppConfig{Requires: map[string]holon.Requirement{"worker": {}}})
`,
		})
	}
	check := func(t *testing.T, h *runHarness) {
		t.Helper()
		h.mu.Lock()
		defer h.mu.Unlock()
		if len(h.reads) != 1 || !bytes.Contains(h.reads[0].Dependencies["worker"], []byte(`"lookup"`)) {
			t.Errorf("Holon was asked to read %+v", h.reads)
		}
	}
	for name, sessions := range map[string]int{"with its contract": 0, "without a contract": 1} {
		t.Run("deploy an image "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, root := newRunHarness(t), t.TempDir()
				project(t, root, h, sessions == 0)
				builds, deployed := serveBuilds(t, h), serveProduction(t, h)
				h.start(t)
				ok(t, executeCommand(t.Context(), []string{"deploy", "--file", filepath.Join(root, manifestFileName)}, nil, nil, h.run))
				check(t, h)
				if len(*deployed) != 2 || builds.sessions != sessions || builds.deleted != sessions {
					t.Errorf("deployed %d apps, and started %d sessions and deleted %d to read worker, want %d", len(*deployed), builds.sessions, builds.deleted, sessions)
				}
			})
		})
	}
	t.Run("dev", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f := newReloadFixture(t, true)
			project(t, f.root, f.harness, true)
			f.start()
			f.watching()
			ok(t, f.stop())
			check(t, f.harness)
		})
	})
}

func TestDeployBuildsTheNamedEntry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		testfiles.Write(t, root, pythonApp("orders", "orders", ""))
		testfiles.Write(t, root, map[string]string{
			"orders/app.py": "helper = 1\n", "orders/tools/main.py": "", "orders/.gitignore": "dist\n", "orders/dist/index.js": "",
			"orders/package.json": `{"main":"dist/index.js"}`, "orders/src/index.ts": "", "orders/go.mod": "module example.com/orders\n", "orders/cmd/gateway/main.go": "package main\n",
		})
		h := newRunHarness(t)
		builds := serveBuilds(t, h)
		serveProduction(t, h)
		h.start(t)
		var built []string
		for _, entry := range []string{"server.py", "tools/main.py", "src/index.ts", "cmd/gateway/main.go"} {
			testfiles.Write(t, root, map[string]string{manifestFileName: "apps:\n- name: orders\n  path: orders/" + entry + "\n"})
			for _, args := range [][]string{{"--file", filepath.Join(root, manifestFileName)}, {"orders=" + filepath.Join(root, "orders", entry)}} {
				ok(t, executeCommand(t.Context(), append([]string{"deploy"}, args...), nil, nil, h.run))
				built = append(built, entry)
			}
		}
		for i, build := range builds.calls {
			if build.spec.Entry != built[i] || build.files["app.py"] == nil || build.files[built[i]] == nil {
				t.Errorf("built %q of %d files, want %s", build.spec.Entry, len(build.files), built[i])
			}
		}
		if len(builds.calls) != len(built) {
			t.Errorf("%d builds, want %d", len(builds.calls), len(built))
		}
		if err := executeCommand(t.Context(), []string{"deploy", "orders=" + filepath.Join(root, "orders/dist/index.js")}, nil, nil, h.run); err == nil || !strings.Contains(err.Error(), "source has no dist/index.js, which .gitignore") {
			t.Errorf("deploy of an ignored entry = %v", err)
		}
	})
}

func TestDeployGoSourceApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		t.Setenv("PATH", "")
		root := filepath.Join(t.TempDir(), "orders")
		testfiles.Write(t, root, map[string]string{
			"go.mod":       "module example.com/orders\n\nrequire github.com/holon-sh/sdk-go v0.0.1\n",
			"package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"^0.0.1"}}`,
			"server.go": `package main

import holon "github.com/holon-sh/sdk-go"

var app = holon.NewApp(holon.AppConfig{PageDir: "dist"})
`,
		})
		h := newRunHarness(t)
		builds := serveBuilds(t, h)
		deployed := serveProduction(t, h)
		h.start(t)

		ok(t, executeCommand(t.Context(), []string{"deploy", "orders=" + root}, nil, nil, h.run))
		builds.mu.Lock()
		defer builds.mu.Unlock()
		if builds.sessions != 0 {
			t.Fatalf("Go deploy created %d sessions, want 0", builds.sessions)
		}
		if len(*deployed) != 1 || len(builds.calls) != 1 {
			t.Fatalf("deployed %d apps from %d builds, want 1 app from 1 single-pass build", len(*deployed), len(builds.calls))
		}
		build := builds.calls[0]
		labels := map[string]string{"io.modelcontextprotocol.server.name": "io.github.acme/orders", ocispec.AnnotationTitle: "io.github.acme/orders", ocispec.AnnotationVersion: "1.0.0", ocispec.AnnotationDescription: "App", ocispec.AnnotationURL: ""}
		if want := (runtimecontract.BuildSpec{App: "orders", SourceDigest: build.spec.SourceDigest, Page: true, Labels: labels}); !reflect.DeepEqual(build.spec, want) {
			t.Errorf("build request = %+v, want %+v", build.spec, want)
		}
	})
}
