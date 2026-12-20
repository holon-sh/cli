package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/fsnotify/fsnotify"
	"github.com/holon-sh/cli/internal/testfiles"
	sharedcli "github.com/holon-sh/cli/pkg/cli"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/oauth2"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/clock"
	testingclock "k8s.io/utils/clock/testing"

	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/installation/installationtest"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/runtimecontract"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func decodeJSON[T any](t *testing.T, r *http.Request) T {
	t.Helper()
	var value T
	if err := json.NewDecoder(r.Body).Decode(&value); err != nil {
		t.Error(err)
	}
	return value
}

func assertErr(t *testing.T, err error, want string) {
	t.Helper()
	if (err == nil) != (want == "") || err != nil && !strings.Contains(err.Error(), want) {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func writeStatusJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set(protocol.HeaderContentType, protocol.MIMEApplicationJSON)
	w.WriteHeader(status)
	if text, ok := value.(string); ok {
		_, _ = io.WriteString(w, text)
		return
	}
	_ = json.NewEncoder(w).Encode(value)
}

func testApp(name string) protocol.App {
	return protocol.App{
		Name: name, Image: "registry.example/" + name + "@sha256:" + strings.Repeat("a", 64),
		Access: &protocol.AppAccess{Server: &protocol.AccessRule{}},
	}
}

func executeCommand(ctx context.Context, args []string, stdout, stderr io.Writer, config commandConfig) error {
	return executeCommandWithInput(ctx, args, nil, stdout, stderr, config)
}

func executeCommandWithInput(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, config commandConfig) error {
	config.Auth.Env = append([]string{"HOLON_ORIGIN="}, config.Auth.Env...)
	command := sharedcli.NewCommand("dev", nil)
	command.AddCommand(newCommands(config)...)
	command.SetArgs(args)
	command.SetIn(stdin)
	command.SetOut(cmp.Or(stdout, io.Discard))
	command.SetErr(cmp.Or(stderr, io.Discard))
	return command.ExecuteContext(ctx)
}

func TestRunRejectsInvalidInputs(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	project := filepath.Join(root, manifestFileName)
	testfiles.Write(t, root, map[string]string{manifestFileName: manifestFixture})
	for _, tc := range []struct {
		want string
		args []string
	}{
		{`unknown app "missing"`, []string{"dev", "alpha", "missing", "--file", project}},
		{"--ttl requires --detach", []string{"dev", "--ttl", "24h", "--file", project}},
		{"--json requires --detach", []string{"dev", "--json", "--file", project}},
		{"--session requires --detach", []string{"dev", "--session", "cli-pr-42", "--file", project}},
		{"whole seconds", []string{"dev", "--detach", "--ttl", "0s", "--file", project}},
		{"whole seconds", []string{"dev", "--detach", "--ttl", "1.5s", "--file", project}},
		{"whole seconds", []string{"dev", "--detach", "--ttl", "192h", "--file", project}},
		{"--env must be dev or prod", []string{"config", "set", "--env", "staging", "chat", "API_URL", "value"}},
		{"--session requires a development session", []string{"config", "set", "--session", "production", "chat", "API_URL", "value"}},
		{`invalid variable name "not-valid"`, []string{"config", "set", "chat", "not-valid", "value"}},
		{`invalid app name "Chat"`, []string{"config", "set", "Chat", "API_URL", "value"}},
		{`invalid session name "production"`, []string{"session", "delete", "production"}},
		{`invalid session name ""`, []string{"dev", "--detach", "--session", "", "--file", project}},
	} {
		assertErr(t, executeCommand(t.Context(), tc.args, nil, nil, commandConfig{Auth: ClientConfig{ConfigDir: t.TempDir()}}), tc.want)
	}
}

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
		{name: "build failure", command: "deploy", session: true, failure: `{"error":{"code":"invalid_request","message":"the install or build failed: exit status 1"},"output":"npm error missing: fixture-package\n"}`, want: "build alpha: the install or build failed: exit status 1\nnpm error missing: fixture-package"},
		{name: "type check", command: "deploy", session: true, checkRan: &runtimecontract.Ran{ExitCode: 2, Stdout: "server.js(1,7): error TS2322: Type 'string' is not assignable to type 'number'.\n"}, want: "alpha does not type-check against its typed contracts:\nserver.js(1,7): error TS2322"},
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
			h.control.Handle([]string{protocol.ToolUploadGrant}, nil, func(w http.ResponseWriter, _ *http.Request) {
				installationtest.WriteJSON(w, protocol.UploadGrant{Grant: "grant-secret", Registry: "registry.example", Repositories: map[string]string{"alpha": "holon/upload/alpha"}})
			})
			h.start(t)
			assertErr(t, executeCommand(t.Context(), []string{tc.command, "alpha=" + root}, nil, nil, h.run), tc.want)
			builds.mu.Lock()
			defer builds.mu.Unlock()
			if tc.command == "deploy" && (builds.sessions != 0) != tc.session || builds.deleted != builds.sessions {
				t.Fatalf("build sessions created %d, deleted %d; want one created and deleted: %t", builds.sessions, builds.deleted, tc.session)
			}
		})
	}
}

func stepUntil(t *testing.T, fc *testingclock.FakeClock, step time.Duration, observed func() bool) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(t.Context(), 5*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
		if observed() {
			return true, nil
		}
		fc.Step(step)
		return false, nil
	}); err != nil {
		t.Fatalf("condition was not observed: %v", err)
	}
}

type fakeWatcher chan fsnotify.Event

func (fakeWatcher) Add(string) error { return nil }

func (w fakeWatcher) Close() error {
	close(w)
	return nil
}

func (w fakeWatcher) events() (<-chan fsnotify.Event, <-chan error) { return w, nil }

type fakeFiles struct {
	mu      sync.Mutex
	watcher fakeWatcher
}

func (f *fakeFiles) watch() (fileWatcher, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.watcher = make(fakeWatcher)
	return f.watcher, nil
}

func (f *fakeFiles) save(t *testing.T, root string, files map[string]string) {
	t.Helper()
	testfiles.Write(t, root, files)
	f.mu.Lock()
	defer f.mu.Unlock()
	for name := range files {
		f.watcher <- fsnotify.Event{Name: filepath.Join(root, name), Op: fsnotify.Write}
	}
}

type runHarness struct {
	mux            *http.ServeMux
	control        *installationtest.ControlFixtures
	server         *httptest.Server
	registry       *imageRegistry
	registryServer *httptest.Server
	baseHost       string
	files          fakeFiles
	run            commandConfig
}

func newRunHarness(t *testing.T) *runHarness {
	t.Helper()
	h := &runHarness{mux: http.NewServeMux()}
	h.registry, h.registryServer = buildRegistry(t)
	h.control = installationtest.NewControlFixtures(t, h.mux)
	installationtest.MountDeviceAuth(t, h.mux, func() string { return h.server.URL + "/" },
		func(r *http.Request) { installationtest.AssertOrigin(t, r, h.baseHost) }, 3600, 0, nil)
	return h
}

const servedContract = `{"serverInfo":{"name":"example.com/alpha","version":"1","description":"alpha"},"capabilities":{"tools":{}},"lists":{"tools/list":{"pages":[{"tools":[{"name":"lookup","inputSchema":{"type":"object"}}]}]}}}`

func (h *runHarness) anonymous(prefix string) {
	h.mux.HandleFunc("GET "+protocol.APIPathInfo, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, protocol.Info{
			Installation: protocol.InstallationReference{Origin: h.server.URL, UID: "test-installation"}, ImageRepositoryPrefix: prefix,
		})
	})
}

func (h *runHarness) start(t *testing.T) {
	t.Helper()
	h.server = httptest.NewTLSServer(h.mux)
	t.Cleanup(h.server.Close)
	h.baseHost = strings.TrimPrefix(h.server.URL, "https://")
	stateDir := t.TempDir()
	auth := ClientConfig{Env: []string{"DOCKER_HOST=unix:///tmp/holon-test.sock"}, ConfigDir: stateDir, HTTPClient: installationtest.OriginClient(h.server)}
	if manager := newManager(t, h.server, stateDir); manager.info.OAuth != nil {
		seedAdminCredentials(t, manager, oauth2.Token{AccessToken: "access-token", RefreshToken: "refresh-token", TokenType: "Bearer", Expiry: time.Now().Add(time.Hour)})
	}
	testfiles.Write(t, stateDir, map[string]string{"config.json": fmt.Sprintf(`{"origin":%q}`, h.server.URL)})
	registryHost := strings.TrimPrefix(h.registryServer.URL, "https://")
	h.run = commandConfig{
		RegistryHTTPClient: installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
			clone := r.Clone(r.Context())
			if clone.URL.Host == "registry.example" {
				clone.URL.Host, clone.Host = registryHost, registryHost
			}
			response, err := h.registryServer.Client().Transport.RoundTrip(clone)
			if response != nil {
				response.Request = r
			}
			return response, err
		}),
		Auth: auth, watch: h.files.watch,
	}
}

func startDev(t *testing.T, config commandConfig, args ...string) (stdout, stderr *installationtest.ObservedOutput, stop func() error) {
	ctx, cancel := context.WithCancel(t.Context())
	stdout, stderr = &installationtest.ObservedOutput{OnWrite: func(string) {}}, &installationtest.ObservedOutput{OnWrite: func(string) {}}
	done := make(chan error, 1)
	go func() { done <- executeCommand(ctx, append([]string{"dev"}, args...), stdout, stderr, config) }()
	return stdout, stderr, func() error {
		cancel()
		return <-done
	}
}

func TestProgressTransitions(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		state         tea.ProgramState
		err           error
	}{
		{"terminal canceled", "Canceled", "idle", context.Canceled},
		{"terminal succeeded", "Finished", "done", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stream bytes.Buffer
			output, _, _ := newProgressOutput(io.Discard, &stream, false, clock.RealClock{})
			output.program = tea.NewProgram(&progressModel{spinner: spinner.New(spinner.WithSpinner(spinner.MiniDot))},
				tea.WithOutput(&stream), tea.WithInput(nil), tea.WithoutSignalHandler(),
				tea.WithEnvironment([]string{"TERM=xterm-256color"}), tea.WithWindowSize(120, 40))
			output.renderer.Go(func() error { _, err := output.program.Run(); return err })
			for range 2 {
				output.working("alpha")
				output.problem("editor imports", errors.New("write failed"))
				output.headline("Watching for changes", tea.ProgramStateIdle)
			}
			output.problem("editor imports", nil)
			output.problem("never reported", nil)
			output.problem("remote deployment", errors.New("update failed"))
			must(t, output.finish(tc.err, "Finished"))
			visible := strings.Join(strings.Fields(ansi.Strip(stream.String())), " ")
			for _, want := range []string{"alpha not updated", "remote deployment update failed", tc.message} {
				if !strings.Contains(visible, want) {
					t.Fatalf("final terminal status = %q, missing %q", visible, want)
				}
			}
			reports := strings.Join(regexp.MustCompile("\x1b]7501;[^\x07]*\x07").FindAllString(stream.String(), -1), "")
			want := strings.Join([]string{
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon/items/8ed3f6ad685b959e", Title: "alpha", State: tea.ProgramStateWorking}),
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon/items/9bc75227413e7819", Title: "editor imports", Message: "write failed", State: tea.ProgramStateError}),
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon", Message: "Watching for changes", State: tea.ProgramStateIdle}),
				ansi.ClearProgramStatusID("holon/items/9bc75227413e7819"),
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon/items/19f0c1dff4fa16b3", Title: "remote deployment", Message: "update failed", State: tea.ProgramStateError}),
				ansi.ClearProgramStatusID("holon/items"),
				ansi.SetProgramStatus(tea.ProgramStatus{App: "holon", ID: "holon", Message: tc.message, State: tc.state}),
			}, "")
			if reports != want {
				t.Fatalf("OSC reports = %q, want %q", reports, want)
			}
		})
	}
	var stream bytes.Buffer
	output, _, _ := newProgressOutput(io.Discard, &stream, false, clock.RealClock{})
	output.working("alpha")
	output.unrecorded("alpha", errors.New("refused"))
	output.ready("alpha")
	if shown := stream.String(); !strings.Contains(shown, "a restart loses it: refused") || strings.Contains(shown, "ready") {
		t.Fatalf("status lines = %q", shown)
	}
	stream.Reset()
	found := []typegen.Finding{{Message: "get: has no outputSchema"}}
	for _, findings := range [][]typegen.Finding{found, found, nil, found} {
		output.findings("orders", findings)
	}
	if want := strings.Repeat("orders: get: has no outputSchema\n", 2); stream.String() != want {
		t.Fatalf("printed %q, want %q", stream.String(), want)
	}
	stream.Reset()
	dev := devLoop{clock: clock.RealClock{}, options: buildOptions{output: output}}
	for _, ready := range []string{"False", "True"} {
		must(t, dev.poll(protocol.SessionResponse{Generation: 1, Conditions: []protocol.Condition{
			{Type: protocol.ConditionReady, Status: ready, Reason: protocol.ReasonProgressDeadline, Message: "rollout failed"},
			{Type: protocol.ConditionAvailable, Status: "True"},
		}}, nil))
	}
	want := "remote deployment remote update failed; existing service remains available (generation 1): ProgressDeadlineExceeded: rollout failed\n" +
		"remote deployment ok\n"
	if stream.String() != want {
		t.Fatalf("deployment reports = %q, want %q", stream.String(), want)
	}
}

func TestDevStopsWhenReauthenticationIsRequired(t *testing.T) {
	t.Parallel()
	server := newAuthTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") == "refresh_token" {
			writeStatusJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		installationtest.WriteJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access", "refresh_token": "refresh"})
	})
	manager := newManager(t, server, t.TempDir())
	must(t, manager.loginInteractive(t.Context()))
	if err := (&devLoop{options: buildOptions{manager: manager}}).poll(manager.Session(t.Context(), "gentle-otter-482")); !errors.Is(err, errReauthenticationRequired) {
		t.Fatalf("poll = %v, want %v", err, errReauthenticationRequired)
	}
}

func apiSession(names ...string) map[string]any {
	response, apps := installationtest.SessionResponse("gentle-otter-482", ""), make([]protocol.App, len(names))
	for i, name := range names {
		apps[i] = protocol.App{Name: name}
	}
	response["apps"] = apps
	return response
}

func TestRunDevRemoteWithoutBuildContext(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	testfiles.Write(t, root, map[string]string{manifestFileName: "apps:\n- name: unused\n  path: ./not-checked-out\n"})
	want := map[string]string{"alpha": "https://alpha.example/mcp", "delta": "https://delta.example/mcp"}
	h := newRunHarness(t)
	h.control.Handle([]string{protocol.ToolCreateSession, protocol.ToolGetSession}, nil, func(w http.ResponseWriter, r *http.Request) {
		if installationtest.ToolName(r) == protocol.ToolCreateSession {
			input, got := decodeJSON[protocol.AppsRequest](t, r), map[string]string{}
			for _, app := range input.Apps {
				if app.Remote == nil || app.Image != "" || app.Port != 0 {
					t.Errorf("unexpected remote app: %#v", app)
				} else {
					got[app.Name] = app.Remote.URL
				}
			}
			if len(input.Apps) != len(want) || !maps.Equal(got, want) {
				t.Errorf("remote session = %v, want %v", got, want)
			}
		}
		installationtest.WriteJSON(w, apiSession("alpha", "delta"))
	})
	h.start(t)
	fc := testingclock.NewFakeClock(time.Now())
	h.run.Clock = fc
	stdout, _, stop := startDev(t, h.run, "delta=https://delta.example/mcp", "alpha=https://alpha.example/mcp", "delta")
	stepUntil(t, fc, workflowPoll, func() bool { return strings.Contains(stdout.String(), "/mcp/alpha") })
	must(t, stop())
}

func TestDeployAccessAndRegistries(t *testing.T) {
	signIn := &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{}}}
	stored := protocol.App{
		Name: "hosted", Remote: &protocol.Remote{URL: "https://mcp.example/mcp"}, Registries: []string{},
		Access: &protocol.AppAccess{Server: &protocol.AccessRule{OAuth: &protocol.OAuthRequirement{Scopes: []string{"app:hosted:read"}}}},
	}
	for _, test := range []struct {
		name     string
		stored   []protocol.App
		identity bool
		want     protocol.App
	}{
		{"an app in production keeps its rule and registries", []protocol.App{stored}, true, protocol.App{Access: stored.Access, Registries: stored.Registries}},
		{"a new app requires sign-in", nil, true, protocol.App{Access: signIn}},
		{"a new app is public without an identity provider", nil, false, protocol.App{Access: &protocol.AppAccess{Server: &protocol.AccessRule{}}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newRunHarness(t)
			if !test.identity {
				h.anonymous("")
			}
			var sent []protocol.App
			h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": "production"},
				func(w http.ResponseWriter, r *http.Request) {
					apps := test.stored
					if installationtest.ToolName(r) == protocol.ToolUpdateSession {
						sent = decodeJSON[protocol.UpdateSessionRequest](t, r).Desired.Apps
						apps = sent
					} else if apps == nil {
						http.NotFound(w, r)
						return
					}
					installationtest.WriteJSON(w, protocol.SessionResponse{
						Name: "production", UID: "production-uid", Revision: "1", Apps: apps,
						Conditions: []protocol.Condition{{Type: protocol.ConditionReady, Status: protocol.ConditionTrue}},
					})
				})
			h.start(t)
			must(t, executeCommand(t.Context(), []string{"deploy", "hosted=https://mcp.example/mcp"}, nil, nil, h.run))
			if len(sent) != 1 || !reflect.DeepEqual(protocol.App{Access: sent[0].Access, Registries: sent[0].Registries}, test.want) {
				t.Fatalf("deployed apps = %+v, want %+v", sent, test.want)
			}
		})
	}
}

func TestRunDeployLifecycle(t *testing.T) {
	t.Parallel()
	checkout := t.TempDir()
	root := filepath.Join(checkout, "prod")
	document := withHolonMeta(descriptorDocument("prod"), map[string]any{"requires": map[string]any{"worker": map[string]any{}}})
	document["icons"] = []any{map[string]any{"src": "https://example.com/icon.png", "theme": "light"}}
	document["packages"].([]any)[0].(map[string]any)["environmentVariables"] = []any{map[string]any{"name": "TOKEN", "isSecret": true, "isRequired": true}}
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
	worker := addTestIndex(h.registry, addTestImage(t, h.registry, "amd64", ocispec.ImageConfig{}, nil))
	manifestPath := filepath.Join(root, "holon.yaml")
	testfiles.Write(t, root, map[string]string{"holon.yaml": "apps:\n  - {name: prod, mount: /, path: .}\n  - {name: worker, image: registry.example/source@" + worker.Digest.String() + "}\n"})
	builds := serveBuilds(t, h)
	builds.duringFreeze = func() { buildClock.Step(2 * time.Second) }
	h.control.Handle([]string{protocol.ToolUploadGrant}, nil, func(w http.ResponseWriter, r *http.Request) {
		installationtest.AssertOrigin(t, r, "admin."+h.baseHost)
		if len(decodeJSON[protocol.UploadRequest](t, r).Apps) == 0 {
			t.Fatal("empty production upload")
		}
		installationtest.WriteJSON(w, protocol.UploadGrant{
			Grant: "grant-secret", Registry: "registry.example",
			Repositories: map[string]string{"prod": "holon/upload/prod", "hosted": "unused", "worker": "holon/upload/worker"},
		})
	})
	h.control.Handle([]string{protocol.ToolGetSession, protocol.ToolUpdateSession}, map[string]string{"session": "production"},
		func(w http.ResponseWriter, r *http.Request) {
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
				generation, conditions := int64(revision), []protocol.Condition{{Type: protocol.ConditionReady, Status: "True", Reason: "Ready"}}
				if rolloutFailure != "" {
					conditions = []protocol.Condition{
						{Type: protocol.ConditionReady, Status: "False", Reason: protocol.ReasonProgressDeadline, Message: "prod: unready replacement"},
						{Type: protocol.ConditionAvailable, Status: "True"},
					}
					if rolloutFailure == "superseded" {
						generation++
						desired.Apps[1].Port = 4001
					}
				}
				installationtest.WriteJSON(w, protocol.SessionResponse{
					Name: "production", UID: "production-uid", Apps: desired.Apps, Generation: generation, Revision: strconv.Itoa(revision), Conditions: conditions,
				})
			case protocol.ToolUpdateSession:
				input := decodeJSON[protocol.UpdateSessionRequest](t, r)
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
					return slices.ContainsFunc(written, func(update protocol.App) bool { return update.Name == app.Name })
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
	must(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "hosted=https://mcp.example/mcp", "prod", "worker"}, &output, &diagnostics, runConfig))
	mu.Lock()
	initial := slices.Clone(desired.Apps)
	mu.Unlock()
	steps, err := recipe.Read(os.DirFS(root))
	must(t, err)
	builds.mu.Lock()
	build := builds.calls[slices.IndexFunc(builds.calls, func(call buildCall) bool { return call.build.Freeze != nil })]
	wantPlan := runtimecontract.Plan{Install: runtimecontract.Install{Commands: steps.Deploy.Install}, Prepare: steps.Deploy.Build}
	if builds.sessions != 1 || builds.deleted != 1 || !reflect.DeepEqual(build.plan, wantPlan) || string(build.files[".holon/app.txt"]) != "application file" || !bytes.Contains(build.files["generated/holon-sh/tools/worker/index.mjs"], []byte("lookup")) ||
		slices.ContainsFunc(builds.calls, func(call buildCall) bool { return call.build.Freeze == nil && call.plan.Prepare != nil }) ||
		!slices.ContainsFunc(builds.calls, func(call buildCall) bool {
			return call.build.Freeze == nil && call.build.Run != nil && string(call.files[".holon/app.txt"]) == "application file"
		}) {
		t.Fatalf("%d build sessions, deleted %d times, build calls %+v", builds.sessions, builds.deleted, builds.calls)
	}
	builds.mu.Unlock()
	index, manifest, config := assembledImage(t, h.registry, initial[slices.IndexFunc(initial, func(app protocol.App) bool { return app.Name == "prod" })].Image)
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
	repository, err := imageRepository(strings.TrimPrefix(h.registryServer.URL, "https://")+"/holon/upload/prod", "grant-secret", h.registryServer.Client())
	must(t, err)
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
	release, err := repository.Resolve(t.Context(), releases[0])
	must(t, err)
	record, executable, err := appartifact.Read(t.Context(), repository, release)
	if err != nil || record.AppName != "prod" || !strings.HasSuffix(initial[1].Image, "@"+executable.Digest.String()) ||
		len(record.Runtime.Icons) != 1 || record.Runtime.Icons[0].Source != "https://example.com/icon.png" ||
		!record.Runtime.Env["TOKEN"].IsSecret || !record.Runtime.Env["TOKEN"].IsRequired {
		t.Fatalf("release record %+v: %v", record, err)
	}
	if source, err := appartifact.SourceLayer(t.Context(), repository, executable); err != nil || source.Digest != digest.FromString("source of prod") {
		t.Fatalf("source layer %+v: %v", source, err)
	}
	if strings.Contains(diagnostics.String(), "Timing ") || !strings.Contains(diagnostics.String(), "prod ready") || strings.ContainsAny(diagnostics.String(), "\x1b\r") {
		t.Fatalf("compact deployment output: %q", diagnostics.String())
	}
	// The summary names the remote app without a page, and nothing else production runs.
	wantOutput := "Ready MCP tools (all apps) https://" + h.baseHost + "/mcp hosted MCP https://" + h.baseHost + "/mcp/hosted " +
		"prod Browser https://" + h.baseHost + "/ MCP https://" + h.baseHost + "/mcp/prod worker MCP https://" + h.baseHost + "/mcp/worker"
	if strings.Join(strings.Fields(output.String()), " ") != wantOutput {
		t.Fatalf("endpoint = %q", output.String())
	}
	output.Reset()
	diagnostics.Reset()
	git := func(args ...string) string {
		command := exec.Command("git", append([]string{"-C", checkout, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
		command.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := command.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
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
	must(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath, "--verbose"}, &output, &diagnostics, runConfig))
	if !strings.Contains(diagnostics.String(), "Timing apps prepare contracts: ") || !strings.Contains(diagnostics.String(), "Timing prod build and upload: 2s") {
		t.Fatalf("verbose deployment hid build output or timings: %q", diagnostics.String())
	}
	mu.Lock()
	if desired.Apps[1].Image != initial[1].Image || !reflect.DeepEqual(sent, &protocol.Revision{Commit: head}) {
		t.Errorf("image=%s revision=%+v, want %s commit %s", desired.Apps[1].Image, sent, initial[1].Image, head)
	}
	forceConflict = true
	mu.Unlock()
	testfiles.Write(t, root, map[string]string{"notes.md": "inside the app"})
	assertErr(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, runConfig), "another deploy changed prod while this one was in progress")
	mu.Lock()
	if !reflect.DeepEqual(sent, &protocol.Revision{Commit: head, Dirty: true}) {
		t.Errorf("deploy from a changed checkout sent revision %+v, want commit %s and dirty", sent, head)
	}
	mu.Unlock()
	for _, scenario := range []struct{ name, message string }{
		{"progress deadline", "ProgressDeadlineExceeded: prod: unready replacement"},
		{"superseded", "superseded"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			mu.Lock()
			forceConflict, rolloutFailure = false, scenario.name
			mu.Unlock()
			output.Reset()
			assertErr(t, executeCommand(t.Context(), []string{"deploy", "--file", manifestPath}, &output, nil, runConfig), scenario.message)
			if output.Len() != 0 {
				t.Fatalf("failed rollout printed endpoints: %q", output.String())
			}
		})
	}
	for _, scenario := range []string{"disjoint update", "lost accepted response"} {
		t.Run(scenario, func(t *testing.T) {
			mu.Lock()
			desired, existing, rolloutFailure = protocol.AppsRequest{Apps: slices.Clone(initial)}, true, ""
			forceConflict, loseResponse = scenario == "disjoint update", scenario == "lost accepted response"
			mu.Unlock()
			runConfig := h.run
			runConfig.RegistryHTTPClient = installationtest.HTTPClient(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("no access to unrelated application images")
			})
			err := executeCommand(t.Context(), []string{"deploy", "hosted=https://updated.example/mcp"}, nil, nil, runConfig)
			mu.Lock()
			defer mu.Unlock()
			if err != nil || len(written) != 1 || written[0].Name != "hosted" || written[0].Remote == nil || written[0].Remote.URL != "https://updated.example/mcp" {
				t.Fatalf("selected deployment (%v) wrote %#v, want only the updated hosted app", err, written)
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
				access, created.Apps = tc.stored, []protocol.App{{Name: "echo", Remote: &protocol.Remote{URL: "https://upstream.example/mcp"}, Access: tc.stored}}
			}
			h.control.Handle([]string{protocol.ToolCreateSession}, nil, func(w http.ResponseWriter, r *http.Request) {
				request := decodeJSON[protocol.AppsRequest](t, r)
				if request.TTLSeconds == nil || *request.TTLSeconds != tc.seconds || len(request.Apps) != 1 || !reflect.DeepEqual(request.Apps[0].Access, access) {
					t.Errorf("detached request: %#v", request)
				}
				created.Apps = request.Apps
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
					t.Errorf("cleanup must bypass hooks at the current revision: %v", args)
				}
				deleted.Store(true)
				installationtest.WriteJSON(w, protocol.DeleteSessionResult{Deleted: true})
			})
			h.start(t)
			var output bytes.Buffer
			err := executeCommand(ctx, append([]string{"dev", "echo=https://upstream.example/mcp", "--detach"}, tc.flags...), &output, nil, h.run)
			assertErr(t, err, tc.wantError)
			if tc.name == "JSON" {
				var result protocol.SessionResponse
				if err := json.Unmarshal(output.Bytes(), &result); err != nil || len(result.Endpoints) != 1 || result.Endpoints[0].URL != "https://preview.example/mcp/echo" {
					t.Fatalf("detached JSON = %+v (%v) output=%s", result, err, output.String())
				}
			} else if tc.wantError == "" && !strings.Contains(output.String(), "Expires  2030-01-02T00:00:00Z") {
				t.Fatalf("detached session output=%s", output.String())
			}
			if deleted.Load() != (tc.wantError != "" && tc.name != "failed named session") {
				t.Fatalf("session cleanup: deleted=%v, error=%v", deleted.Load(), err)
			}
		})
	}
}

func TestSessionDelete(t *testing.T) {
	h := newRunHarness(t)
	var deleted atomic.Bool
	h.control.Handle([]string{protocol.ToolGetSession}, map[string]string{"session": "cli-pr-42"}, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, protocol.SessionResponse{Name: "cli-pr-42"})
	})
	h.control.Handle([]string{protocol.ToolDeleteSession}, map[string]string{"session": "cli-pr-42"}, func(w http.ResponseWriter, _ *http.Request) {
		deleted.Store(true)
		installationtest.WriteJSON(w, protocol.DeleteSessionResult{Deleted: true})
	})
	h.control.Handle([]string{protocol.ToolGetSession}, map[string]string{"session": "cli-pr-7"}, http.NotFound)
	h.start(t)
	for _, name := range []string{"cli-pr-42", "cli-pr-7"} {
		if err := executeCommand(t.Context(), []string{"session", "delete", name}, nil, nil, h.run); err != nil {
			t.Fatalf("delete %s = %v", name, err)
		}
	}
	if !deleted.Load() {
		t.Fatal("the installation received no delete for cli-pr-42")
	}
}

func TestLogs(t *testing.T) {
	const traceback = "Tool 'boom' raised an unexpected exception\nTraceback (most recent call last):\nRuntimeError: boom"
	h := newRunHarness(t)
	h.control.Handle([]string{protocol.ToolGetLogs}, map[string]string{"session": "production"}, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, map[string]any{"records": []map[string]string{{"time": "2026-11-09T10:00:00.2Z", "app": "alpha", "body": traceback, "traceId": "aaaa"}}})
	})
	h.control.Handle([]string{protocol.ToolListSessions}, nil, func(w http.ResponseWriter, _ *http.Request) {
		installationtest.WriteJSON(w, map[string]any{"items": []protocol.SessionResponse{{Name: "gentle-otter-482", Apps: []protocol.App{{Name: "alpha"}}}, {Name: "quiet-heron-7"}}})
	})
	for _, session := range []string{"gentle-otter-482", "quiet-heron-7"} {
		h.mux.HandleFunc("GET /sessions/"+session+"/logs", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "2026-11-09T10:00:00.1Z  alpha "+session+"\n")
		})
	}
	h.start(t)
	var out bytes.Buffer
	must(t, executeCommand(t.Context(), []string{"logs", "alpha", "--env", "prod"}, &out, nil, h.run))
	local := time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC).Local().Format("15:04:05")
	if want := local + "  alpha " + traceback + " trace_id=aaaa\n"; out.String() != want {
		t.Fatalf("production = %q, want %q", out.String(), want)
	}
	ctx, cancel := context.WithCancel(t.Context())
	followed := &installationtest.ObservedOutput{OnWrite: func(string) { cancel() }}
	if err := executeCommand(ctx, []string{"logs", "alpha", "-f"}, followed, nil, h.run); !errors.Is(err, context.Canceled) || followed.String() != local+"  alpha gentle-otter-482\n" {
		t.Fatalf("follow = %v, output = %q", err, followed.String())
	}
	assertErr(t, executeCommand(t.Context(), []string{"logs"}, nil, nil, h.run), "choose a development session with --session: gentle-otter-482, quiet-heron-7")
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
		var refreshes int
		var since []string
		mux := http.NewServeMux()
		installationtest.MountDeviceAuth(t, mux, func() string { return "https://apps.example.test/" }, nil, 0, 0,
			func(w http.ResponseWriter, _ *http.Request) {
				if refreshes++; refreshes == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				installationtest.WriteJSON(w, map[string]any{"token_type": "Bearer", "access_token": "access", "expires_in": 3600})
			})
		mux.HandleFunc("GET /sessions/alpha/logs", func(w http.ResponseWriter, r *http.Request) {
			since = append(since, r.URL.Query().Get("since"))
			w.Header().Set(protocol.HeaderContentType, protocol.MIMETextPlain)
			body := first + second
			if len(since) > 1 {
				body += third // The server replays its backlog from since.
			}
			_, _ = io.WriteString(w, body)
		})
		transport := installationtest.HTTPClient(func(r *http.Request) (*http.Response, error) {
			response := httptest.NewRecorder()
			mux.ServeHTTP(response, r)
			return response.Result(), nil
		})
		client, err := NewClient(t.Context(), ClientConfig{Origin: "https://apps.example.test", ConfigDir: t.TempDir(), HTTPClient: transport})
		must(t, err)
		seedAdminCredentials(t, client, oauth2.Token{AccessToken: "expired", RefreshToken: "refresh", TokenType: "Bearer", Expiry: time.Now()})
		output := &installationtest.ObservedOutput{OnWrite: func(text string) {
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
