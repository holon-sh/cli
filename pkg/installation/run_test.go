package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/charmbracelet/x/ansi"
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
		contractRan, checkRan                           *runtimecontract.Ran
		session                                         bool
	}{
		{name: "start script", command: "dev", pkg: `{"private":true,"main":"index.js"}`},
		{name: "registry off", command: "deploy", prefix: "registry.example/apps"},
		{name: "unsupported recipe", command: "deploy", files: map[string]string{"bun.lock": ""}},
		{name: "contract diagnostic", command: "deploy", session: true, contractRan: &runtimecontract.Ran{ExitCode: 2, Stderr: "server.js: the server raised ValueError\n"}, want: "server.js: the server raised ValueError"},
		{name: "serves nothing", command: "deploy", session: true, contractRan: &runtimecontract.Ran{ExitCode: 4, Stderr: "server.js: define app"}, want: "serves no MCP (server.js: define app)"},
		{name: "build failure", command: "deploy", session: true, failure: `{"error":{"code":"invalid_request","message":"the install or build failed: exit status 1"},"output":"npm error missing: fixture-package\n"}`, want: "npm error missing: fixture-package"},
		{name: "type check", command: "deploy", session: true, checkRan: &runtimecontract.Ran{ExitCode: 2, Stdout: "server.js(1,7): error TS2322: Type 'string' is not assignable to type 'number'.\n"}, want: "server.js(1,7): error TS2322"},
		{name: "source changed", command: "deploy", session: true, edit: "logic.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				testfiles.Write(t, root, map[string]string{"package.json": cmp.Or(tc.pkg, sourcePackage), "server.js": `export const mcp = 1`})
				testfiles.Write(t, root, tc.files)
				h := newRunHarness(t)
				builds := serveBuilds(t, h)
				builds.failure, builds.contractRan, builds.checkRan = tc.failure, tc.contractRan, tc.checkRan
				if tc.edit != "" {
					builds.duringFreeze = func() { testfiles.Write(t, root, map[string]string{tc.edit: "edited"}) }
				}
				h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: testOrigin, UID: "test-installation"}, ImageRepositoryPrefix: tc.prefix})
				})
				h.control.on(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, protocol.SessionResponse{}) }, protocol.ToolGetSession)
				h.start(t)
				var stderr bytes.Buffer
				if err := executeCommand(t.Context(), []string{tc.command, "alpha=" + root}, nil, &stderr, h.run); err == nil || tc.want != "" && !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("error=%v stderr=%q, want %q", err, stderr.String(), tc.want)
				}
				builds.mu.Lock()
				defer builds.mu.Unlock()
				if (builds.sessions != 0) != tc.session || builds.deleted != builds.sessions {
					t.Fatalf("build sessions created %d, deleted %d; want one created and deleted: %t", builds.sessions, builds.deleted, tc.session)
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
		document := descriptorDocument("prod")
		document["icons"] = []any{map[string]any{"src": "https://example.com/icon.png", "theme": "light"}}
		document["packages"].([]any)[0].(map[string]any)["environmentVariables"] = []any{map[string]any{"name": "TOKEN", "isSecret": true, "isRequired": true}}
		document["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": map[string]any{"requires": map[string]any{"worker": map[string]any{}}}}}
		rawDoc, _ := json.Marshal(document)
		testfiles.Write(t, root, map[string]string{
			"server.json": string(rawDoc), "server.js": "export const mcp = 1", "pnpm-lock.yaml": "", ".holon/app.txt": "application file",
			"package.json": `{"private":true,"packageManager":"pnpm@10.34.9","scripts":{"build":"vite build"},"dependencies":{"holon-sh":"^0.0.1"}}`,
		})
		var mu sync.Mutex
		var existing, loseResponse bool
		var desired, written, released []protocol.App
		var sent *protocol.Revision
		var conflict, rolloutFailure, failedOperation string
		revision := 7
		h := newRunHarness(t)
		h.grantHost = "admin." + testHost
		worker := h.registry.add("source", "manifests", ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", []ocispec.Descriptor{h.registry.addImage("source", ocispec.ImageConfig{}, "original image")}, nil))
		manifestPath := filepath.Join(root, "holon.yaml")
		ok(t, os.WriteFile(manifestPath, []byte("apps:\n  - name: prod\n    mount: /\n    path: .\n  - name: worker\n    image: registry.example/source@"+worker.Digest.String()+"\n"), 0o644))
		builds := serveBuilds(t, h)
		h.control.onMatch(map[string]string{"session": "production"}, func(w http.ResponseWriter, r *http.Request) {
			assertOrigin(t, r, "admin."+testHost)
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
				gen, conds := int64(revision), []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}}
				if rolloutFailure != "" {
					conds = []protocol.Condition{
						{Type: protocol.ConditionReady, Status: "False", Reason: protocol.ReasonProgressDeadline, Message: "prod: unready replacement"},
						{Type: protocol.ConditionAvailable, Status: "True"},
					}
					if rolloutFailure == "superseded" {
						gen++
						desired[1].Port = 4001
					}
				}
				session := protocol.SessionResponse{Name: "production", UID: "production-uid", Apps: desired, Generation: gen, Revision: strconv.Itoa(revision), Conditions: conds}
				if failedOperation != "" && toolArgs(r)["revision"] != nil {
					session.Apps, session.Operation = released, &protocol.LifecycleOperation{ID: failedOperation}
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
				written, released = input.Desired.Apps, slices.Clone(desired)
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
		build := builds.calls[slices.IndexFunc(builds.calls, func(c buildCall) bool { return c.build.Freeze != nil })]
		if builds.sessions != 1 || builds.deleted != 1 || !build.build.Page || build.build.Freeze.Labels["io.modelcontextprotocol.server.name"] != "io.github.acme/prod" || string(build.files[".holon/app.txt"]) != "application file" || !hasClient(build.files, "generated/holon-sh", "lookup") ||
			slices.ContainsFunc(builds.calls, func(c buildCall) bool { return c.build.Freeze == nil && c.build.Page }) ||
			!slices.ContainsFunc(builds.calls, func(c buildCall) bool {
				return c.build.Freeze == nil && c.build.Run != nil && string(c.files[".holon/app.txt"]) == "application file"
			}) {
			t.Fatalf("%d build sessions, deleted %d times, build calls %+v", builds.sessions, builds.deleted, builds.calls)
		}
		builds.mu.Unlock()
		index := deployedIndex(t, h.registry, initial[slices.IndexFunc(initial, func(a protocol.App) bool { return a.Name == "prod" })].Image)
		if len(index.Manifests) != 2 || !reflect.DeepEqual(index.Manifests[0], build.image) || index.Manifests[1].ArtifactType != ociimage.ContractMediaType || index.Annotations[ociimage.DigestAnnotation] == "" ||
			!reflect.DeepEqual(index.Manifests[1].Platform, &ocispec.Platform{OS: "unknown", Architecture: "unknown"}) {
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
			{"progress deadline", "", "prod: unready replacement"}, {"superseded", "", "superseded"},
			{"rolled back", "deploy", "prod: no such file"}, {"superseded by a failed deploy", "later", "superseded"},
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

func remoteApp(name, url string, inherited bool) protocol.App {
	return protocol.App{Name: name, Inherited: inherited, Remote: &protocol.Remote{URL: url}, Access: &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}}
}

func rolloutSession(name string, revision int64, apps []protocol.App, ready bool) protocol.SessionResponse {
	cond := protocol.Condition{Type: protocol.ConditionReady, Status: protocol.ConditionFalse, Reason: "Provisioning"}
	if ready {
		cond = protocol.Condition{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}
	}
	return protocol.SessionResponse{Name: name, UID: name + "-uid", Generation: revision, Revision: strconv.FormatInt(revision, 10), Apps: apps, Conditions: []protocol.Condition{cond}}
}

func TestWaitSessionReadyScoping(t *testing.T) {
	t.Parallel()
	hosted, other := remoteApp("hosted", "https://hosted.example/mcp", false), remoteApp("other", "https://other.example/mcp", false)
	hostedV2, otherV2 := remoteApp("hosted", "https://hosted-v2.example/mcp", false), remoteApp("other", "https://other-v2.example/mcp", false)
	deploy, remove := []string{"deploy", "hosted=https://hosted.example/mcp"}, []string{"app", "remove", "hosted", "--env", "prod"}
	with, without := []protocol.App{hosted, other}, []protocol.App{other}

	for _, tc := range []struct {
		name                    string
		args                    []string
		current, accepted, next []protocol.App
		wantErr                 string
	}{
		{"unrelated app updated after operation clears", deploy, without, with, []protocol.App{hosted, otherV2}, ""},
		{"deployed app replaced after operation clears", deploy, without, with, []protocol.App{hostedV2, other}, "superseded"},
		{"unrelated app updated during removal", remove, with, without, []protocol.App{otherV2}, ""},
		{"removed app deployed again during removal", remove, with, without, []protocol.App{hostedV2, other}, "superseded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newRunHarness(t)
				h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
					switch toolName(r) {
					case protocol.ToolUpdateSession:
						s := rolloutSession(protocol.ProductionName, 2, tc.accepted, false)
						s.Operation = &protocol.LifecycleOperation{ID: "op-1"}
						writeJSON(w, s)
					case protocol.ToolGetSession:
						if toolArgs(r)["revision"] == nil {
							writeJSON(w, rolloutSession(protocol.ProductionName, 1, tc.current, true))
							return
						}
						writeJSON(w, rolloutSession(protocol.ProductionName, 3, tc.next, true))
					}
				}, protocol.ToolGetSession, protocol.ToolUpdateSession)
				h.start(t)
				err := executeCommand(t.Context(), tc.args, nil, nil, h.run)
				if (err != nil) != (tc.wantErr != "") || tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
			})
		})
	}

	t.Run("detached dev ignores inherited production changes", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const session = "gentle-otter-482"
			h := newRunHarness(t)
			h.control.on(func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, rolloutSession(session, 1, []protocol.App{hosted, remoteApp("prod-only", "https://v1.example/mcp", true)}, false))
			}, protocol.ToolCreateSession)
			h.control.onMatch(map[string]string{"session": session}, func(w http.ResponseWriter, _ *http.Request) {
				s := rolloutSession(session, 2, []protocol.App{hosted, remoteApp("prod-only", "https://v2.example/mcp", true)}, true)
				s.ExpiresAt = "2030-01-02T00:00:00Z"
				writeJSON(w, s)
			}, protocol.ToolGetSession)
			h.start(t)
			ok(t, executeCommand(t.Context(), []string{"dev", "hosted=https://hosted.example/mcp", "--detach"}, nil, nil, h.run))
		})
	})
}

func TestReplaceExecutionWaitsOnActiveLifecycle(t *testing.T) {
	t.Parallel()
	hostedV1, hostedV2 := remoteApp("hosted", "https://v1.example/mcp", false), remoteApp("hosted", "https://v2.example/mcp", false)
	hostedV3 := remoteApp("hosted", "https://v3.example/mcp", false)
	otherV1, otherV2 := remoteApp("other", "https://other-v1.example/mcp", false), remoteApp("other", "https://other-v2.example/mcp", false)
	sess := func(rev int64, apps []protocol.App, phase string) protocol.SessionResponse {
		s := rolloutSession(protocol.ProductionName, rev, apps, true)
		if phase != "" {
			s.Operation = &protocol.LifecycleOperation{ID: "other-op"}
			s.Lifecycle = &protocol.LifecycleStatus{ID: "other-op", Phase: phase}
		}
		return s
	}

	for _, tc := range []struct {
		name                      string
		duringConflict, afterWait protocol.SessionResponse
		wantErr                   string
		wantUpdates               int
	}{
		{"unrelated active lifecycle succeeds then retry commits", sess(2, []protocol.App{hostedV1, otherV2}, "Running"), sess(3, []protocol.App{hostedV1, otherV2}, protocol.PhaseSucceeded), "", 2},
		{"conflicting app changed during active lifecycle aborts", sess(2, []protocol.App{hostedV2, otherV1}, "Running"), sess(3, []protocol.App{hostedV2, otherV1}, ""), "another deploy changed hosted", 1},
		{"desired state already live after wait succeeds", sess(2, []protocol.App{hostedV3, otherV1}, "Running"), sess(3, []protocol.App{hostedV3, otherV1}, protocol.PhaseSucceeded), "", 1},
		{"failed lifecycle does not wait", sess(2, []protocol.App{hostedV1, otherV1}, protocol.PhaseFailed), protocol.SessionResponse{}, "Conflict", 1},
		{"non-lifecycle conflict fails immediately", sess(1, []protocol.App{hostedV1, otherV1}, ""), protocol.SessionResponse{}, "Conflict", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h := newRunHarness(t)
				var updates int
				h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
					switch toolName(r) {
					case protocol.ToolGetSession:
						switch {
						case updates == 0:
							writeJSON(w, sess(1, []protocol.App{hostedV1, otherV1}, ""))
						case toolArgs(r)["revision"] == nil:
							writeJSON(w, tc.duringConflict)
						default:
							writeJSON(w, tc.afterWait)
						}
					case protocol.ToolUpdateSession:
						if updates++; updates == 1 {
							w.WriteHeader(http.StatusConflict)
							return
						}
						var input protocol.UpdateSessionRequest
						ok(t, json.NewDecoder(r.Body).Decode(&input))
						if input.ExpectedRevision != "3" {
							t.Errorf("retry expectedRevision = %q, want 3", input.ExpectedRevision)
						}
						writeJSON(w, sess(4, append([]protocol.App{otherV2}, input.Desired.Apps...), ""))
					}
				}, protocol.ToolGetSession, protocol.ToolUpdateSession)
				h.start(t)
				err := executeCommand(t.Context(), []string{"deploy", "hosted=https://v3.example/mcp"}, nil, nil, h.run)
				if (err != nil) != (tc.wantErr != "") || tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) || updates != tc.wantUpdates {
					t.Fatalf("err=%v updates=%d, want err=%q updates=%d", err, updates, tc.wantErr, tc.wantUpdates)
				}
			})
		})
	}
}

func TestDeployCancellationReporting(t *testing.T) {
	t.Parallel()
	v1 := []protocol.App{remoteApp("hosted", "https://v1.example/mcp", false)}
	v2 := []protocol.App{remoteApp("hosted", "https://v2.example/mcp", false)}
	rolling, pending, failed := rolloutSession(protocol.ProductionName, 2, v2, false), rolloutSession(protocol.ProductionName, 2, v2, false), rolloutSession(protocol.ProductionName, 2, v2, false)
	pending.Operation = &protocol.LifecycleOperation{ID: "deploy-op"}
	failed.Conditions[0].Reason = protocol.ReasonProgressDeadline

	for _, tc := range []struct {
		name             string
		initial          []protocol.App
		accepted, probed *protocol.SessionResponse // the answers to the update and to the check of a canceled one, if any
		wantErr          string
		wantState        ansi.ProgramState
		wantShown        string // the error if empty
	}{
		{"waiting after commit", v1, &rolling, nil, "continues rolling out", ansi.ProgramStateIdle, ""},
		{"waiting with pending lifecycle", v1, &pending, nil, "lifecycle hooks are pending", ansi.ProgramStateIdle, ""},
		{"mid-update, committed", v1, nil, &rolling, "continues rolling out", ansi.ProgramStateIdle, ""},
		{"mid-update, committed and ready", v1, nil, new(rolloutSession(protocol.ProductionName, 2, v2, true)), "", ansi.ProgramStateDone, "Deployment ready"},
		{"mid-update, committed and failed", v1, nil, &failed, "session failed", ansi.ProgramStateError, ""},
		{"mid-update, not committed", v1, nil, new(rolloutSession(protocol.ProductionName, 2, v1, false)), "context canceled", ansi.ProgramStateIdle, "Canceled"},
		{"mid-update, unchanged ready redeploy", v2, nil, new(rolloutSession(protocol.ProductionName, 1, v2, true)), "context canceled", ansi.ProgramStateIdle, "Canceled"},
		{"mid-update, verification fails", v1, nil, nil, "outcome is unknown", ansi.ProgramStateIdle, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				h := newRunHarness(t)
				interrupt := func(w http.ResponseWriter, r *http.Request) {
					cancel()
					<-r.Context().Done()
					writeJSON(w, struct{}{})
				}
				var reads int
				h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
					switch toolName(r) {
					case protocol.ToolGetSession:
						if reads++; reads == 1 {
							writeJSON(w, rolloutSession(protocol.ProductionName, 1, tc.initial, true))
						} else if tc.accepted != nil {
							interrupt(w, r)
						} else if tc.probed != nil {
							writeJSON(w, *tc.probed)
						} else {
							w.WriteHeader(http.StatusServiceUnavailable)
						}
					case protocol.ToolUpdateSession:
						if tc.accepted != nil {
							writeJSON(w, *tc.accepted)
						} else {
							interrupt(w, r)
						}
					}
				}, protocol.ToolGetSession, protocol.ToolUpdateSession)
				h.start(t)
				tty := must(os.CreateTemp(t.TempDir(), "tty"))(t)
				defer tty.Close()
				config := h.run
				config.output, _ = newProgressOutput(io.Discard, tty, false, false)
				config.output.tty, config.output.stop = tty, make(chan struct{})
				config.apps = must(config.manifest.selectApps([]string{"hosted=https://v2.example/mcp"}))(t)
				err := runDeploy(ctx, io.Discard, config)
				if (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				config.output.finish(ctx, err, "Deployment ready")
				if tc.wantShown == "" {
					tc.wantShown = err.Error()
				}
				shown := string(must(os.ReadFile(tty.Name()))(t))
				if !strings.Contains(shown, setProgramStatus("", tc.wantShown, tc.wantState)) {
					t.Fatalf("terminal = %q, want %q", shown, tc.wantShown)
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

func TestStreamLogsResumesAfterOutages(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var loggedIn bool
		var refreshes int
		var polls []string
		var records []protocol.LogRecord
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
			var req struct{ Since, Before string }
			_ = json.NewDecoder(r.Body).Decode(&req)
			polls = append(polls, req.Since)
			sinceTime, _ := time.Parse(time.RFC3339Nano, req.Since)
			beforeTime, err := time.Parse(time.RFC3339Nano, req.Before)
			var page []protocol.LogRecord
			for _, rec := range records {
				rt, _ := time.Parse(time.RFC3339Nano, rec.Time)
				if !rt.Before(sinceTime) && (err != nil || rt.Before(beforeTime)) {
					page = append(page, rec)
				}
			}
			page = page[max(0, len(page)-2):]
			if len(polls) == 1 {
				records = append(records, logAt(-2*time.Second, "burst a"), logAt(-2*time.Second, "burst b"), logAt(-time.Second, "resumed"))
			}
			writeJSON(w, protocol.SessionLogs{Records: page})
		}, protocol.ToolGetLogs)
		h.start(t)
		loggedIn = true
		time.Sleep(time.Hour)
		base = time.Now().UTC().Truncate(time.Second)
		records = []protocol.LogRecord{logAt(-10*time.Minute, "too old"), logAt(-4*time.Second, "started"), logAt(-3*time.Second, "multi-line\n  continued")}
		client := must(NewClient(t.Context(), h.run.Auth))(t)
		defer client.Close()
		output := &observedOutput{onWrite: func(text string) {
			if strings.Contains(text, "resumed") {
				records = append(records, logAt(0, "tied a"), logAt(0, "tied b"))
			}
			if strings.Contains(text, "tied b") {
				cancel()
			}
		}}
		input := protocol.SessionLogsRequest{Session: "alpha", Since: "5m"}
		started := time.Now().Add(-5 * time.Minute)
		if err := client.StreamLogs(ctx, input, output); !errors.Is(err, context.Canceled) {
			t.Fatalf("stream error = %v", err)
		}
		if len(polls) < 5 {
			t.Fatalf("polled since = %q, want pagination across bursts", polls)
		}
		first, _ := time.Parse(time.RFC3339Nano, polls[0])
		last, _ := time.Parse(time.RFC3339Nano, polls[len(polls)-1])
		if !first.Equal(started) || !last.After(started) {
			t.Fatalf("polled since = %q, started = %s", polls, started.Format(time.RFC3339Nano))
		}
		got := output.String()
		if strings.Contains(got, "too old") {
			t.Fatalf("output included log before --since: %q", got)
		}
		prev := -1
		for _, line := range []string{"started\n", "multi-line\n  continued\n", "burst a\n", "burst b\n", "resumed\n", "tied a\n", "tied b\n"} {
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
					if tc.name == "JSON" {
						created.Apps = append(created.Apps, protocol.App{Name: "agent"})
					}
					writeJSON(w, created)
				}, protocol.ToolCreateSession)
				h.control.onMatch(map[string]string{"session": "gentle-otter-482"}, func(w http.ResponseWriter, _ *http.Request) {
					ready := created
					ready.Endpoints = []protocol.SessionEndpoint{{Name: "echo", URL: "https://preview.example/mcp/echo"}}
					ready.Conditions = []protocol.Condition{{Type: protocol.ConditionReady, Status: "True"}}
					switch tc.name {
					case "cancelled startup":
						cancel()
						ready.Conditions = nil
					case "failed named session":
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
					if r.Header.Get("Authorization") != "Bearer access-token" {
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
					audience, _ := protocol.SessionAudience(testOrigin, protocol.ModeDevelopment, "gentle-otter-482")
					if len(result.Endpoints) != 1 || result.Endpoints[0].URL != "https://preview.example/mcp/echo" ||
						!reflect.DeepEqual(result.Pages, []protocol.SessionEndpoint{{Name: "echo", URL: audience + "/echo/"}}) {
						t.Fatalf("detached JSON = %+v", result)
					}
					if building, ready := `{"app":"echo","state":"building"}`+"\n", `{"app":"echo","state":"ready","seconds":`; !strings.Contains(progress.String(), building) || !strings.Contains(progress.String(), ready) {
						t.Fatalf("progress = %s", progress.String())
					}
				default:
					if err != nil || !strings.Contains(output.String(), "Expires  2030-01-02T00:00:00Z") {
						t.Fatalf("detached session = %v, output=%s", err, output.String())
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

func TestDeployBindingsAndProvider(t *testing.T) {
	t.Parallel()
	const (
		validProvider   = `{"serverInfo":{"name":"example.com/db","version":"1","description":"db"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"bind","inputSchema":{"type":"object","properties":{}},"outputSchema":{"type":"object","properties":{"env":{"type":"object"},"egress":{"type":"array"}}}},{"name":"unbind","inputSchema":{"type":"object","properties":{}}}]}]}}}`
		invalidProvider = `{"serverInfo":{"name":"example.com/db","version":"1","description":"db"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"bind","inputSchema":{"type":"object","properties":{}}}]}]}}}`
	)
	setup := func(t *testing.T, manifest, contract string, existing ...protocol.App) (*runHarness, *buildFixture, string, *[]protocol.App) {
		t.Helper()
		root := t.TempDir()
		testfiles.Write(t, root, pythonApp("db", "db", `"binding":true`))
		testfiles.Write(t, root, pythonApp("consumer", "consumer", `"bindings":["db"]`))
		testfiles.Write(t, root, map[string]string{
			"holon.yaml": manifest, "consumer/hooks/pre-deploy.py": "def run() -> None:\n    pass\n",
			"consumer/pyproject.toml": "[project]\nname = \"consumer\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n",
		})
		h := newRunHarness(t)
		builds := serveBuilds(t, h)
		builds.contractByApp = map[string]*runtimecontract.Ran{"db": {Stdout: contract}}
		deployed := serveProduction(t, h, existing...)
		h.start(t)
		return h, builds, filepath.Join(root, "holon.yaml"), deployed
	}

	t.Run("valid deploy propagates bindings, controller-only access, and hook typecheck", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			h, builds, file, deployed := setup(t, "apps:\n  - name: db\n    path: db\n  - name: consumer\n    path: consumer\n", validProvider)
			var stdout bytes.Buffer
			ok(t, executeCommand(t.Context(), []string{"deploy", "--file", file, "consumer"}, &stdout, nil, h.run))
			byName := map[string]protocol.App{}
			for _, a := range *deployed {
				byName[a.Name] = a
			}
			if !byName["db"].Binding || !reflect.DeepEqual(byName["db"].Access, &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}}) ||
				!slices.Equal(byName["consumer"].Bindings, []string{"db"}) || !strings.Contains(stdout.String(), "Binding") || strings.Contains(stdout.String(), "/db/") {
				t.Fatalf("deployed=%+v stdout=%q", byName, stdout.String())
			}
			builds.mu.Lock()
			i := slices.IndexFunc(builds.calls, func(c buildCall) bool { return c.app == "consumer" && c.build.Freeze != nil })
			freeze := builds.calls[i]
			builds.mu.Unlock()
			if !slices.Contains(freeze.build.Run, "hooks/pre-deploy.py") || hasClient(freeze.files, "holon/apps/db", "") {
				t.Fatalf("consumer freeze = %+v", freeze)
			}
			for _, check := range []struct {
				app      string
				provider bool
				bindings []string
			}{{"db", true, nil}, {"consumer", false, []string{"db"}}} {
				rec, _, err := appartifact.Read(t.Context(), h.registry.fetch("holon/upload/"+check.app), h.registry.release(t, check.app))
				if err != nil || rec.Runtime.Binding != check.provider || !slices.Equal(rec.Runtime.Bindings, check.bindings) {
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
		name, manifest, contract, wantErr string
		existing                          []protocol.App
	}{
		{"invalid binding tools", "apps:\n  - name: db\n    path: db\n", invalidProvider, `tool "unbind"`, nil},
		{"non-binding in bindings", "apps:\n  - name: consumer\n    path: consumer\n", validProvider, "is not a binding", []protocol.App{{Name: "db", Image: "registry.example/db@sha256:" + strings.Repeat("a", 64), Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
		{"missing binding in production", "apps:\n  - name: consumer\n    path: consumer\n", validProvider, "has no runtime", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				h, _, file, _ := setup(t, tc.manifest, tc.contract, tc.existing...)
				if err := executeCommand(t.Context(), []string{"deploy", "--file", file}, nil, nil, h.run); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("deploy err = %v, want %q", err, tc.wantErr)
				}
			})
		})
	}
}

func TestTypesGenerateFromInstallation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		writeApp := func(t *testing.T, dir, req string) {
			testfiles.Write(t, dir, map[string]string{
				"server.json":  serverJSON("consumer", `"requires":{"`+req+`":{}},"bindings":["db"]`),
				"package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
			})
			testfiles.Write(t, filepath.Join(dir, "node_modules", "holon-sh"), map[string]string{"package.json": `{"name":"holon-sh","version":"0.0.1"}`})
		}
		h := newRunHarness(t)
		h.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "hosted"}, func(w http.ResponseWriter, r *http.Request) {
			assertOrigin(t, r, "admin."+testHost)
			writeJSON(w, json.RawMessage(servedContract))
		}, protocol.ToolGetAppContract)
		h.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "missing"}, func(w http.ResponseWriter, _ *http.Request) {
			http.NotFound(w, nil)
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

func TestDeployShipsSignatures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const sigBundle = `{"version":1,"files":{"server.ts":{"inspect":{"description":"Inspect order."}}}}`
		checkoutContract := `{"serverInfo":{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"inspect","inputSchema":{"type":"object"}}]}]}},"signatures":` + sigBundle + `}`
		root := t.TempDir()
		testfiles.Write(t, root, map[string]string{
			"holon.yaml":                 "apps:\n  - name: orders\n    path: apps/orders\n  - name: checkout\n    path: apps/checkout\n  - name: checkout-preview\n    path: apps/checkout\n",
			"apps/orders/package.json":   `{"private":true,"type":"module","dependencies":{"@modelcontextprotocol/server":"^2.6.0"}}`,
			"apps/orders/server.ts":      `import { McpServer } from "@modelcontextprotocol/server"; export default new McpServer({ name: "example.com/orders", version: "1.0.0" });`,
			"apps/orders/server.json":    `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`,
			"apps/checkout/package.json": `{"private":true,"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`,
			"apps/checkout/server.ts":    `import { App } from "holon-sh"; export default new App({});`,
			"apps/checkout/server.json":  serverJSON("checkout", `"requires":{"orders":{}}`),
		})
		h := newRunHarness(t)
		builds := serveBuilds(t, h)
		builds.contractByApp = map[string]*runtimecontract.Ran{
			"orders":           {Stdout: servedContract},
			"checkout":         {Stdout: checkoutContract},
			"checkout-preview": {Stdout: checkoutContract},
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
		defer builds.mu.Unlock()
		frozen := map[string]map[string][]byte{}
		for _, call := range builds.calls {
			if call.build.Freeze != nil {
				frozen[call.app] = call.files
			} else if call.app != "orders" && (!slices.Contains(call.build.Run, ".holon/tooling/extract.mjs") || !hasClient(call.files, "generated/holon-sh", "lookup")) {
				t.Fatalf("checkout extraction ran %v without its dependency's client", call.build.Run)
			}
		}
		for _, app := range []string{"checkout", "checkout-preview"} {
			if got := string(frozen[app][".holon/signatures.json"]); got != sigBundle {
				t.Fatalf("%s signatures = %q, want %q", app, got, sigBundle)
			}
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
		if len(*deployed) != 1 || len(builds.calls) != 2 {
			t.Fatalf("deployed %d apps from %d builds, want one from a contract and a build", len(*deployed), len(builds.calls))
		}
		contract, build := builds.calls[0], builds.calls[1]
		if want := (runtimecontract.Build{Source: contract.build.Source}); !reflect.DeepEqual(contract.build, want) {
			t.Errorf("contract request = %+v, want %+v", contract.build, want)
		}
		if want := (runtimecontract.Build{Source: build.build.Source, Page: true, Freeze: build.build.Freeze, Run: []string{"go", "vet", "-trimpath", "./..."}}); build.build.Freeze == nil || !reflect.DeepEqual(build.build, want) {
			t.Errorf("build request = %+v, want %+v", build.build, want)
		}
		if !hasClient(build.files, "generated/holon-ui", "lookup") {
			t.Error("the page build lacks its typed client")
		}
	})
}
