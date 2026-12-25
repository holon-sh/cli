package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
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
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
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
				writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: h.origin(), UID: "test-installation"}, ImageRepositoryPrefix: tc.prefix})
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
	var mu sync.Mutex
	var existing, forceConflict, loseResponse bool
	var desired protocol.AppsRequest
	var written, released []protocol.App
	var sent *protocol.Revision
	var rolloutFailure, failedOperation string
	revision := 7
	h := newRunHarness(t)
	h.grantHost = "admin." + h.baseHost
	worker := h.registry.addIndex("source", ocispec.ImageConfig{})
	manifestPath := filepath.Join(root, "holon.yaml")
	ok(t, os.WriteFile(manifestPath, []byte("apps:\n  - name: prod\n    mount: /\n    path: .\n  - name: worker\n    image: registry.example/source@"+worker.Digest.String()+"\n"), 0o644))
	builds := serveBuilds(t, h)
	h.control.onMatch(map[string]string{"session": "production"}, func(w http.ResponseWriter, r *http.Request) {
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
			session := protocol.SessionResponse{Name: "production", UID: "production-uid", Apps: desired.Apps, Generation: gen, Revision: strconv.Itoa(revision), Conditions: conds}
			if failedOperation != "" && toolArgs(r)["revision"] != nil {
				session.Apps, session.Operation = released, &protocol.LifecycleOperation{ID: failedOperation}
				session.Lifecycle = &protocol.LifecycleStatus{ID: failedOperation, Phase: protocol.PhaseFailed, Message: "prod: no such file"}
			}
			writeJSON(w, session)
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
			written, released = input.Desired.Apps, slices.Clone(desired.Apps)
			desired.Apps = append(slices.DeleteFunc(desired.Apps, func(a protocol.App) bool {
				return slices.ContainsFunc(written, func(u protocol.App) bool { return u.Name == a.Name })
			}), written...)
			existing = true
			revision++
			if loseResponse {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			accepted := protocol.SessionResponse{
				Name: "production", UID: "production-uid", Apps: desired.Apps, Generation: int64(revision), Revision: strconv.Itoa(revision),
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "False", Reason: "Provisioning"}},
			}
			if failedOperation != "" {
				accepted.Operation = &protocol.LifecycleOperation{ID: "deploy"}
				accepted.Lifecycle = &protocol.LifecycleStatus{ID: "previous", Phase: protocol.PhaseFailed}
			}
			writeJSON(w, accepted)
		}
	}, protocol.ToolGetSession, protocol.ToolUpdateSession)
	h.start(t)
	var output, diagnostics bytes.Buffer
	ok(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "hosted=https://mcp.example/mcp", "prod", "worker"}, &output, &diagnostics, h.run))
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
	ok(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "--verbose"}, &output, &diagnostics, h.run))
	if !strings.Contains(diagnostics.String(), "Timing ") {
		t.Fatalf("verbose deployment hid timings: %q", diagnostics.String())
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
	if err := executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, h.run); err == nil {
		t.Fatal("conditional conflict succeeded")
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
		t.Run(sc.name, func(t *testing.T) {
			mu.Lock()
			forceConflict, rolloutFailure, failedOperation = false, sc.name, sc.operation
			mu.Unlock()
			output.Reset()
			if err := executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, h.run); err == nil || sc.msg != "" && !strings.Contains(err.Error(), sc.msg) {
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
			desired, existing, rolloutFailure, failedOperation, forceConflict, loseResponse = protocol.AppsRequest{Apps: slices.Clone(initial)}, true, "", "", sc == "disjoint update", sc == "lost accepted response"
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
	record := func(at, body string) map[string]string {
		return map[string]string{"time": "2026-11-07T10:00:00." + at + "Z", "severity": "INFO", "app": "alpha", "body": body}
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var loggedIn bool
		var refreshes int
		var since []string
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
			args := toolArgs(r)
			at, _ := args["since"].(string)
			before, _ := args["before"].(string)
			since = append(since, at+"|"+before)
			records := []map[string]string{record("1", "started"), record("2", "multi-line\n  continued")}
			switch {
			case before != "":
				records = []map[string]string{record("2", "multi-line\n  continued"), record("3", "whole burst")}
			case len(since) > 1:
				records = []map[string]string{record("3", "burst"), record("4", "resumed")}
			}
			writeJSON(w, map[string]any{"records": records})
		}, protocol.ToolGetLogs)
		h.startSynced(t)
		loggedIn = true
		time.Sleep(time.Hour)
		client := must(NewClient(t.Context(), h.run.Auth))(t)
		defer client.Close()
		output := &observedOutput{onWrite: func(text string) {
			if strings.Contains(text, "resumed") {
				cancel()
			}
		}}
		input := protocol.SessionLogsRequest{AppRequest: protocol.AppRequest{SessionRequest: protocol.SessionRequest{Session: "alpha"}}, Since: "5m"}
		started := time.Now().Add(-5 * time.Minute).Format(time.RFC3339Nano)
		if err := client.StreamLogs(ctx, input, output); !errors.Is(err, context.Canceled) {
			t.Fatalf("stream error = %v", err)
		}
		if !slices.Equal(since, []string{started + "|", "2026-11-07T09:59:50.2Z|", "2026-11-07T09:59:50.2Z|2026-11-07T10:00:00.300000001Z"}) {
			t.Fatalf("polled with since|before = %q", since)
		}
		if got := output.String(); strings.Count(got, "started\n") != 1 || strings.Count(got, "continued") != 1 || !strings.HasSuffix(got, "resumed\n") ||
			strings.Count(got, "burst") != 1 || strings.Index(got, "whole burst") > strings.Index(got, "resumed") {
			t.Fatalf("output = %q", got)
		}
	})
}

func TestStreamLogsReadsAPageSharingOneTimestamp(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	tied := now.Add(-time.Second).Format(time.RFC3339Nano)
	record := func(at, body string) map[string]string {
		return map[string]string{"time": at, "app": "alpha", "body": body}
	}
	ctx, cancel := context.WithCancel(t.Context())
	var polls int
	h := newRunHarness(t)
	h.control.on(func(w http.ResponseWriter, r *http.Request) {
		before, _ := toolArgs(r)["before"].(string)
		records := []map[string]string{record(now.Add(-2*time.Second).Format(time.RFC3339Nano), "first")}
		if polls++; polls > 1 && before != tied {
			records = []map[string]string{record(tied, "tied a"), record(tied, "tied b")}
		}
		writeJSON(w, map[string]any{"records": records})
	}, protocol.ToolGetLogs)
	h.start(t)
	client := must(NewClient(t.Context(), h.run.Auth))(t)
	defer client.Close()
	output := &observedOutput{onWrite: func(text string) {
		if strings.Contains(text, "tied") {
			cancel()
		}
	}}
	input := protocol.SessionLogsRequest{AppRequest: protocol.AppRequest{SessionRequest: protocol.SessionRequest{Session: "alpha"}}}
	if err := client.StreamLogs(ctx, input, output); !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error = %v", err)
	}
	if got := output.String(); strings.Count(got, "first") != 1 || strings.Count(got, "tied a") != 1 || strings.Count(got, "tied b") != 1 {
		t.Fatalf("output = %q", got)
	}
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
				audience, _ := protocol.SessionAudience(h.origin(), protocol.ModeDevelopment, "gentle-otter-482")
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
			doc["packages"].([]any)[0].(map[string]any)["identifier"] = publishTypeMetadata(t, h.registry, testRegistry, "checkout", meta, docs...)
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
				writeJSON(w, protocol.Info{Installation: protocol.InstallationReference{Origin: h.origin(), UID: "test-installation"}})
			})
			h.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "pokeapi"}, func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				writeJSON(w, json.RawMessage(tc.contract))
			}, protocol.ToolGetAppContract)
			var updated bool
			h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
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
			}, protocol.ToolGetSession, protocol.ToolUpdateSession)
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
	artifact := fixture.addManifest(repository, ociimage.ContractMediaType, fixture.add(repository, "blobs", ocispec.MediaTypeEmptyJSON, []byte("{}")), layers, nil)
	artifact.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	index := fixture.add(repository, "manifests", ocispec.MediaTypeImageIndex,
		ociimage.IndexBytes("", []ocispec.Descriptor{fixture.addImage(repository, ocispec.ImageConfig{}), artifact}, map[string]string{ociimage.DigestAnnotation: own.Digest}))
	return registry + "/" + repository + "@" + index.Digest.String()
}

func TestDeploySharedSourceDirectory(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":          "apps:\n  - name: blue\n    mount: /blue\n    path: server\n  - name: green\n    mount: /green\n    path: server\n",
		"server/package.json": sourcePackage,
		"server/server.js":    "export const mcp = 1",
	})
	h := newRunHarness(t)
	h.grantHost = "admin." + h.baseHost
	serveBuilds(t, h)
	var deployed []protocol.App
	h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
		switch toolName(r) {
		case protocol.ToolGetSession:
			if len(deployed) == 0 {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, protocol.SessionResponse{
				Name: protocol.ProductionName, UID: "production-uid", Apps: deployed, Generation: 1, Revision: "1",
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
			})
		case protocol.ToolUpdateSession:
			var input protocol.UpdateSessionRequest
			ok(t, json.NewDecoder(r.Body).Decode(&input))
			deployed = input.Desired.Apps
			writeJSON(w, protocol.SessionResponse{
				Name: protocol.ProductionName, UID: "production-uid", Apps: deployed, Generation: 1, Revision: "1",
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
			})
		}
	}, protocol.ToolGetSession, protocol.ToolUpdateSession)
	h.start(t)
	ok(t, executeCommand(t.Context(), []string{"deploy", "--file", filepath.Join(root, "holon.yaml")}, nil, nil, h.run))
	images := map[string]string{}
	for _, app := range deployed {
		images[app.Name] = app.Image
	}
	for _, name := range []string{"blue", "green"} {
		if !strings.Contains(images[name], "/holon/upload/"+name+"@sha256:") {
			t.Fatalf("%s image = %q, want repository for %s (all: %+v)", name, images[name], name, images)
		}
	}
}

func TestDeployBindingsAndProvider(t *testing.T) {
	t.Parallel()
	const (
		validProvider   = `{"serverInfo":{"name":"example.com/db","version":"1","description":"db"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"bind","inputSchema":{"type":"object","properties":{}},"outputSchema":{"type":"object","properties":{"env":{"type":"object"},"egress":{"type":"array"}}}},{"name":"unbind","inputSchema":{"type":"object","properties":{}}}]}]}}}`
		invalidProvider = `{"serverInfo":{"name":"example.com/db","version":"1","description":"db"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"bind","inputSchema":{"type":"object","properties":{}}}]}]}}}`
		legacyProvider  = `{"serverInfo":{"name":"example.com/db","version":"1","description":"db"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"bind","inputSchema":{"type":"object","properties":{"app":{"type":"string"},"session":{"type":"string"}},"required":["app","session"]}},{"name":"unbind","inputSchema":{"type":"object","properties":{"app":{"type":"string"},"session":{"type":"string"}},"required":["app","session"]}}]}]}}}`
	)
	setup := func(t *testing.T, manifest string, files map[string]string, contract string, existing []protocol.App) (*runHarness, *buildFixture, string, *[]protocol.App) {
		t.Helper()
		root := t.TempDir()
		testfiles.Write(t, root, map[string]string{
			"holon.yaml": manifest, "db/server.py": "from mcp.server import MCPServer\n",
			"db/server.json":    `{"name":"example.com/db","version":"1.0.0","description":"DB","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"binding":true}}}}`,
			"db/pyproject.toml": "[project]\nname = \"db\"\nversion = \"1\"\n", "db/uv.lock": "version = 1\n",
			"consumer/server.json": `{"name":"example.com/consumer","version":"1.0.0","description":"Consumer","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"bindings":["db"]}}}}`,
			"consumer/server.py":   "from mcp.server import MCPServer\n", "consumer/hooks/pre-deploy.py": "def run() -> None:\n    pass\n",
			"consumer/pyproject.toml": "[project]\nname = \"consumer\"\nversion = \"1\"\ndependencies = [\"holon-sh\"]\n", "consumer/uv.lock": "version = 1\n",
		})
		testfiles.Write(t, root, files)
		h := newRunHarness(t)
		h.grantHost = "admin." + h.baseHost
		builds := serveBuilds(t, h)
		builds.contractByApp = map[string]*runtimecontract.Ran{"db": {Stdout: contract}}
		deployed := slices.Clone(existing)
		h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
			if toolName(r) == protocol.ToolUpdateSession {
				var input protocol.UpdateSessionRequest
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				deployed = input.Desired.Apps
			} else if len(deployed) == 0 {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, protocol.SessionResponse{
				Name: protocol.ProductionName, UID: "production-uid", Apps: deployed, Generation: 1, Revision: "1",
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
			})
		}, protocol.ToolGetSession, protocol.ToolUpdateSession)
		h.start(t)
		return h, builds, filepath.Join(root, "holon.yaml"), &deployed
	}

	t.Run("valid deploy propagates bindings, controller-only access, and hook typecheck", func(t *testing.T) {
		t.Parallel()
		h, builds, file, deployed := setup(t, "apps:\n  - name: db\n    path: db\n  - name: consumer\n    path: consumer\n", nil, validProvider, nil)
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
		if freeze.plan.Prepare != nil || !slices.Contains(freeze.build.Run, "hooks/pre-deploy.py") || hasClient(freeze.files, "holon/apps/db", "") {
			t.Fatalf("consumer freeze = %+v", freeze)
		}
		for _, check := range []struct {
			app      string
			provider bool
			bindings []string
		}{{"db", true, nil}, {"consumer", false, []string{"db"}}} {
			var rel ocispec.Descriptor
			h.registry.mu.Lock()
			for name, item := range h.registry.items {
				if strings.HasPrefix(name, "holon/upload/"+check.app+"/manifests/"+appartifact.ReleasePrefix) {
					rel = content.NewDescriptorFromBytes(item.mediaType, item.data)
				}
			}
			h.registry.mu.Unlock()
			rec, _, err := appartifact.Read(t.Context(), h.registry.fetch("holon/upload/"+check.app), rel)
			if err != nil || rec.Runtime.Binding != check.provider || !slices.Equal(rec.Runtime.Bindings, check.bindings) {
				t.Fatalf("%s record = %+v, %v", check.app, rec.Runtime, err)
			}
		}
	})

	for _, tc := range []struct {
		name, manifest, contract, wantErr string
		files                             map[string]string
		existing                          []protocol.App
	}{
		{"invalid binding tools", "apps:\n  - name: db\n    path: db\n", invalidProvider, `tool "unbind"`, nil, nil},
		{"binding requiring arguments", "apps:\n  - name: db\n    path: db\n", legacyProvider, `tool "bind"`, nil, nil},
		{"binding with mount", "apps:\n  - name: db\n    path: db\n    mount: /db\n", validProvider, "browser routing", nil, nil},
		{"binding in requires", "apps:\n  - name: db\n    path: db\n  - name: consumer\n    path: consumer\n", validProvider, "is a binding; use bindings", map[string]string{"consumer/server.json": `{"name":"example.com/consumer","version":"1.0.0","description":"Consumer","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"db":{}}}}}}`}, nil},
		{"non-binding in bindings", "apps:\n  - name: consumer\n    path: consumer\n", validProvider, "is not a binding", nil, []protocol.App{{Name: "db", Image: "registry.example/db@sha256:" + strings.Repeat("a", 64), Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}}},
		{"missing binding in production", "apps:\n  - name: consumer\n    path: consumer\n", validProvider, "has no runtime", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _, file, _ := setup(t, tc.manifest, tc.files, tc.contract, tc.existing)
			if err := executeCommand(t.Context(), []string{"deploy", "--file", file}, nil, nil, h.run); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("deploy err = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestTypesGenerateFromInstallation(t *testing.T) {
	writeApp := func(t *testing.T, dir, req string) {
		testfiles.Write(t, dir, map[string]string{
			"server.json":  `{"name":"example.com/consumer","version":"1.0.0","description":"Consumer","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"` + req + `":{}},"bindings":["db"]}}}}`,
			"package.json": `{"private":true,"dependencies":{"holon-sh":"^0.0.1"}}`,
		})
		testfiles.Write(t, filepath.Join(dir, "node_modules", "holon-sh"), map[string]string{"package.json": `{"name":"holon-sh","version":"0.0.1"}`})
	}
	h := newRunHarness(t)
	h.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "hosted"}, func(w http.ResponseWriter, r *http.Request) {
		assertOrigin(t, r, "admin."+h.baseHost)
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
	testfiles.Write(t, project, map[string]string{"holon.yaml": "origin: " + h.origin() + "\napps:\n  - name: consumer\n    path: consumer\n  - name: sibling\n    path: ../sibling\n"})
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
}

func TestDeployShipsSignatures(t *testing.T) {
	t.Parallel()
	const sigBundle = `{"version":1,"files":{"server.ts":{"inspect":{"description":"Inspect order."}}}}`
	checkoutContract := `{"serverInfo":{"name":"example.com/checkout","version":"1.0.0","description":"Checkout"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"inspect","inputSchema":{"type":"object"}}]}]}},"signatures":` + sigBundle + `}`
	root := t.TempDir()
	testfiles.Write(t, root, map[string]string{
		"holon.yaml":                 "apps:\n  - name: orders\n    path: apps/orders\n  - name: checkout\n    path: apps/checkout\n  - name: checkout-preview\n    path: apps/checkout\n",
		"apps/orders/package.json":   `{"private":true,"type":"module","dependencies":{"@modelcontextprotocol/server":"^2.6.0"}}`,
		"apps/orders/server.ts":      `import { McpServer } from "@modelcontextprotocol/server"; export default new McpServer({ name: "example.com/orders", version: "1.0.0" });`,
		"apps/orders/server.json":    `{"name":"example.com/orders","version":"1.0.0","description":"Orders"}`,
		"apps/checkout/package.json": `{"private":true,"type":"module","dependencies":{"holon-sh":"^0.0.1"}}`,
		"apps/checkout/server.ts":    `import { App } from "holon-sh/app"; export default new App({});`,
		"apps/checkout/server.json":  `{"name":"example.com/checkout","version":"1.0.0","description":"Checkout","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"orders":{}}}}}}`,
	})
	h := newRunHarness(t)
	h.grantHost = "admin." + h.baseHost
	builds := serveBuilds(t, h)
	builds.contractByApp = map[string]*runtimecontract.Ran{
		"orders":           {Stdout: servedContract},
		"checkout":         {Stdout: checkoutContract},
		"checkout-preview": {Stdout: checkoutContract},
	}
	var deployed []protocol.App
	h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
		if toolName(r) == protocol.ToolUpdateSession {
			var input protocol.UpdateSessionRequest
			ok(t, json.NewDecoder(r.Body).Decode(&input))
			deployed = input.Desired.Apps
		} else if len(deployed) == 0 {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, protocol.SessionResponse{
			Name: protocol.ProductionName, UID: "production-uid", Apps: deployed, Generation: 1, Revision: "1",
			Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
		})
	}, protocol.ToolGetSession, protocol.ToolUpdateSession)
	h.start(t)
	ok(t, executeCommand(t.Context(), []string{"deploy", "--file", filepath.Join(root, "holon.yaml")}, nil, nil, h.run))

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
}

func TestOptionalManifestDeployAndDev(t *testing.T) {
	setupDeployHarness := func(t *testing.T) (*runHarness, *[]protocol.App) {
		t.Helper()
		h := newRunHarness(t)
		h.grantHost = "admin." + h.baseHost
		var deployed []protocol.App
		serveBuilds(t, h)
		h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
			if toolName(r) == protocol.ToolUpdateSession {
				var input protocol.UpdateSessionRequest
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				deployed = input.Desired.Apps
			} else if len(deployed) == 0 {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, protocol.SessionResponse{
				Name: protocol.ProductionName, UID: "production-uid", Apps: deployed, Generation: 1, Revision: "1",
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
			})
		}, protocol.ToolGetSession, protocol.ToolUpdateSession)
		h.start(t)
		return h, &deployed
	}

	setupDevHarness := func(t *testing.T) (*runHarness, *[]protocol.App) {
		t.Helper()
		h := newRunHarness(t)
		h.grantHost = "dev." + h.baseHost
		var devApps []protocol.App
		h.control.on(func(w http.ResponseWriter, r *http.Request) {
			if toolName(r) == protocol.ToolCreateSession {
				var input struct {
					Apps []protocol.App `json:"apps"`
				}
				ok(t, json.NewDecoder(r.Body).Decode(&input))
				devApps = input.Apps
			}
			writeJSON(w, protocol.SessionResponse{
				Name: "calm-fox-42", UID: "dev-uid", Apps: devApps, Generation: 1, Revision: "1",
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
			})
		}, protocol.ToolCreateSession, protocol.ToolGetSession)
		h.control.on(func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, json.RawMessage(servedContract))
		}, protocol.ToolGetAppContract)
		h.mux.HandleFunc("POST /sessions/{id}/apps/{app}/source", func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, protocol.ReloadAppResult{Output: "ok\n"})
		})
		h.start(t)
		return h, &devApps
	}

	appNames := func(apps []protocol.App) []string {
		names := make([]string, len(apps))
		for i, a := range apps {
			names[i] = a.Name
		}
		slices.Sort(names)
		return names
	}

	t.Run("single app cloned under arbitrary folder uses descriptor tail", func(t *testing.T) {
		deployH, deployed := setupDeployHarness(t)
		devH, devApps := setupDevHarness(t)
		parent := must(filepath.EvalSymlinks(t.TempDir()))(t)
		checkout := filepath.Join(parent, "checkout-123")
		testfiles.Write(t, checkout, map[string]string{
			"server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
			"server.py":      "from mcp.server import MCPServer\n",
			"pyproject.toml": "[project]\nname = \"orders\"\nversion = \"1\"\n",
			"uv.lock":        "version = 1\n",
		})
		t.Chdir(checkout)
		ok(t, executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run))
		if got := appNames(*deployed); !slices.Equal(got, []string{"orders"}) {
			t.Fatalf("deploy apps = %v, want [orders]", got)
		}
		*deployed = nil
		ok(t, executeCommand(t.Context(), []string{"deploy", "orders"}, nil, nil, deployH.run))
		if got := appNames(*deployed); !slices.Equal(got, []string{"orders"}) {
			t.Fatalf("named deploy apps = %v, want [orders]", got)
		}
		ok(t, executeCommand(t.Context(), []string{"dev", "--detach"}, nil, nil, devH.run))
		if got := appNames(*devApps); !slices.Equal(got, []string{"orders"}) {
			t.Fatalf("dev apps = %v, want [orders]", got)
		}
	})

	for _, tc := range []struct {
		name       string
		originOnly bool
	}{
		{"multi app without holon.yaml", false},
		{"multi app with origin-only holon.yaml", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployH, deployed := setupDeployHarness(t)
			devH, devApps := setupDevHarness(t)
			root := must(filepath.EvalSymlinks(t.TempDir()))(t)
			files := map[string]string{
				"alpha/server.json":    `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"beta":{}}}}}}`,
				"alpha/server.py":      "from mcp.server import MCPServer\n",
				"alpha/pyproject.toml": "[project]\nname = \"alpha\"\nversion = \"1\"\n",
				"alpha/uv.lock":        "version = 1\n",
				"beta/server.json":     `{"name":"io.github.acme/beta","version":"1.0.0","description":"Beta"}`,
				"beta/server.py":       "from mcp.server import MCPServer\n",
				"beta/pyproject.toml":  "[project]\nname = \"beta\"\nversion = \"1\"\n",
				"beta/uv.lock":         "version = 1\n",
			}
			if tc.originOnly {
				files["holon.yaml"] = "origin: " + deployH.origin() + "\n"
				testfiles.Write(t, deployH.run.Auth.ConfigDir, map[string]string{"config.json": `{"origin":"https://wrong.example"}`})
			}
			testfiles.Write(t, root, files)
			t.Chdir(root)

			ok(t, executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run))
			if got := appNames(*deployed); !slices.Equal(got, []string{"alpha", "beta"}) {
				t.Fatalf("deploy apps = %v, want [alpha beta]", got)
			}
			*deployed = nil
			ok(t, executeCommand(t.Context(), []string{"deploy", "alpha"}, nil, nil, deployH.run))
			if got := appNames(*deployed); !slices.Equal(got, []string{"alpha", "beta"}) {
				t.Fatalf("deploy alpha apps = %v, want [alpha beta]", got)
			}

			if tc.originOnly {
				testfiles.Write(t, root, map[string]string{"holon.yaml": "origin: " + devH.origin() + "\n"})
				testfiles.Write(t, devH.run.Auth.ConfigDir, map[string]string{"config.json": `{"origin":"https://wrong.example"}`})
			}
			ok(t, executeCommand(t.Context(), []string{"dev", "--detach"}, nil, nil, devH.run))
			if got := appNames(*devApps); !slices.Equal(got, []string{"alpha", "beta"}) {
				t.Fatalf("dev apps = %v, want [alpha beta]", got)
			}
			*devApps = nil
			ok(t, executeCommand(t.Context(), []string{"dev", "--detach", "alpha"}, nil, nil, devH.run))
			if got := appNames(*devApps); !slices.Equal(got, []string{"alpha", "beta"}) {
				t.Fatalf("dev alpha apps = %v, want [alpha beta]", got)
			}

			if tc.originOnly {
				testfiles.Write(t, root, map[string]string{"holon.yaml": "origin: " + deployH.origin() + "\n"})
			}
			*deployed = nil
			ok(t, executeCommand(t.Context(), []string{"deploy", "beta=./beta"}, nil, nil, deployH.run))
			if got := appNames(*deployed); !slices.Equal(got, []string{"beta"}) {
				t.Fatalf("explicit APP=SOURCE deploy = %v, want [beta]", got)
			}

			if tc.originOnly {
				*deployed = nil
				t.Chdir(filepath.Join(root, "beta"))
				ok(t, executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run))
				if got := appNames(*deployed); !slices.Equal(got, []string{"beta"}) {
					t.Fatalf("child dir deploy with parent origin-only holon.yaml = %v, want [beta]", got)
				}
			}
		})
	}

	initGit := func(t *testing.T, dir string) {
		t.Helper()
		cmd := exec.Command("git", "-C", dir, "init")
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v\n%s", dir, err, out)
		}
	}

	t.Run("child directory deploy uses workspace app name and sibling dependencies", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			manifest string
		}{
			{"without holon.yaml", ""},
			{"origin-only holon.yaml", "origin: %s\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deployH, deployed := setupDeployHarness(t)
				root := must(filepath.EvalSymlinks(t.TempDir()))(t)
				files := map[string]string{
					"web/server.json":       `{"name":"io.github.acme/orders","version":"1.0.0","description":"Web","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"orders":{}}}}}}`,
					"web/server.py":         "from mcp.server import MCPServer\n",
					"web/pyproject.toml":    "[project]\nname = \"web\"\nversion = \"1\"\n",
					"web/uv.lock":           "version = 1\n",
					"orders/server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
					"orders/server.py":      "from mcp.server import MCPServer\n",
					"orders/pyproject.toml": "[project]\nname = \"orders\"\nversion = \"1\"\n",
					"orders/uv.lock":        "version = 1\n",
				}
				if tc.manifest != "" {
					files["holon.yaml"] = "origin: " + deployH.origin() + "\n"
					testfiles.Write(t, deployH.run.Auth.ConfigDir, map[string]string{"config.json": `{"origin":"https://wrong.example"}`})
				} else {
					initGit(t, root)
				}
				testfiles.Write(t, root, files)
				t.Chdir(filepath.Join(root, "web"))
				ok(t, executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run))
				if got := appNames(*deployed); !slices.Equal(got, []string{"orders", "web"}) {
					t.Fatalf("child deploy apps = %v, want [orders web]", got)
				}
			})
		}
	})

	t.Run("explicit manifest does not pull unlisted local dependency off disk", func(t *testing.T) {
		for _, sub := range []string{"", "web"} {
			t.Run(cmp.Or(sub, "root"), func(t *testing.T) {
				deployH, deployed := setupDeployHarness(t)
				deployH.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "orders"}, func(w http.ResponseWriter, _ *http.Request) {
					writeJSON(w, json.RawMessage(servedContract))
				}, protocol.ToolGetAppContract)
				root := must(filepath.EvalSymlinks(t.TempDir()))(t)
				testfiles.Write(t, root, map[string]string{
					"holon.yaml":                "apps:\n  - name: web\n    path: web\n",
					"web/server.json":           `{"name":"io.github.acme/web","version":"1.0.0","description":"Web","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"orders":{}}}}}}`,
					"web/server.py":             "from mcp.server import MCPServer\n",
					"web/pyproject.toml":        "[project]\nname = \"web\"\nversion = \"1\"\n",
					"web/uv.lock":               "version = 1\n",
					"web/orders/server.json":    `{"name":"io.github.acme/nested-orders","version":"1.0.0","description":"Nested decoy"}`,
					"web/orders/server.py":      "from mcp.server import MCPServer\n",
					"web/orders/pyproject.toml": "[project]\nname = \"orders\"\nversion = \"1\"\n",
					"web/orders/uv.lock":        "version = 1\n",
					"orders/server.json":        `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
					"orders/server.py":          "from mcp.server import MCPServer\n",
					"orders/pyproject.toml":     "[project]\nname = \"orders\"\nversion = \"1\"\n",
					"orders/uv.lock":            "version = 1\n",
				})
				t.Chdir(filepath.Join(root, sub))
				ok(t, executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run))
				if got := appNames(*deployed); !slices.Equal(got, []string{"web"}) {
					t.Fatalf("explicit manifest deploy = %v, want [web]", got)
				}
			})
		}
	})

	t.Run("single app root deploy ignores nested helper server.json", func(t *testing.T) {
		deployH, deployed := setupDeployHarness(t)
		deployH.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "helper"}, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, json.RawMessage(servedContract))
		}, protocol.ToolGetAppContract)
		root := must(filepath.EvalSymlinks(t.TempDir()))(t)
		testfiles.Write(t, root, map[string]string{
			"server.json":           `{"name":"io.github.acme/web","version":"1.0.0","description":"Web","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"helper":{}}}}}}`,
			"server.py":             "from mcp.server import MCPServer\n",
			"pyproject.toml":        "[project]\nname = \"web\"\nversion = \"1\"\n",
			"uv.lock":               "version = 1\n",
			"helper/server.json":    `{"name":"io.github.acme/helper","version":"1.0.0","description":"Helper"}`,
			"helper/server.py":      "from mcp.server import MCPServer\n",
			"helper/pyproject.toml": "[project]\nname = \"helper\"\nversion = \"1\"\n",
			"helper/uv.lock":        "version = 1\n",
		})
		t.Chdir(root)
		ok(t, executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run))
		if got := appNames(*deployed); !slices.Equal(got, []string{"web"}) {
			t.Fatalf("root single-app deploy = %v, want [web]", got)
		}
	})

	t.Run("sibling standalone git repos are never merged on deploy", func(t *testing.T) {
		deployH, deployed := setupDeployHarness(t)
		deployH.control.onMatch(map[string]string{"session": protocol.ProductionName, "app": "helper"}, func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, json.RawMessage(servedContract))
		}, protocol.ToolGetAppContract)
		parent := must(filepath.EvalSymlinks(t.TempDir()))(t)
		testfiles.Write(t, parent, map[string]string{
			"my-orders/server.json":    `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders","_meta":{"` + mcpregistry.PublisherMetadata + `":{"sh.holon":{"requires":{"helper":{}}}}}}`,
			"my-orders/server.py":      "from mcp.server import MCPServer\n",
			"my-orders/pyproject.toml": "[project]\nname = \"orders\"\nversion = \"1\"\n",
			"my-orders/uv.lock":        "version = 1\n",
			"helper/server.json":       `{"name":"io.github.acme/helper","version":"1.0.0","description":"Helper"}`,
			"helper/server.py":         "from mcp.server import MCPServer\n",
			"helper/pyproject.toml":    "[project]\nname = \"helper\"\nversion = \"1\"\n",
			"helper/uv.lock":           "version = 1\n",
		})
		initGit(t, filepath.Join(parent, "my-orders"))
		initGit(t, filepath.Join(parent, "helper"))
		t.Chdir(filepath.Join(parent, "my-orders"))
		ok(t, executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run))
		if got := appNames(*deployed); !slices.Equal(got, []string{"orders"}) {
			t.Fatalf("standalone repo deploy = %v, want [orders]", got)
		}
	})

	t.Run("single subdirectory git repo deploys identically from root and child", func(t *testing.T) {
		for _, sub := range []string{"", "web"} {
			t.Run(cmp.Or(sub, "root"), func(t *testing.T) {
				deployH, deployed := setupDeployHarness(t)
				repo := must(filepath.EvalSymlinks(t.TempDir()))(t)
				testfiles.Write(t, repo, map[string]string{
					"web/server.json":    `{"name":"io.github.acme/billing","version":"1.0.0","description":"Web"}`,
					"web/server.py":      "from mcp.server import MCPServer\n",
					"web/pyproject.toml": "[project]\nname = \"web\"\nversion = \"1\"\n",
					"web/uv.lock":        "version = 1\n",
				})
				initGit(t, repo)
				t.Chdir(filepath.Join(repo, sub))
				ok(t, executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run))
				if got := appNames(*deployed); !slices.Equal(got, []string{"web"}) {
					t.Fatalf("single-subdir deploy from %q = %v, want [web]", sub, got)
				}
			})
		}
	})

	t.Run("corrupt parent holon.yaml fails resolveOrigin and deploy", func(t *testing.T) {
		deployH, _ := setupDeployHarness(t)
		parent := must(filepath.EvalSymlinks(t.TempDir()))(t)
		testfiles.Write(t, parent, map[string]string{
			"holon.yaml":           "origin: [invalid\n",
			"alpha/server.json":    `{"name":"io.github.acme/alpha","version":"1.0.0","description":"Alpha"}`,
			"alpha/server.py":      "from mcp.server import MCPServer\n",
			"alpha/pyproject.toml": "[project]\nname = \"alpha\"\nversion = \"1\"\n",
			"alpha/uv.lock":        "version = 1\n",
		})
		t.Chdir(filepath.Join(parent, "alpha"))
		if _, err := resolveOrigin(deployH.run.Auth, deployH.run.Auth.ConfigDir, nil); err == nil || !strings.Contains(err.Error(), "holon.yaml") {
			t.Fatalf("resolveOrigin err = %v, want holon.yaml error", err)
		}
		if err := executeCommand(t.Context(), []string{"deploy"}, nil, nil, deployH.run); err == nil || !strings.Contains(err.Error(), "holon.yaml") {
			t.Fatalf("deploy err = %v, want holon.yaml error", err)
		}
	})

	t.Run("explicit APP=SOURCE deploy works from an empty directory", func(t *testing.T) {
		deployH, deployed := setupDeployHarness(t)
		emptyDir := must(filepath.EvalSymlinks(t.TempDir()))(t)
		pgDir := filepath.Join(must(filepath.EvalSymlinks(t.TempDir()))(t), "postgres")
		testfiles.Write(t, pgDir, map[string]string{
			"server.json":    `{"name":"io.github.acme/postgres","version":"1.0.0","description":"Postgres"}`,
			"server.py":      "from mcp.server import MCPServer\n",
			"pyproject.toml": "[project]\nname = \"postgres\"\nversion = \"1\"\n",
			"uv.lock":        "version = 1\n",
		})
		t.Chdir(emptyDir)
		ok(t, executeCommand(t.Context(), []string{"deploy", "postgres=" + pgDir}, nil, nil, deployH.run))
		if got := appNames(*deployed); !slices.Equal(got, []string{"postgres"}) {
			t.Fatalf("empty-dir explicit deploy = %v, want [postgres]", got)
		}
	})

	t.Run("distinct manifest-less directories have distinct session record paths", func(t *testing.T) {
		client := &Client{baseURL: testOrigin, statePath: filepath.Join(t.TempDir(), "tokens.json")}
		a := client.sessionRecordPath(manifestSpec{baseDir: "/tmp/app-a"}, nil)
		b := client.sessionRecordPath(manifestSpec{baseDir: "/tmp/app-b"}, nil)
		if a == b {
			t.Fatalf("sessionRecordPath collided for distinct dirs: %s", a)
		}
	})

	t.Run("symlinked baseDir shares session record path with canonical path", func(t *testing.T) {
		base := must(filepath.EvalSymlinks(t.TempDir()))(t)
		realDir := filepath.Join(base, "real")
		linkDir := filepath.Join(base, "link")
		testfiles.Write(t, realDir, map[string]string{
			"server.json": `{"name":"io.github.acme/orders","version":"1.0.0","description":"Orders"}`,
		})
		ok(t, os.Symlink(realDir, linkDir))
		client := &Client{baseURL: testOrigin, statePath: filepath.Join(t.TempDir(), "tokens.json")}

		t.Chdir(realDir)
		realSpec := must(resolveManifestFile(""))(t)
		t.Chdir(linkDir)
		linkSpec := must(resolveManifestFile(""))(t)
		if realSpec.baseDir != linkSpec.baseDir {
			t.Fatalf("baseDir mismatch: real=%q link=%q", realSpec.baseDir, linkSpec.baseDir)
		}
		if a, b := client.sessionRecordPath(realSpec, nil), client.sessionRecordPath(linkSpec, nil); a != b {
			t.Fatalf("manifestless sessionRecordPath mismatch: real=%s link=%s", a, b)
		}
		if a, b := client.sessionRecordPath(manifestSpec{baseDir: realDir}, nil), client.sessionRecordPath(manifestSpec{baseDir: linkDir}, nil); a != b {
			t.Fatalf("direct sessionRecordPath mismatch: real=%s link=%s", a, b)
		}

		testfiles.Write(t, realDir, map[string]string{"holon.yaml": "origin: acme.holon.tools\n"})
		t.Chdir(realDir)
		realManifestSpec := must(resolveManifestFile(""))(t)
		t.Chdir(linkDir)
		linkManifestSpec := must(resolveManifestFile(""))(t)
		if a, b := client.sessionRecordPath(realManifestSpec, nil), client.sessionRecordPath(linkManifestSpec, nil); a != b {
			t.Fatalf("manifest sessionRecordPath mismatch: real=%s link=%s", a, b)
		}
	})
}

func TestDeployGoSourceApp(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "orders")
	goMod := strings.Replace(testfiles.Read(t, "../..", "go.mod"), "module github.com/holon-sh/cli\n", "module example.com/orders\n", 1)
	goSum := testfiles.Read(t, "../..", "go.sum")
	testfiles.Write(t, root, map[string]string{
		"go.mod":       goMod,
		"go.sum":       goSum,
		"package.json": `{"private":true,"scripts":{"build":"vite build"},"dependencies":{"holon-ui":"^0.0.1"}}`,
		"server.go": `package main

import (
	"context"
	"log"

	holon "github.com/holon-sh/sdk-go"
)

var app = holon.MustNewApp(holon.AppConfig{
	Name:        "io.github.acme/orders",
	Version:     "0.1.0",
	Description: "The orders app",
	PageDir:     "dist",
})

type person struct {
	Name string ` + "`json:\"name\" jsonschema:\"Who to greet.\"`" + `
}

type greeting struct {
	Result string ` + "`json:\"result\"`" + `
}

func greet(_ context.Context, who person) (greeting, error) {
	return greeting{"Hello, " + who.Name + "!"}, nil
}

var Greet = app.Fn.Read("Greet someone by name.", greet, holon.WithPage())

func main() {
	log.Fatal(app.Serve(context.Background()))
}
`,
	})
	h := newRunHarness(t)
	h.grantHost = "admin." + h.baseHost
	builds := serveBuilds(t, h)
	var deployed []protocol.App
	h.control.onMatch(map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
		if toolName(r) == protocol.ToolUpdateSession {
			var input protocol.UpdateSessionRequest
			ok(t, json.NewDecoder(r.Body).Decode(&input))
			deployed = input.Desired.Apps
		} else if len(deployed) == 0 {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, protocol.SessionResponse{
			Name: protocol.ProductionName, UID: "production-uid", Apps: deployed, Generation: 1, Revision: "1",
			Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
		})
	}, protocol.ToolGetSession, protocol.ToolUpdateSession)
	h.start(t)

	ok(t, executeCommand(t.Context(), []string{"deploy", "orders=" + root}, nil, nil, h.run))
	if len(deployed) != 1 || deployed[0].Name != "orders" {
		t.Fatalf("deployed = %+v, want [orders]", deployed)
	}
	builds.mu.Lock()
	i := slices.IndexFunc(builds.calls, func(c buildCall) bool { return c.app == "orders" && c.build.Freeze != nil })
	if i < 0 {
		builds.mu.Unlock()
		t.Fatalf("no freeze build call recorded: %+v", builds.calls)
	}
	freeze := builds.calls[i]
	builds.mu.Unlock()

	wantPlan := runtimecontract.Plan{
		Install: runtimecontract.Install{Commands: [][]string{{"go", "mod", "download"}, {"npm", "install"}}},
		Prepare: [][]string{
			{"npm", "run", "build"},
			{"rm", "-rf", "node_modules"},
			{"go", "build", "-buildvcs=false", "-trimpath", "-ldflags=-s -w", "-o", ".holon/server", "."},
		},
	}
	if !reflect.DeepEqual(freeze.plan, wantPlan) {
		t.Fatalf("freeze plan = %+v, want %+v", freeze.plan, wantPlan)
	}
	wantBuild := runtimecontract.Build{
		Freeze: &runtimecontract.Freeze{Dependencies: []string{".holon/server"}},
		Run:    []string{"go", "vet", "./..."},
	}
	if !reflect.DeepEqual(freeze.build, wantBuild) {
		t.Fatalf("freeze build = %+v, want %+v", freeze.build, wantBuild)
	}
	if !hasClient(freeze.files, "generated/holon-ui", "greet") {
		t.Fatalf("freeze overlay missing generated/holon-ui client for greet")
	}
	_, _, config := assembledImage(t, h.registry, deployed[0].Image)
	if !slices.Equal(config.Config.Entrypoint, []string{".holon/server"}) || config.Config.Cmd != nil {
		t.Fatalf("entrypoint = %v, cmd = %v; want [.holon/server], nil", config.Config.Entrypoint, config.Config.Cmd)
	}
}
