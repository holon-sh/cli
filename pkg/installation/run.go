package installation

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"

	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/opencontainers/go-digest"
)

const (
	workflowPoll    = time.Second
	renewalInterval = time.Minute

	// sessionWait is how long the server holds a get_session that names a revision.
	sessionWait = 30 * time.Second
)

type commandConfig struct {
	manifest           manifestSpec
	apps               []string
	devTTLSeconds      *int64
	devSession         string
	RegistryHTTPClient *http.Client
	Auth               ClientConfig
	Clock              clock.WithTickerAndDelayedExecution
	watch              func() (fileWatcher, error)
	verbose            bool
	jsonOutput         bool
	output             *progressOutput
}

func (c commandConfig) buildOptions(manager *Client, host protocol.Host) buildOptions {
	return buildOptions{manager: manager, host: host, HTTPClient: c.RegistryHTTPClient, Env: c.Auth.Env, output: c.output}
}

func (c commandConfig) clock() clock.WithTickerAndDelayedExecution {
	return cmp.Or[clock.WithTickerAndDelayedExecution](c.Clock, clock.RealClock{})
}

func resolveManifestFile(arg string) (manifestSpec, error) {
	if arg == "" {
		defaults := []string{manifestFileName, "holon.yml"}
		i := slices.IndexFunc(defaults, func(name string) bool {
			_, err := os.Lstat(name)
			return !errors.Is(err, os.ErrNotExist)
		})
		if i < 0 {
			return manifestSpec{}, nil
		}
		arg = defaults[i]
	}
	absolute, err := filepath.Abs(arg)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("resolve config file: %w", err)
	}
	if err := regularNoSymlink(absolute, "manifest"); err != nil {
		return manifestSpec{}, fmt.Errorf("read manifest %s: %w", absolute, err)
	}
	data, err := os.ReadFile(absolute)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("read manifest %s: %w", absolute, err)
	}
	return parseManifest(data, absolute)
}

func resolveManifest(ctx context.Context, options buildOptions, manifest manifestSpec, apps ...string) (manifestSpec, error) {
	if _, err := options.manager.controlToken(ctx); err != nil {
		return manifestSpec{}, err
	}
	resolved, err := resolveManifestGraph(ctx, manifest, apps...)
	if err != nil {
		return manifestSpec{}, err
	}
	identity := options.manager.info.OAuth != nil
	for i := range resolved.Apps {
		if app := &resolved.Apps[i].resolved; app.Access == nil {
			app.Access = &protocol.AppAccess{Server: &protocol.AccessRule{}}
			if identity {
				app.Access.Server.OAuth = &protocol.OAuthRequirement{}
			}
		}
	}
	if err := protocol.AccessPolicy(resolved.declarations(), identity); err != nil {
		return manifestSpec{}, err
	}
	for i := range resolved.Apps {
		app := &resolved.Apps[i]
		if app.resolved.Image == "" {
			continue
		}
		if app.resolved.Image, app.resolved.expects, err = imageExpectations(ctx, app.resolved.Image, options); err != nil {
			return manifestSpec{}, err
		}
	}
	return resolved, nil
}

func uploadManifest(ctx context.Context, resolved manifestSpec, options buildOptions) (protocol.AppsRequest, error) {
	upload := newImageUpload(options, resolved)
	shipped, err := shipApps(ctx, resolved, upload, options)
	if err != nil {
		return protocol.AppsRequest{}, err
	}
	prepared, cleanup, err := prepareManifestTypes(ctx, shipped, options, nil)
	if err != nil {
		return protocol.AppsRequest{}, err
	}
	defer cleanup()
	built, err := buildSources(ctx, prepared, upload, options)
	if err != nil {
		return protocol.AppsRequest{}, err
	}
	if options.host != protocol.DevHost {
		if err := currentTypeSources(prepared); err != nil {
			return protocol.AppsRequest{}, err
		}
	}
	return protocol.AppsRequest{RequestID: strings.ToLower(rand.Text()), Apps: built.declarations()}, nil
}

func imageDestination(ctx context.Context, manager *Client, host protocol.Host, manifest manifestSpec) (protocol.UploadGrant, error) {
	names := make([]string, 0, len(manifest.Apps))
	for _, app := range manifest.Apps {
		names = append(names, app.Name)
	}
	if prefix := manager.info.ImageRepositoryPrefix; prefix != "" {
		registry, repository, _ := strings.Cut(prefix, "/")
		repositories := make(map[string]string, len(names))
		for _, name := range names {
			repositories[name] = repository + "/" + name
		}
		return protocol.UploadGrant{Registry: registry, Repositories: repositories}, nil
	}
	var grant protocol.UploadGrant
	upload := protocol.UploadRequest{Apps: names}
	err := manager.Call(ctx, host, protocol.ToolUploadGrant, upload, &grant)
	return grant, err
}

func runDev(ctx context.Context, apps []string, stdout, stderr io.Writer, config commandConfig) error {
	resultWriter := stdout
	if config.jsonOutput {
		stdout = stderr
	}
	config.output.headline(deployingApps, tea.ProgramStateWorking)
	manager, err := NewClient(ctx, config.Auth)
	if err != nil {
		return err
	}
	options := config.buildOptions(manager, protocol.DevHost)
	recordPath := manager.sessionRecordPath(config.manifest, apps)
	var session, stored protocol.SessionResponse
	if config.devTTLSeconds == nil {
		session = previousSession(ctx, manager, recordPath)
		stored = session
	} else if config.devSession != "" {
		if stored, err = manager.Session(ctx, config.devSession); err != nil && HTTPStatus(err) != http.StatusNotFound {
			return err
		}
	}
	manifest := config.manifest
	manifest.deployed = appsByName(stored.Apps)
	resolved, err := resolveManifest(ctx, options, manifest, apps...)
	if err != nil {
		return err
	}
	dev := &devLoop{
		manager: manager, manifest: resolved, apps: apps, clock: config.clock(), watch: config.watch, started: config.clock().Now(), options: options,
		session: session, updating: sets.New[string](), sent: map[string]string{},
		background: context.WithoutCancel(ctx), recording: map[string]context.CancelCauseFunc{}, accepted: map[string]*preparedTypes{},
	}
	if dev.unlock, err = lockSources(resolved); err != nil {
		return err
	}
	defer func() { dev.unlock() }()
	defer dev.records.Wait()
	for _, app := range dev.session.Apps {
		if app.Source {
			dev.sent[app.Name] = ""
		}
	}
	if dev.session.Name != "" {
		if err := printStartingEndpoints(stdout, config.output, manager, dev.session.Name, resolved.Apps); err != nil {
			return err
		}
	}
	request, err := uploadManifest(ctx, resolved, options)
	if err != nil {
		return err
	}
	request.Session, request.TTLSeconds = config.devSession, config.devTTLSeconds
	if dev.session.Name != "" {
		err = dev.update(ctx, request)
	} else if err = manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &dev.session); err == nil {
		dev.rollout = true
		for _, app := range request.Apps {
			dev.begin(app.Name)
		}
		err = printStartingEndpoints(stdout, config.output, manager, dev.session.Name, resolved.Apps)
	} else if status := HTTPStatus(err); status < http.StatusBadRequest || status >= http.StatusInternalServerError {
		console, _ := protocol.HostOrigin(manager.client.baseURL, protocol.ConsoleHost, "")
		console += "/?environment=" + protocol.ModeDevelopment
		err = fmt.Errorf("session creation outcome is unknown; inspect sessions at %s before retrying: %w", console, err)
	}
	if err != nil {
		return err
	}
	if request.TTLSeconds != nil {
		ready, err := waitSessionReady(ctx, manager, dev.session, config.output)
		if err == nil {
			dev.session = ready
			err = dev.generate(ctx)
		}
		if err != nil {
			if request.Session != "" {
				return err
			}
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Minute)
			defer cancel()
			return errors.Join(err, manager.DeleteSession(cleanup, dev.session.Name, dev.session.UID, true))
		}
		dev.finish()
		if config.jsonOutput {
			pages, err := manager.pages(ctx, dev.session)
			if err != nil {
				return err
			}
			return json.NewEncoder(resultWriter).Encode(struct {
				protocol.SessionResponse
				Pages []protocol.SessionEndpoint `json:"pages"`
			}{dev.session, pages})
		}
		if err := config.output.endpoints(stdout, "Ready", manager, dev.session.Name, resolved.Apps, false); err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "Expires  %s\n", dev.session.ExpiresAt)
		return err
	}
	err = dev.run(ctx, stdout)
	_ = writePrivateFile(recordPath, []byte(dev.session.Name))
	return err
}

func appsByName(apps []protocol.App) map[string]protocol.App {
	byName := make(map[string]protocol.App, len(apps))
	for _, app := range apps {
		if !app.Inherited {
			byName[app.Name] = app
		}
	}
	return byName
}

func (m *Client) sessionRecordPath(manifest manifestSpec, selection []string) string {
	fields := make([]string, 0, 3+2*len(manifest.sources))
	fields = append(fields, m.client.baseURL, manifest.file)
	for _, app := range manifest.sources {
		fields = append(fields, app.Name, app.Path)
	}
	fields = append(fields, strings.Join(selection, "\x00"))
	key := strings.Join(fields, "\x00")
	return filepath.Join(filepath.Dir(m.statePath), digest.FromString(key).Encoded()+".dev-session")
}

func previousSession(ctx context.Context, manager *Client, recordPath string) protocol.SessionResponse {
	var session protocol.SessionResponse
	name, err := readPrivateFile(recordPath)
	if err != nil || manager.Call(ctx, protocol.DevHost, protocol.ToolRenewSession, protocol.SessionRequest{Session: string(name)}, &session) != nil {
		return protocol.SessionResponse{}
	}
	return session
}

func (m *Client) sessionAudience(name string) (string, error) {
	mode := protocol.ModeDevelopment
	if name == protocol.ProductionName {
		mode = protocol.ModeProduction
	}
	return protocol.SessionAudience(m.client.baseURL, mode, name)
}

func ControlPlane(name string) protocol.Host {
	if name == protocol.ProductionName {
		return protocol.AdminHost
	}
	return protocol.DevHost
}

func (m *Client) Session(ctx context.Context, name string) (protocol.SessionResponse, error) {
	return m.awaitSession(ctx, name, "")
}

// awaitSession reads a session once it has moved past revision, the last one the caller saw, which the
// server waits for up to sessionWait. Without a revision it answers at once.
func (m *Client) awaitSession(ctx context.Context, name, revision string) (protocol.SessionResponse, error) {
	var session protocol.SessionResponse
	request := protocol.GetSessionRequest{SessionRequest: protocol.SessionRequest{Session: name}, Revision: revision}
	return session, m.Call(ctx, ControlPlane(name), protocol.ToolGetSession, request, &session)
}

func SessionReady(session protocol.SessionResponse) (bool, error) {
	if lifecyclePending(session) {
		if lifecycleFailed(session) {
			return false, errors.New("session failed: " + strings.TrimPrefix(session.Lifecycle.Hook+": "+session.Lifecycle.Message, ": "))
		}
		return false, nil
	}
	condition := session.Condition(protocol.ConditionReady)
	if condition.Status == protocol.ConditionTrue {
		return true, nil
	}
	if terminalCondition(condition) {
		return false, errors.New("session failed: " + strings.TrimSuffix(condition.Reason+": "+condition.Message, ": "))
	}
	return false, nil
}

func terminalCondition(condition protocol.Condition) bool {
	return condition.Status == protocol.ConditionFalse && slices.Contains([]string{
		protocol.ReasonInvalidIdentity, protocol.ReasonInvalidExpiry, protocol.ReasonInvalidSpec,
		protocol.ReasonLeaseExpired, protocol.ReasonDeleting, protocol.ReasonProgressDeadline,
	}, condition.Reason)
}

func runDeploy(ctx context.Context, selection []string, stdout io.Writer, config commandConfig) error {
	finish := config.output.measure("production", "deploy")
	defer finish()
	config.output.headline(deployingApps, tea.ProgramStateWorking)
	manifest := config.manifest
	manager, err := NewClient(ctx, config.Auth)
	if err != nil {
		return err
	}
	current, err := manager.Session(ctx, protocol.ProductionName)
	if err != nil && HTTPStatus(err) != http.StatusNotFound {
		return err
	}
	manifest.deployed = appsByName(current.Apps)
	options := config.buildOptions(manager, protocol.AdminHost)
	resolved, err := resolveManifest(ctx, options, manifest, selection...)
	if err != nil {
		return err
	}
	revision, err := sourceRevision(ctx, resolved.Apps)
	if err != nil {
		return err
	}
	options.build = &buildSession{manager: manager, output: config.output}
	desired, err := uploadManifest(ctx, resolved, options)
	if err = errors.Join(err, options.build.close(ctx)); err != nil {
		return err
	}
	desired.Revision = revision
	for _, app := range desired.Apps {
		config.output.working(app.Name)
	}
	accepted, err := replaceExecution(ctx, manager, protocol.ProductionName, current, desired)
	if err != nil {
		return err
	}
	ready, err := waitSessionReady(ctx, manager, accepted, config.output)
	if err != nil {
		return err
	}
	for _, app := range desired.Apps {
		config.output.ready(app.Name)
	}
	return config.output.endpoints(stdout, "Ready", manager, ready.Name, resolved.Apps, false)
}

// sourceRevision reads the source apps' checkout from [git status porcelain v2].
//
// [git status porcelain v2]: https://git-scm.com/docs/git-status#_porcelain_format_version_2
func sourceRevision(ctx context.Context, apps []manifestApp) (*protocol.Revision, error) {
	var checkout string
	var paths []string
	for _, app := range apps {
		if app.Path == "" {
			continue
		}
		root := typegen.CheckoutRoot(app.Path)
		if root == "" || checkout != "" && root != checkout {
			return nil, nil
		}
		checkout = root
		paths = append(paths, app.Path)
	}
	if checkout == "" {
		return nil, nil
	}
	var stderr bytes.Buffer
	command := exec.CommandContext(ctx, "git", slices.Concat([]string{"-C", checkout, "status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--"}, paths)...)
	command.Stderr = &stderr
	revision, err := gitStatusRevision(command)
	if err != nil {
		return nil, fmt.Errorf("git status: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	if revision.Commit == "(initial)" {
		return nil, nil
	}
	return &revision, nil
}

func gitStatusRevision(command *exec.Cmd) (protocol.Revision, error) {
	stdout, err := command.StdoutPipe()
	if err != nil {
		return protocol.Revision{}, err
	}
	if err := command.Start(); err != nil {
		return protocol.Revision{}, err
	}
	status := bufio.NewReader(stdout)
	var revision protocol.Revision
	for err == nil {
		var line []byte
		line, err = status.ReadSlice('\n')
		if commit, ok := bytes.CutPrefix(line, []byte("# branch.oid ")); ok {
			revision.Commit = string(bytes.TrimSpace(commit))
		}
		revision.Dirty = revision.Dirty || len(line) != 0 && !bytes.HasPrefix(line, []byte("# "))
		for err == bufio.ErrBufferFull {
			_, err = status.ReadSlice('\n')
		}
	}
	if err == io.EOF {
		err = nil
	} else {
		_ = stdout.Close()
	}
	return revision, cmp.Or(command.Wait(), err)
}

func waitSessionReady(ctx context.Context, manager *Client, accepted protocol.SessionResponse, output *progressOutput) (protocol.SessionResponse, error) {
	finish := output.measure(accepted.Name, "rollout")
	defer finish()
	session := accepted
	for {
		if session.UID != accepted.UID || len(protocol.ChangedApps(session.Apps, accepted.Apps)) != 0 || session.Generation < accepted.Generation {
			return session, errors.New("deployment was superseded")
		}
		reportSessionProgress(session, output, true)
		if err := manager.authorizeOperation(ctx, session); err != nil {
			return session, err
		}
		if ready, err := SessionReady(session); ready || err != nil {
			return session, err
		}
		next, err := manager.awaitSession(ctx, accepted.Name, session.Revision)
		if err != nil {
			return session, err
		}
		session = next
	}
}

const deployingApps = "Deploying apps"

func reportSessionProgress(session protocol.SessionResponse, output *progressOutput, rollout bool) {
	headline, state := watching, tea.ProgramStateIdle
	if lifecycle := ptr.Deref(session.Lifecycle, protocol.LifecycleStatus{}); lifecyclePending(session) && lifecycle.Hook != "" {
		headline, state = strings.TrimSuffix("Running "+lifecycle.Hook+" for "+lifecycle.App, " for "), tea.ProgramStateWorking
	} else if rollout || lifecyclePending(session) {
		headline, state = deployingApps, tea.ProgramStateWorking
	}
	output.headline(headline, state)
}

func printStartingEndpoints(stdout io.Writer, output *progressOutput, manager *Client, name string, apps []manifestApp) error {
	if _, err := fmt.Fprintf(stdout, "Session  %s\n", name); err != nil {
		return err
	}
	return output.endpoints(stdout, "Starting", manager, name, apps, true)
}

// summary lists the endpoints of apps, the ones a command acted on, not the rest of session name. Only a source app can
// export a frontend; a remote, registry or image app has no page the CLI knows of.
func (m *Client) summary(name string, apps []manifestApp) (string, error) {
	audience, err := m.sessionAudience(name)
	if err != nil || len(apps) == 0 {
		return "", err
	}
	output := fmt.Appendf(nil, "  MCP tools (all apps)  %s\n", audience+protocol.MCPPath)
	for _, app := range apps {
		output = fmt.Appendf(output, "\n  %s\n", app.Name)
		if app.Path != "" && !app.resolved.stdio {
			output = fmt.Appendf(output, "    Browser  %s\n", browserURL(audience, app.resolved.App))
		}
		output = fmt.Appendf(output, "    MCP      %s\n", audience+protocol.AppPath(app.Name))
	}
	return string(append(output, '\n')), nil
}

func browserURL(audience string, app protocol.App) string {
	return audience + strings.TrimSuffix(protocol.AppBrowserMount(app), "/") + "/"
}

func (m *Client) pages(ctx context.Context, session protocol.SessionResponse) ([]protocol.SessionEndpoint, error) {
	audience, err := m.sessionAudience(session.Name)
	if err != nil {
		return nil, err
	}
	token, err := m.controlToken(ctx)
	if err != nil {
		return nil, err
	}
	pages := make([]protocol.SessionEndpoint, len(session.Apps))
	var probes sync.WaitGroup
	for i, app := range session.Apps {
		endpoint := protocol.SessionEndpoint{Name: app.Name, URL: browserURL(audience, app)}
		probes.Go(func() {
			if m.client.serves(ctx, endpoint.URL, audience, token) {
				pages[i] = endpoint
			}
		})
	}
	probes.Wait()
	return slices.DeleteFunc(pages, func(p protocol.SessionEndpoint) bool { return p.Name == "" }), nil
}

// StreamLogs follows session logs until ctx ends or the server rejects the request. A dropped stream resumes from
// the last record received, skipping the records the server replays.
func (m *Client) StreamLogs(ctx context.Context, input protocol.SessionLogsRequest, stdout io.Writer) error {
	records := &resumingWriter{out: stdout}
	query := url.Values{"follow": {"true"}}
	for key, value := range map[string]string{
		"app": input.App, "since": input.Since, "traceId": input.TraceID, "text": input.Text,
		"operation": input.Operation, "hook": input.Hook, "event": input.Event, "tool": input.Tool, "status": input.Status,
	} {
		if value != "" {
			query.Set(key, value)
		}
	}
	if input.Attempt != nil {
		query.Set("attempt", strconv.FormatInt(*input.Attempt, 10))
	}
	for delay := time.Second; ; delay = min(2*delay, 30*time.Second) {
		received := records.last
		token, err := m.controlToken(ctx)
		if err == nil {
			logPath := (&url.URL{Path: path.Join(protocol.APIPathSessions, input.Session, "logs"), RawQuery: query.Encode()}).String()
			err = m.client.send(ctx, logPath, apiRequest{Host: ControlPlane(input.Session), Token: token, Stream: records}, nil)
		} else if !errors.Is(err, errRefreshFailed) {
			return err
		}
		if records.err != nil || !resumable(err) {
			return err
		}
		if !records.last.Equal(received) {
			delay = time.Second
			query.Set("since", records.last.Format(time.RFC3339Nano))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		records.partial = records.partial[:0]
	}
}

// resumingWriter writes whole log lines, tracking the timestamp that leads each record. Records not after the last
// one written, with their continuation lines, are replays and are dropped.
type resumingWriter struct {
	out     io.Writer
	last    time.Time
	drop    bool
	partial []byte
	err     error
}

func logTime(at time.Time) string {
	return at.Local().Format(time.TimeOnly)
}

func (w *resumingWriter) Write(p []byte) (int, error) {
	var kept []byte
	for line := range bytes.Lines(p) {
		if line[len(line)-1] != '\n' {
			w.partial = append(w.partial, line...)
			break
		}
		if len(w.partial) > 0 {
			line = append(w.partial, line...)
			w.partial = line[:0]
		}
		token, _, _ := bytes.Cut(bytes.TrimSpace(line), []byte(" "))
		if at, err := time.Parse(time.RFC3339Nano, string(token)); err == nil {
			w.drop = !at.After(w.last)
			if !w.drop {
				w.last = at
				line = bytes.Replace(line, token, []byte(logTime(at)), 1)
			}
		}
		if !w.drop {
			kept = append(kept, line...)
		}
	}
	if len(kept) > 0 {
		if _, w.err = w.out.Write(kept); w.err != nil {
			return 0, w.err
		}
	}
	return len(p), nil
}
