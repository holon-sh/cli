package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	testingclock "k8s.io/utils/clock/testing"
	"oras.land/oras-go/v2/content"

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
		base                                            *digest.Digest
		session                                         bool
	}{
		{name: "start script", command: "dev", pkg: `{"private":true,"main":"index.js"}`},
		{name: "registry off", command: "deploy", prefix: "registry.example/apps"},
		{name: "unsupported recipe", command: "deploy", files: map[string]string{"bun.lock": ""}},
		{name: "server under server/", command: "deploy", files: map[string]string{"server.js": "export default {}", "server/server.ts": "// mcp"}},
		{name: "contract diagnostic", command: "deploy", session: true, contractRan: &runtimecontract.Ran{ExitCode: 2, Stderr: "server.js: the server raised ValueError\n"}, want: "server.js: the server raised ValueError"},
		{name: "build failure", command: "deploy", session: true, failure: `{"error":{"code":"invalid_request","message":"the install or build failed: exit status 1"},"output":"npm error missing: fixture-package\n"}`, want: "npm error missing: fixture-package"},
		{name: "type check", command: "deploy", session: true, checkRan: &runtimecontract.Ran{ExitCode: 2, Stdout: "server.js(1,7): error TS2322: Type 'string' is not assignable to type 'number'.\n"}, want: "server.js(1,7): error TS2322"},
		{name: "missing base", command: "deploy", session: true, base: new(digest.FromString("missing"))},
		{name: "source changed", command: "deploy", session: true, edit: "logic.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			testfiles.Write(t, root, map[string]string{"package.json": cmp.Or(tc.pkg, sourcePackage), "server.js": `export const mcp = 1`})
			testfiles.Write(t, root, tc.files)
			h := newRunHarness(t)
			builds := serveBuilds(t, h)
			builds.failure, builds.contractRan, builds.checkRan = tc.failure, tc.contractRan, tc.checkRan
			if tc.edit != "" {
				builds.duringFreeze = func() { testfiles.Write(t, root, map[string]string{tc.edit: "edited"}) }
			}
			if tc.base != nil {
				builds.base = *tc.base
			}
			h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: h.server.URL, UID: "test-installation"}, ImageRepositoryPrefix: tc.prefix})
			})
			h.control.Handle([]string{protocol.ToolGetSession}, nil, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, protocol.SessionResponse{}) })
			h.control.Handle([]string{protocol.ToolUploadGrant}, nil, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, map[string]any{"grant": "grant-secret", "registry": "registry.example", "repositories": map[string]string{"alpha": "holon/upload/alpha"}, "expiresAt": time.Now().Add(time.Hour).Format(time.RFC3339)})
			})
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
	}
}

func TestRunDeployLifecycle(t *testing.T) {
	t.Parallel()
	checkout := t.TempDir()
	root := filepath.Join(checkout, "prod")
	document := descriptorDocument("prod")
	document["icons"] = []any{map[string]any{"src": "https://example.com/icon.png", "theme": "light"}}
	document["packages"].([]any)[0].(map[string]any)["environmentVariables"] = []any{map[string]any{"name": "TOKEN", "isSecret": true, "isRequired": true}}
	document["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": map[string]any{"requires": map[string]any{"worker": map[string]any{}}}}}
	writeDescriptor(t, filepath.Join(root, "server.json"), document)
	testfiles.Write(t, root, map[string]string{
		"server.js": "export const mcp = 1", "pnpm-lock.yaml": "", ".holon/app.txt": "application file", ".holon/build.json": "{}",
		"package.json": `{"private":true,"packageManager":"pnpm@10.34.9","scripts":{"build":"vite build"},"dependencies":{"holon-sh":"^0.0.1"}}`,
	})
	buildClock := testingclock.NewFakeClock(time.Unix(100, 0))
	var mu sync.Mutex
	var existing, forceConflict, loseResponse bool
	var desired protocol.AppsRequest
	var written []protocol.App
	var sent *protocol.Revision
	var rolloutFailure string
	revision := 7
	h := newRunHarness(t)
	worker := h.registry.addIndex("source", ocispec.ImageConfig{})
	manifestPath := filepath.Join(root, "holon.yaml")
	ok(t, os.WriteFile(manifestPath, []byte("apps:\n  - name: prod\n    mount: /\n    path: .\n  - name: worker\n    image: registry.example/source@"+worker.Digest.String()+"\n"), 0o644))
	builds := serveBuilds(t, h)
	builds.duringFreeze = func() { buildClock.Step(2 * time.Second) }
	h.control.Handle([]string{protocol.ToolUploadGrant}, nil, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "admin."+h.baseHost)
		var input protocol.UploadRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || len(input.Apps) == 0 {
			t.Fatalf("production upload = %#v, %v", input, err)
		}
		writeJSON(w, map[string]any{
			"grant": "grant-secret", "registry": "registry.example",
			"repositories": map[string]string{"prod": "holon/upload/prod", "hosted": "unused", "worker": "holon/upload/worker"},
			"expiresAt":    time.Now().Add(time.Hour).Format(time.RFC3339),
		})
	})
	h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": "production"}, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "admin."+h.baseHost)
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
					desired.Apps[1].Port = 4001
				}
			}
			writeJSON(w, protocol.SessionResponse{Name: "production", UID: "production-uid", Apps: desired.Apps, Generation: gen, Revision: strconv.Itoa(revision), Conditions: conds})
		case protocol.ToolUpdateSession:
			var input protocol.UpdateSessionRequest
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
				return
			}
			sent = input.Desired.Revision
			if forceConflict {
				forceConflict = false
				for i := range desired.Apps {
					if desired.Apps[i].Name == "prod" {
						desired.Apps[i].Port = 4000
					}
				}
				revision++
			}
			if existing && input.ExpectedRevision != strconv.Itoa(revision) || !existing && !input.CreateOnly {
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			written = input.Desired.Apps
			desired.Apps = append(slices.DeleteFunc(desired.Apps, func(a protocol.App) bool {
				return slices.ContainsFunc(written, func(u protocol.App) bool { return u.Name == a.Name })
			}), written...)
			existing = true
			revision++
			if loseResponse {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, protocol.SessionResponse{
				Name: "production", UID: "production-uid", Apps: desired.Apps, Generation: int64(revision), Revision: strconv.Itoa(revision),
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "False", Reason: "Provisioning"}},
			})
		}
	})
	h.start(t)
	runConfig := h.run
	runConfig.Clock = buildClock
	var output, diagnostics bytes.Buffer
	ok(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "hosted=https://mcp.example/mcp", "prod", "worker"}, &output, &diagnostics, runConfig))
	mu.Lock()
	initial := slices.Clone(desired.Apps)
	mu.Unlock()
	builds.mu.Lock()
	build := builds.calls[slices.IndexFunc(builds.calls, func(c buildCall) bool { return c.build.Freeze != nil })]
	wantPlan := runtimecontract.Plan{
		Install: runtimecontract.Install{Commands: [][]string{{"pnpm", "install", "--frozen-lockfile"}}},
		Prepare: [][]string{{"pnpm", "run", "build"}, {"rm", "-f", "node_modules/.modules.yaml", "node_modules/.pnpm-workspace-state-v1.json"}},
	}
	if builds.sessions != 1 || builds.deleted != 1 || !reflect.DeepEqual(build.plan, wantPlan) || string(build.files[".holon/app.txt"]) != "application file" || !hasClient(build.files, "generated/holon-sh", "lookup") ||
		slices.ContainsFunc(builds.calls, func(c buildCall) bool { return c.build.Freeze == nil && c.plan.Prepare != nil }) ||
		!slices.ContainsFunc(builds.calls, func(c buildCall) bool {
			return c.build.Freeze == nil && c.build.Run != nil && string(c.files[".holon/app.txt"]) == "application file"
		}) {
		t.Fatalf("%d build sessions, deleted %d times, build calls %+v", builds.sessions, builds.deleted, builds.calls)
	}
	builds.mu.Unlock()
	index, manifest, config := assembledImage(t, h.registry, initial[slices.IndexFunc(initial, func(a protocol.App) bool { return a.Name == "prod" })].Image)
	if manifest.Layers[1].Digest != digest.FromString("dependencies of prod") || len(config.RootFS.DiffIDs) != 3 || config.RootFS.DiffIDs[2] != digest.FromString("tar source of prod") {
		t.Fatalf("image layers %+v, diff IDs %v", manifest.Layers, config.RootFS.DiffIDs)
	}
	wantConfig := ocispec.ImageConfig{
		User: "10001:10001", WorkingDir: "/app/source", Entrypoint: []string{"node_modules/.bin/holon-serve", "server.js"},
		Env: []string{"HOLON_RELOAD_DIR=/app/source", "HOME=/tmp", "NODE_ENV=production", "PATH=/usr/local/bin:/usr/bin:/bin", "PYTHONUNBUFFERED=1"},
	}
	labels := config.Config.Labels
	config.Config.Labels = nil
	slices.Sort(config.Config.Env)
	if !reflect.DeepEqual(config.Config, wantConfig) || labels["io.modelcontextprotocol.server.name"] != "io.github.acme/prod" {
		t.Fatalf("image config %+v, labels %v", config.Config, labels)
	}
	if len(index.Manifests) != 2 || index.Manifests[1].ArtifactType != ociimage.ContractMediaType || index.Annotations[ociimage.DigestAnnotation] == "" ||
		!reflect.DeepEqual(index.Manifests[1].Platform, &ocispec.Platform{OS: "unknown", Architecture: "unknown"}) {
		t.Fatalf("image index %+v", index)
	}
	var release ocispec.Descriptor
	var releases int
	h.registry.mu.Lock()
	for name, item := range h.registry.items {
		if strings.HasPrefix(name, "holon/upload/prod/manifests/"+appartifact.ReleasePrefix) {
			releases++
			release = content.NewDescriptorFromBytes(item.mediaType, item.data)
		}
	}
	h.registry.mu.Unlock()
	if releases != 1 {
		t.Fatalf("releases = %d", releases)
	}
	prod := h.registry.fetch("holon/upload/prod")
	record, executable, err := appartifact.Read(t.Context(), prod, release)
	if err != nil || record.AppName != "prod" || !strings.HasSuffix(initial[1].Image, "@"+executable.Digest.String()) ||
		len(record.Runtime.Icons) != 1 || record.Runtime.Icons[0].Source != "https://example.com/icon.png" {
		t.Fatalf("release record %+v: %v", record, err)
	}
	if input := record.Runtime.Env["TOKEN"]; !input.IsSecret || !input.IsRequired {
		t.Fatal("secret declaration was lost")
	}
	if source, err := appartifact.SourceLayer(t.Context(), prod, executable); err != nil || source.Digest != digest.FromString("source of prod") {
		t.Fatalf("source layer %+v: %v", source, err)
	}
	if _, err := appartifact.SourceLayer(t.Context(), h.registry.fetch("source"), worker); !errors.Is(err, appartifact.ErrNoSource) {
		t.Fatalf("source layer of an image holon deploy did not build: %v", err)
	}
	if _, err := appartifact.SourceLayer(t.Context(), prod, index.Manifests[0]); !errors.Is(err, appartifact.ErrNoSource) {
		t.Fatalf("source layer of a plain manifest: %v", err)
	}
	if strings.Contains(diagnostics.String(), "Timing ") || !strings.Contains(diagnostics.String(), "prod ready") || strings.ContainsAny(diagnostics.String(), "\x1b\r") {
		t.Fatalf("compact deployment output: %q", diagnostics.String())
	}
	wantOutput := "Ready MCP tools (all apps) https://" + h.baseHost + "/mcp hosted MCP https://" + h.baseHost + "/mcp/hosted " +
		"prod Browser https://" + h.baseHost + "/ MCP https://" + h.baseHost + "/mcp/prod worker MCP https://" + h.baseHost + "/mcp/worker"
	if strings.Join(strings.Fields(output.String()), " ") != wantOutput {
		t.Fatalf("endpoint = %q", output.String())
	}
	output.Reset()
	diagnostics.Reset()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", checkout, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		return strings.TrimSpace(string(must(cmd.Output())(t)))
	}
	git("init")
	git("add", ".")
	git("commit", "-m", "deploy")
	head := git("rev-parse", "HEAD")
	testfiles.Write(t, checkout, map[string]string{"notes.md": "outside the app"})
	mu.Lock()
	desired.Apps[1].Image = strings.Replace(initial[1].Image, "registry.example/holon/upload/prod", "old-registry.example/prod", 1)
	mu.Unlock()
	ok(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "--verbose"}, &output, &diagnostics, runConfig))
	if !strings.Contains(diagnostics.String(), "Timing apps prepare contracts: ") || !strings.Contains(diagnostics.String(), "Timing prod build and upload: 2s") {
		t.Fatalf("verbose deployment hid build output or timings: %q", diagnostics.String())
	}
	mu.Lock()
	if desired.Apps[1].Image != initial[1].Image {
		t.Errorf("deployment retained an obsolete repository: %s", desired.Apps[1].Image)
	}
	if !reflect.DeepEqual(sent, &protocol.Revision{Commit: head}) {
		t.Errorf("deploy from a clean checkout sent revision %+v, want commit %s", sent, head)
	}
	forceConflict = true
	mu.Unlock()
	testfiles.Write(t, root, map[string]string{"notes.md": "inside the app"})
	if err := executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, runConfig); err == nil {
		t.Fatal("conditional conflict succeeded")
	}
	mu.Lock()
	if !reflect.DeepEqual(sent, &protocol.Revision{Commit: head, Dirty: true}) {
		t.Errorf("deploy from a changed checkout sent revision %+v, want commit %s and dirty", sent, head)
	}
	mu.Unlock()
	for _, sc := range []struct{ name, msg string }{{"progress deadline", "prod: unready replacement"}, {"superseded", ""}} {
		t.Run(sc.name, func(t *testing.T) {
			mu.Lock()
			forceConflict, rolloutFailure = false, sc.name
			mu.Unlock()
			output.Reset()
			if err := executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, runConfig); err == nil || sc.msg != "" && !strings.Contains(err.Error(), sc.msg) {
				t.Fatalf("rollout result: %v", err)
			}
			if output.Len() != 0 {
				t.Fatalf("failed rollout printed endpoints: %q", output.String())
			}
		})
	}
	for _, sc := range []string{"disjoint update", "lost accepted response"} {
		t.Run(sc, func(t *testing.T) {
			mu.Lock()
			desired, existing, rolloutFailure, forceConflict, loseResponse = protocol.AppsRequest{Apps: slices.Clone(initial)}, true, "", sc == "disjoint update", sc == "lost accepted response"
			mu.Unlock()
			rc := h.run
			rc.RegistryHTTPClient = httpClient(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("no access to unrelated application images")
			})
			ok(t, executeCommand(t.Context(), []string{"deploy", "hosted=https://updated.example/mcp"}, nil, nil, rc))
			mu.Lock()
			defer mu.Unlock()
			if len(written) != 1 || written[0].Name != "hosted" || written[0].Remote == nil || written[0].Remote.URL != "https://updated.example/mcp" {
				t.Fatalf("selected deployment wrote %#v, want only the updated hosted app", written)
			}
		})
	}
}

func TestStreamLogsResumesAfterOutages(t *testing.T) {
	t.Parallel()
	const (
		first  = "2026-11-07T10:00:00.1Z INFO alpha started \t\n"
		second = "2026-11-07T10:00:00.2Z INFO alpha multi-line\n  continued\n"
		third  = "2026-11-07T10:00:00.3Z INFO alpha resumed\n"
	)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var loggedIn bool
		var refreshes int
		var since []string
		mux := http.NewServeMux()
		newControlFixtures(t, mux).Handle([]string{protocol.ToolGetIdentity}, nil, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, map[string]any{"identity": map[string]any{"issuer": "https://identity.example", "subject": "user-1"}})
		})
		mountDeviceAuth(t, mux, func() string { return "https://apps.example.test/" }, nil, 120, 1, func(w http.ResponseWriter, _ *http.Request) {
			if !loggedIn {
				writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "expired", "refresh_token": "refresh", "expires_in": 60})
				return
			}
			if refreshes++; refreshes == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access", "expires_in": 3600})
		})
		mux.HandleFunc("GET /sessions/alpha/logs", func(w http.ResponseWriter, r *http.Request) {
			since = append(since, r.URL.Query().Get("since"))
			w.Header().Set(protocol.HeaderContentType, protocol.MIMETextPlain)
			body := first + second
			if len(since) > 1 {
				body += third
			}
			_, _ = io.WriteString(w, body)
		})
		transport := httpClient(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			return rec.Result(), nil
		})
		auth := ClientConfig{Origin: "https://apps.example.test", ConfigDir: t.TempDir(), HTTPClient: transport}
		ok(t, executeCommand(t.Context(), []string{"login", auth.Origin}, nil, nil, commandConfig{Auth: ClientConfig{ConfigDir: auth.ConfigDir, HTTPClient: transport}}))
		loggedIn = true
		time.Sleep(time.Hour)
		client := must(NewClient(t.Context(), auth))(t)
		output := &observedOutput{onWrite: func(text string) {
			if strings.Contains(text, "resumed") {
				cancel()
			}
		}}
		input := protocol.SessionLogsRequest{AppRequest: protocol.AppRequest{SessionRequest: protocol.SessionRequest{Session: "alpha"}}, Since: "5m"}
		if err := client.StreamLogs(ctx, input, output); !errors.Is(err, context.Canceled) {
			t.Fatalf("stream error = %v", err)
		}
		if !slices.Equal(since, []string{"5m", "2026-11-07T10:00:00.2Z"}) {
			t.Fatalf("resumed with since = %q", since)
		}
		if got := output.String(); strings.Count(got, "started \t\n") != 1 || strings.Count(got, "continued") != 1 || !strings.Contains(got, "resumed") {
			t.Fatalf("output = %q", got)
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
		{name: "failed named session", flags: []string{"--session", "gentle-otter-482"}, seconds: 86400, wantError: "install hook failed", stored: &protocol.AppAccess{Server: &protocol.AccessRule{}}},
		{name: "cancelled startup", seconds: 86400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRunHarness(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var deleted atomic.Bool
			created := protocol.SessionResponse{Name: "gentle-otter-482", UID: "preview-uid", Revision: "1", Generation: 1, ExpiresAt: "2030-01-02T00:00:00Z"}
			access := &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}
			if tc.stored != nil {
				access, created.Apps = tc.stored, []protocol.App{{Name: "echo", Remote: &protocol.Remote{URL: "https://upstream.example/mcp"}, Access: tc.stored}}
			}
			h.control.Handle([]string{protocol.ToolCreateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
				var req protocol.AppsRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.TTLSeconds == nil || *req.TTLSeconds != tc.seconds || len(req.Apps) != 1 || !reflect.DeepEqual(req.Apps[0].Access, access) {
					t.Errorf("detached request: %#v, %v", req, err)
				}
				created.Apps = req.Apps
				if tc.name == "JSON" {
					created.Apps = append(created.Apps, protocol.App{Name: "agent"})
				}
				writeJSON(w, created)
			})
			h.control.Handle([]string{protocol.ToolGetSession}, map[string]string{"session": "gentle-otter-482"}, func(w http.ResponseWriter, _ *http.Request) {
				ready := created
				ready.Endpoints = []protocol.SessionEndpoint{{Name: "echo", URL: "https://preview.example/mcp/echo"}}
				ready.Conditions = []protocol.Condition{{Type: protocol.ConditionReady, Status: "True"}}
				switch tc.name {
				case "cancelled startup":
					cancel()
					ready.Conditions = nil
				case "failed named session":
					ready.Operation = &protocol.LifecycleOperation{ID: "install"}
					ready.Lifecycle = &protocol.LifecycleStatus{ID: "install", Phase: "Failed", Message: "install hook failed"}
				}
				writeJSON(w, ready)
			})
			h.control.Handle([]string{protocol.ToolDeleteSession}, map[string]string{"session": "gentle-otter-482"}, func(w http.ResponseWriter, r *http.Request) {
				if args := toolArgs(r); args["skipHooks"] != true || args["expectedRevision"] != "1" {
					t.Errorf("cleanup must bypass hooks at the current revision: %v", args)
				}
				deleted.Store(true)
				writeJSON(w, protocol.DeleteSessionResult{Deleted: true})
			})
			h.mux.HandleFunc("HEAD /echo/", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer access-token" {
					w.WriteHeader(http.StatusUnauthorized)
				}
			})
			h.start(t)
			var output bytes.Buffer
			err := executeCommand(ctx, append([]string{"dev", "echo=https://upstream.example/mcp", "--detach"}, tc.flags...), &output, nil, h.run)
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
				audience, _ := protocol.SessionAudience(h.server.URL, protocol.ModeDevelopment, "gentle-otter-482")
				if len(result.Endpoints) != 1 || result.Endpoints[0].URL != "https://preview.example/mcp/echo" ||
					!reflect.DeepEqual(result.Pages, []protocol.SessionEndpoint{{Name: "echo", URL: audience + "/echo/"}}) {
					t.Fatalf("detached JSON = %+v", result)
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
	}{
		{name: "an app the deployment runs is read however long its catalog", contract: strings.Replace(servedContract, `"name":"lookup"`, `"name":"lookup","description":"`+strings.Repeat("a", 1<<20)+`"`, 1), deployed: true},
		{name: "a contract that changed on the installation stops the deployment", contract: strings.Replace(servedContract, `"lookup"`, `"search"`, 1), deployed: true, wantErr: true},
		{name: "an app in neither place stops the deployment of a caller that types no calls to it", status: http.StatusNotFound, untyped: true, wantErr: true},
		{name: "an app the deployment runs is not read when the caller types no calls to it", status: http.StatusNotFound, untyped: true, deployed: true},
		{name: "a contract the deployer cannot read does not stop the deployment", status: http.StatusForbidden, deployed: true},
		{name: "a remote the deployment names never stops the deployment of a caller built against it", declared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t)
			doc := descriptorDocument("checkout")
			meta := &typegen.Metadata{Identity: typegen.Identity{Name: doc["name"].(string), Version: doc["version"].(string)}, Requires: map[string]string{"pokeapi": pinned.Digest}}
			docs := []*typegen.Document{pinned}
			if tc.untyped {
				meta.Requires, docs = nil, nil
			}
			production := protocol.SessionResponse{Name: protocol.ProductionName, UID: "production-uid", Revision: "1", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}}}
			if tc.deployed {
				production.Apps = []protocol.App{{Name: "pokeapi", Remote: &protocol.Remote{URL: "https://pokeapi.example/mcp"}}}
			}
			doc["packages"].([]any)[0].(map[string]any)["identifier"] = publishTypeMetadata(t, h.registry, strings.TrimPrefix(h.registryServer.URL, "https://"), "checkout", meta, docs...)
			doc["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": map[string]any{"requires": map[string]any{"pokeapi": map[string]any{"url": "https://pokeapi.example/mcp"}}}}}
			catalog := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"server": doc})
			}))
			t.Cleanup(catalog.Close)
			args := []string{"deploy", "checkout=" + catalog.URL + "/v0.1/servers/" + url.PathEscape(doc["name"].(string)) + "/versions/" + doc["version"].(string)}
			if tc.declared {
				args = append(args, "pokeapi=https://pokeapi.example/mcp")
			}
			h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: h.server.URL, UID: "test-installation"}})
			})
			h.control.Handle([]string{protocol.ToolGetAppContract}, map[string]string{"session": protocol.ProductionName, "app": "pokeapi"}, func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				writeJSON(w, json.RawMessage(tc.contract))
			})
			h.control.Handle([]string{protocol.ToolUploadGrant}, nil, func(w http.ResponseWriter, _ *http.Request) {
				grant := buildGrant(h.registryServer)
				grant.Repositories = map[string]string{"checkout": "holon/upload/checkout", "pokeapi": "holon/upload/pokeapi"}
				writeJSON(w, grant)
			})
			var updated bool
			h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
				if toolName(r) == protocol.ToolUpdateSession {
					updated = true
					if !tc.declared {
						var input protocol.UpdateSessionRequest
						if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
							t.Error(err)
						} else if len(input.Desired.Apps) != 1 || input.Desired.Apps[0].Name != "checkout" || input.Desired.Apps[0].Access.Server.OAuth != nil {
							t.Errorf("updated apps = %+v, want only checkout, public without an identity provider", input.Desired.Apps)
						}
					}
				}
				writeJSON(w, production)
			})
			h.start(t)
			if err := executeCommand(t.Context(), args, nil, nil, h.run); (err != nil) != tc.wantErr || updated == tc.wantErr {
				t.Fatalf("deploy = %v, updated = %t; want err=%t", err, updated, tc.wantErr)
			}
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
	artifact := fixture.add(repository, "manifests", ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageManifest, ArtifactType: ociimage.ContractMediaType,
		Config: fixture.add(repository, "blobs", ocispec.MediaTypeEmptyJSON, []byte("{}")), Layers: layers,
	})
	artifact.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	index := fixture.add(repository, "manifests", ocispec.MediaTypeImageIndex, ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Manifests:   []ocispec.Descriptor{fixture.addImage(repository, ocispec.ImageConfig{}), artifact},
		Annotations: map[string]string{ociimage.DigestAnnotation: own.Digest},
	})
	return registry + "/" + repository + "@" + index.Digest.String()
}
