package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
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
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	testingclock "k8s.io/utils/clock/testing"
	"oras.land/oras-go/v2"

	"github.com/holon-sh/cli/internal/testfiles"
	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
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
		{name: "start script", command: "dev", pkg: `{"private":true,"main":"index.js"}`, want: "ship it as an image: app"},
		{name: "registry off", command: "deploy", prefix: "registry.example/apps", want: "ship it as an image: app"},
		{name: "unsupported recipe", command: "deploy", files: map[string]string{"bun.lock": ""}, want: "ship it as an image: app"},
		{name: "server under server/", command: "deploy", files: map[string]string{"server.js": "export default {}", "server/server.ts": "// mcp"}, want: "ship it as an image: app"},
		{name: "contract diagnostic", command: "deploy", session: true, contractRan: &runtimecontract.Ran{ExitCode: 2, Stderr: "server.js: the server raised ValueError\n"}, want: "server.js: the server raised ValueError"},
		{
			name: "build failure", command: "deploy", session: true,
			failure: `{"error":{"code":"invalid_request","message":"the install or build failed: exit status 1"},"output":"npm error missing: fixture-package\n"}`,
			want:    "build alpha: the install or build failed: exit status 1\nnpm error missing: fixture-package",
		},
		{
			name: "type check", command: "deploy", session: true,
			checkRan: &runtimecontract.Ran{ExitCode: 2, Stdout: "server.js(1,7): error TS2322: Type 'string' is not assignable to type 'number'.\n"},
			want:     "alpha does not type-check against its typed contracts:\nserver.js(1,7): error TS2322",
		},
		{name: "missing base", command: "deploy", session: true, base: new(digest.FromString("missing")), want: "does not hold the development image"},
		{name: "source changed", command: "deploy", session: true, edit: "logic.ts", want: "source changed during preparation"},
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
			h.anonymous(tc.prefix)
			h.control.Handle([]string{protocol.ToolGetSession}, nil, func(w http.ResponseWriter, _ *http.Request) {
				installationtest.WriteJSON(w, protocol.SessionResponse{})
			})
			h.handleGrant(t, "", "registry.example", map[string]string{"alpha": "holon/upload/alpha"})
			h.start(t)
			var stderr bytes.Buffer
			wantErr(t, executeCommand(t.Context(), []string{tc.command, "alpha=" + root}, nil, &stderr, h.run), tc.want)
			builds.mu.Lock()
			defer builds.mu.Unlock()
			if tc.command == "deploy" && (builds.sessions != 0) != tc.session || builds.deleted != builds.sessions {
				t.Fatalf("build sessions created %d, deleted %d; want session=%t", builds.sessions, builds.deleted, tc.session)
			}
		})
	}
}

func TestRunDeployLifecycle(t *testing.T) {
	t.Parallel()
	checkout := t.TempDir()
	root := filepath.Join(checkout, "prod")
	doc := descriptorDocument("prod")
	doc["icons"] = []any{map[string]any{"src": "https://example.com/icon.png", "theme": "light"}}
	doc["packages"].([]any)[0].(map[string]any)["environmentVariables"] = []any{map[string]any{"name": "TOKEN", "isSecret": true, "isRequired": true}}
	doc["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": map[string]any{"requires": map[string]any{"worker": map[string]any{}}}}}
	writeDescriptor(t, filepath.Join(root, "server.json"), doc)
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
	noErr(t, os.WriteFile(manifestPath, []byte("apps:\n  - name: prod\n    mount: /\n    path: .\n  - name: worker\n    image: registry.example/source@"+worker.Digest.String()+"\n"), 0o644))
	builds := serveBuilds(t, h)
	builds.duringFreeze = func() { buildClock.Step(2 * time.Second) }
	h.handleGrant(t, "admin.", "registry.example", map[string]string{"prod": "holon/upload/prod", "hosted": "unused", "worker": "holon/upload/worker"})
	h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": "production"}, func(w http.ResponseWriter, r *http.Request) {
		installationtest.AssertOrigin(t, r, "admin."+h.baseHost)
		mu.Lock()
		defer mu.Unlock()
		switch installationtest.ToolName(r) {
		case protocol.ToolGetSession:
			if !existing {
				http.NotFound(w, r)
				return
			}
			if loseResponse && installationtest.ToolArguments(r)["revision"] != nil {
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
			installationtest.WriteJSON(w, protocol.SessionResponse{Name: "production", UID: "production-uid", Apps: desired.Apps, Generation: gen, Revision: strconv.Itoa(revision), Conditions: conds})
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
			desired.Apps = append(slices.DeleteFunc(desired.Apps, func(app protocol.App) bool {
				return slices.ContainsFunc(written, func(u protocol.App) bool { return u.Name == app.Name })
			}), written...)
			existing = true
			revision++
			if loseResponse {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			installationtest.WriteJSON(w, protocol.SessionResponse{
				Name: "production", UID: "production-uid", Apps: desired.Apps, Generation: int64(revision), Revision: strconv.Itoa(revision),
				Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: "False", Reason: "Provisioning"}},
			})
		}
	})
	h.start(t)
	runConfig := h.run
	runConfig.Clock = buildClock
	var output, diagnostics bytes.Buffer
	noErr(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "hosted=https://mcp.example/mcp", "prod", "worker"}, &output, &diagnostics, runConfig))
	mu.Lock()
	initial := slices.Clone(desired.Apps)
	mu.Unlock()
	builds.mu.Lock()
	build := builds.calls[slices.IndexFunc(builds.calls, func(c buildCall) bool { return c.build.Freeze != nil })]
	wantPlan := runtimecontract.Plan{
		Install: runtimecontract.Install{Commands: [][]string{{"pnpm", "install", "--frozen-lockfile"}}},
		Prepare: [][]string{{"pnpm", "run", "build"}, {"rm", "-f", "node_modules/.modules.yaml", "node_modules/.pnpm-workspace-state-v1.json"}},
	}
	if builds.sessions != 1 || builds.deleted != 1 || !reflect.DeepEqual(build.plan, wantPlan) || string(build.files[".holon/app.txt"]) != "application file" ||
		!bytes.Contains(build.files["generated/holon-sh/tools/worker/index.mjs"], []byte("lookup")) ||
		slices.ContainsFunc(builds.calls, func(c buildCall) bool { return c.build.Freeze == nil && c.plan.Prepare != nil }) ||
		!slices.ContainsFunc(builds.calls, func(c buildCall) bool { return c.build.Freeze == nil && c.build.Run != nil && string(c.files[".holon/app.txt"]) == "application file" }) {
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
	repo, err := imageRepository(strings.TrimPrefix(h.registryServer.URL, "https://")+"/holon/upload/prod", "grant-secret", h.registryServer.Client())
	noErr(t, err)
	var releases []string
	h.registry.mu.Lock()
	for name := range h.registry.items {
		if tag, ok := strings.CutPrefix(name, "holon/upload/prod/manifests/"+appartifact.ReleasePrefix); ok {
			releases = append(releases, appartifact.ReleasePrefix+tag)
		}
	}
	h.registry.mu.Unlock()
	if len(releases) != 1 {
		t.Fatalf("releases %v", releases)
	}
	release, err := repo.Resolve(t.Context(), releases[0])
	noErr(t, err)
	record, executable, err := appartifact.Read(t.Context(), repo, release)
	if err != nil || record.AppName != "prod" || !strings.HasSuffix(initial[1].Image, "@"+executable.Digest.String()) ||
		len(record.Runtime.Icons) != 1 || record.Runtime.Icons[0].Source != "https://example.com/icon.png" ||
		!record.Runtime.Env["TOKEN"].IsSecret || !record.Runtime.Env["TOKEN"].IsRequired {
		t.Fatalf("release record %+v: %v", record, err)
	}
	if source, err := appartifact.SourceLayer(t.Context(), repo, executable); err != nil || source.Digest != digest.FromString("source of prod") {
		t.Fatalf("source layer %+v: %v", source, err)
	}
	imported, err := imageRepository(strings.TrimPrefix(h.registryServer.URL, "https://")+"/source", "", h.registryServer.Client())
	noErr(t, err)
	if _, err := appartifact.SourceLayer(t.Context(), imported, worker); !errors.Is(err, appartifact.ErrNoSource) {
		t.Fatalf("source layer of foreign image: %v", err)
	}
	if _, err := appartifact.SourceLayer(t.Context(), repo, index.Manifests[0]); !errors.Is(err, appartifact.ErrNoSource) {
		t.Fatalf("source layer of plain manifest: %v", err)
	}
	if strings.Contains(diagnostics.String(), "Timing ") || !strings.Contains(diagnostics.String(), "prod ready") || strings.ContainsAny(diagnostics.String(), "\x1b\r") {
		t.Fatalf("compact deployment output: %q", diagnostics.String())
	}
	wantOut := "Ready MCP tools (all apps) https://" + h.baseHost + "/mcp hosted MCP https://" + h.baseHost + "/mcp/hosted " +
		"prod Browser https://" + h.baseHost + "/ MCP https://" + h.baseHost + "/mcp/prod worker MCP https://" + h.baseHost + "/mcp/worker"
	if strings.Join(strings.Fields(output.String()), " ") != wantOut {
		t.Fatalf("endpoint = %q", output.String())
	}
	output.Reset()
	diagnostics.Reset()
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", checkout, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.Output()
		noErr(t, err)
		return strings.TrimSpace(string(out))
	}
	git("init")
	git("add", ".")
	git("commit", "-m", "deploy")
	head := git("rev-parse", "HEAD")
	testfiles.Write(t, checkout, map[string]string{"notes.md": "outside the app"})
	mu.Lock()
	desired.Apps[1].Image = strings.Replace(initial[1].Image, "registry.example/holon/upload/prod", "old-registry.example/prod", 1)
	mu.Unlock()
	noErr(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "--verbose"}, &output, &diagnostics, runConfig))
	if !strings.Contains(diagnostics.String(), "Timing apps prepare contracts: ") || !strings.Contains(diagnostics.String(), "Timing prod build and upload: 2s") {
		t.Fatalf("verbose deployment hid timings: %q", diagnostics.String())
	}
	mu.Lock()
	if desired.Apps[1].Image != initial[1].Image || !reflect.DeepEqual(sent, &protocol.Revision{Commit: head}) {
		t.Errorf("image=%s sent=%+v want head=%s", desired.Apps[1].Image, sent, head)
	}
	forceConflict = true
	mu.Unlock()
	testfiles.Write(t, root, map[string]string{"notes.md": "inside the app"})
	wantErr(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, runConfig), "another deploy changed prod while this one was in progress")
	mu.Lock()
	if !reflect.DeepEqual(sent, &protocol.Revision{Commit: head, Dirty: true}) {
		t.Errorf("dirty revision = %+v", sent)
	}
	mu.Unlock()
	for _, sc := range []struct{ name, message string }{
		{"progress deadline", "ProgressDeadlineExceeded: prod: unready replacement"},
		{"superseded", "superseded"},
	} {
		t.Run(sc.name, func(t *testing.T) {
			mu.Lock()
			forceConflict, rolloutFailure = false, sc.name
			mu.Unlock()
			output.Reset()
			wantErr(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, runConfig), sc.message)
			if output.Len() != 0 {
				t.Fatalf("failed rollout printed endpoints: %q", output.String())
			}
		})
	}
	for _, sc := range []string{"disjoint update", "lost accepted response"} {
		t.Run(sc, func(t *testing.T) {
			mu.Lock()
			desired, existing, rolloutFailure = protocol.AppsRequest{Apps: slices.Clone(initial)}, true, ""
			forceConflict, loseResponse = sc == "disjoint update", sc == "lost accepted response"
			mu.Unlock()
			cfg := h.run
			cfg.RegistryHTTPClient = installationtest.HTTPClient(func(*http.Request) (*http.Response, error) { return nil, errors.New("no registry access") })
			err := executeCommand(t.Context(), []string{"deploy", "hosted=https://updated.example/mcp"}, nil, nil, cfg)
			mu.Lock()
			defer mu.Unlock()
			noErr(t, err)
			if len(written) != 1 || written[0].Name != "hosted" || written[0].Remote == nil || written[0].Remote.URL != "https://updated.example/mcp" {
				t.Fatalf("selected deployment wrote %#v", written)
			}
		})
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
		{name: "failed named session", flags: []string{"--session", "gentle-otter-482"}, seconds: 86400, wantError: "install hook failed", stored: &protocol.AppAccess{Server: &protocol.AccessRule{}}},
		{name: "cancelled startup", seconds: 86400, wantError: "context canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRunHarness(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var deleted atomic.Bool
			created := protocol.SessionResponse{Name: "gentle-otter-482", UID: "preview-uid", Revision: "1", Generation: 1, ExpiresAt: "2030-01-02T00:00:00Z"}
			access := &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}
			if tc.stored != nil {
				access = tc.stored
				created.Apps = []protocol.App{{Name: "echo", Remote: &protocol.Remote{URL: "https://upstream.example/mcp"}, Access: tc.stored}}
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
				installationtest.WriteJSON(w, created)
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
				installationtest.WriteJSON(w, ready)
			})
			h.control.Handle([]string{protocol.ToolDeleteSession}, map[string]string{"session": "gentle-otter-482"}, func(w http.ResponseWriter, r *http.Request) {
				if args := installationtest.ToolArguments(r); args["skipHooks"] != true || args["expectedRevision"] != "1" {
					t.Errorf("cleanup args = %v", args)
				}
				deleted.Store(true)
				installationtest.WriteJSON(w, protocol.DeleteSessionResult{Deleted: true})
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
			case tc.wantError != "":
				wantErr(t, err, tc.wantError)
			case tc.name == "JSON":
				noErr(t, err)
				var result struct {
					protocol.SessionResponse
					Pages []protocol.SessionEndpoint
				}
				noErr(t, json.Unmarshal(output.Bytes(), &result))
				audience, _ := protocol.SessionAudience(h.server.URL, protocol.ModeDevelopment, "gentle-otter-482")
				if len(result.Endpoints) != 1 || result.Endpoints[0].URL != "https://preview.example/mcp/echo" ||
					!reflect.DeepEqual(result.Pages, []protocol.SessionEndpoint{{Name: "echo", URL: audience + "/echo/"}}) {
					t.Fatalf("detached JSON = %+v", result)
				}
			default:
				noErr(t, err)
				if !strings.Contains(output.String(), "Expires  2030-01-02T00:00:00Z") {
					t.Fatalf("detached output = %s", output.String())
				}
			}
			if deleted.Load() != (tc.wantError != "" && tc.name != "failed named session") {
				t.Fatalf("session cleanup: deleted=%v, error=%v", deleted.Load(), err)
			}
		})
	}
}

func TestDeployTypesCallsToAppsOnTheInstallation(t *testing.T) {
	t.Parallel()
	var built typegen.Served
	noErr(t, json.Unmarshal([]byte(servedContract), &built))
	pinned, err := built.Document("pokeapi")
	noErr(t, err)
	for _, tc := range []struct {
		name, contract, want        string
		status                      int
		untyped, deployed, declared bool
	}{
		{name: "an app the deployment runs is read however long its catalog", contract: strings.Replace(servedContract, `"name":"lookup"`, `"name":"lookup","description":"`+strings.Repeat("a", maxHTTPBody)+`"`, 1), deployed: true},
		{name: "a contract that changed on the installation stops the deployment", contract: strings.Replace(servedContract, `"lookup"`, `"search"`, 1), deployed: true, want: "pokeapi has changed the typed contract expected by checkout"},
		{name: "an app in neither place stops the deployment of a caller that types no calls to it", status: http.StatusNotFound, untyped: true, want: "pokeapi is neither an app in this project nor on the installation"},
		{name: "an app the deployment runs is not read when the caller types no calls to it", status: http.StatusNotFound, untyped: true, deployed: true},
		{name: "a contract the deployer cannot read does not stop the deployment", status: http.StatusForbidden, deployed: true},
		{name: "a remote the deployment names never stops the deployment of a caller built against it", declared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newRunHarness(t)
			doc := descriptorDocument("checkout")
			meta := &typegen.Metadata{Identity: typegen.Identity{Name: doc["name"].(string), Version: doc["version"].(string)}, Requires: map[string]string{"pokeapi": pinned.Digest}}
			docs := map[string]*typegen.Document{pinned.Digest: pinned}
			if tc.untyped {
				meta.Requires, docs = nil, nil
			}
			prod := protocol.SessionResponse{Name: protocol.ProductionName, UID: "production-uid", Revision: "1", Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}}}
			if tc.deployed {
				prod.Apps = []protocol.App{{Name: "pokeapi", Remote: &protocol.Remote{URL: "https://pokeapi.example/mcp"}}}
			}
			doc["packages"].([]any)[0].(map[string]any)["identifier"] = publishTypeMetadata(t, h.registry,
				strings.TrimPrefix(h.registryServer.URL, "https://")+"/checkout", meta, buildOptions{HTTPClient: h.registryServer.Client()}, docs)
			doc["_meta"] = map[string]any{mcpregistry.PublisherMetadata: map[string]any{"sh.holon": map[string]any{"requires": map[string]any{"pokeapi": map[string]any{"url": "https://pokeapi.example/mcp"}}}}}
			catalog := descriptorRegistry(t, doc)
			args := []string{"deploy", "checkout=" + catalog.Registry + "/v0.1/servers/" + url.PathEscape(catalog.Name) + "/versions/" + catalog.Version}
			if tc.declared {
				args = append(args, "pokeapi=https://pokeapi.example/mcp")
			}
			h.anonymous("")
			h.control.Handle([]string{protocol.ToolGetAppContract}, map[string]string{"session": protocol.ProductionName, "app": "pokeapi"}, func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				installationtest.WriteJSON(w, json.RawMessage(tc.contract))
			})
			h.handleGrant(t, "", "", map[string]string{"checkout": "holon/upload/checkout", "pokeapi": "holon/upload/pokeapi"})
			h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": protocol.ProductionName}, func(w http.ResponseWriter, r *http.Request) {
				if installationtest.ToolName(r) == protocol.ToolUpdateSession && !tc.declared {
					var input protocol.UpdateSessionRequest
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
						t.Error(err)
					} else if len(input.Desired.Apps) != 1 || input.Desired.Apps[0].Name != "checkout" || input.Desired.Apps[0].Access.Server.OAuth != nil {
						t.Errorf("updated apps = %+v, want only checkout public", input.Desired.Apps)
					}
				}
				installationtest.WriteJSON(w, prod)
			})
			h.start(t)
			wantErr(t, executeCommand(t.Context(), args, nil, nil, h.run), tc.want)
		})
	}
}

func publishTypeMetadata(t *testing.T, fixture *imageRegistry, image string, metadata *typegen.Metadata, options buildOptions, documents map[string]*typegen.Document) string {
	t.Helper()
	repo, err := imageRepository(image, "", options.HTTPClient)
	noErr(t, err)
	artifact, ownDigest, err := pushTypeMetadata(t.Context(), repo, metadata, documents)
	noErr(t, err)
	platform := fixture.addImage(repo.Reference.Repository, ocispec.ImageConfig{})
	data, _ := json.Marshal(ocispec.Index{
		Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex,
		Manifests: []ocispec.Descriptor{platform, artifact}, Annotations: map[string]string{ociimage.DigestAnnotation: ownDigest},
	})
	index, err := oras.PushBytes(t.Context(), repo, ocispec.MediaTypeImageIndex, data)
	noErr(t, err)
	return image + "@" + index.Digest.String()
}
