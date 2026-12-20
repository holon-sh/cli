package installation

import (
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
	"time"

	tea "charm.land/bubbletea/v2"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/opencontainers/go-digest"
)

const (
	workflowPoll    = time.Second
	renewalInterval = time.Minute
	sessionWait     = 30 * time.Second
	deployingApps   = "Deploying apps"
)

type commandConfig struct {
	manifest           manifestSpec
	apps               []string
	RegistryHTTPClient *http.Client
	Auth               ClientConfig
	Clock              clock.WithTickerAndDelayedExecution
	watch              func() (fileWatcher, error)
	jsonOutput         bool
	output             *progressOutput
}

type devOptions struct {
	session    string
	ttlSeconds *int64
}

func (c commandConfig) buildOptions(manager *Client, host protocol.Host) buildOptions {
	return buildOptions{manager: manager, host: host, HTTPClient: c.RegistryHTTPClient, Env: c.Auth.Env, output: c.output}
}

func (c commandConfig) clock() clock.WithTickerAndDelayedExecution {
	return cmp.Or[clock.WithTickerAndDelayedExecution](c.Clock, clock.RealClock{})
}

func resolveManifestFile(arg string) (manifestSpec, error) {
	if arg = cmp.Or(arg, clientutil.ProjectFile(".")); arg == "" {
		return manifestSpec{}, nil
	}
	absolute, err := filepath.Abs(arg)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("resolve config file: %w", err)
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("read manifest %s: %w", absolute, err)
	}
	if !info.Mode().IsRegular() {
		return manifestSpec{}, fmt.Errorf("read manifest %s: manifest must be a regular file, not a symlink or directory: %s", absolute, absolute)
	}
	data, err := os.ReadFile(absolute)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("read manifest %s: %w", absolute, err)
	}
	return parseManifest(data, absolute)
}

func resolveManifest(ctx context.Context, options buildOptions, manifest manifestSpec, apps ...string) (manifestSpec, error) {
	if _, err := options.manager.bearerToken(ctx, ""); err != nil {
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
		if app := &resolved.Apps[i]; app.resolved.Image != "" {
			if app.resolved.Image, app.resolved.expects, err = imageExpectations(ctx, app.resolved.Image, options); err != nil {
				return manifestSpec{}, err
			}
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
	prepared, cleanup, err := prepareManifestTypes(ctx, shipped, options, "", nil)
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
	names := make([]string, len(manifest.Apps))
	for i, app := range manifest.Apps {
		names[i] = app.Name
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
	return grant, manager.Call(ctx, host, protocol.ToolUploadGrant, protocol.UploadRequest{Apps: names}, &grant)
}

func runDev(ctx context.Context, apps []string, stdout, stderr io.Writer, config commandConfig, devOpts devOptions) error {
	resultWriter := stdout
	if config.jsonOutput {
		stdout = stderr
	}
	config.output.headline(deployingApps, tea.ProgramStateWorking)
	manager, err := NewClient(ctx, config.Auth)
	if err != nil {
		return err
	}
	options, recordPath := config.buildOptions(manager, protocol.DevHost), manager.sessionRecordPath(config.manifest, apps)
	var session, stored protocol.SessionResponse
	if devOpts.ttlSeconds == nil {
		session = previousSession(ctx, manager, recordPath)
		stored = session
	} else if devOpts.session != "" {
		if stored, err = manager.Session(ctx, devOpts.session); err != nil && HTTPStatus(err) != http.StatusNotFound {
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
		manifest: resolved, apps: apps, clock: config.clock(), watch: config.watch, started: config.clock().Now(), options: options,
		session: session, updating: sets.New[string](), sent: map[string]string{},
		recording: map[string]context.CancelCauseFunc{}, accepted: map[string]*preparedTypes{},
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
	printStarting := func() error {
		if _, err := fmt.Fprintf(stdout, "Session  %s\n", dev.session.Name); err != nil {
			return err
		}
		return config.output.endpoints(stdout, "Starting", manager, dev.session.Name, resolved.Apps, true)
	}
	if dev.session.Name != "" {
		if err := printStarting(); err != nil {
			return err
		}
	}
	request, err := uploadManifest(ctx, resolved, options)
	if err != nil {
		return err
	}
	request.Session, request.TTLSeconds = devOpts.session, devOpts.ttlSeconds
	if dev.session.Name != "" {
		err = dev.update(ctx, request)
	} else if err = manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &dev.session); err == nil {
		dev.rollout = true
		for _, app := range request.Apps {
			dev.begin(app.Name)
		}
		err = printStarting()
	} else if status := HTTPStatus(err); status < http.StatusBadRequest || status >= http.StatusInternalServerError {
		console, _ := protocol.HostOrigin(manager.origin, protocol.ConsoleHost, "")
		err = fmt.Errorf("session creation outcome is unknown; inspect sessions at %s/?environment=%s before retrying: %w", console, protocol.ModeDevelopment, err)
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
			return json.NewEncoder(resultWriter).Encode(dev.session)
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
	fields := []string{m.origin, manifest.file}
	for _, app := range manifest.sources {
		fields = append(fields, app.Name, app.Path)
	}
	fields = append(fields, strings.Join(selection, "\x00"))
	return filepath.Join(filepath.Dir(m.statePath), digest.FromString(strings.Join(fields, "\x00")).Encoded()+".dev-session")
}

func previousSession(ctx context.Context, manager *Client, recordPath string) protocol.SessionResponse {
	var session protocol.SessionResponse
	if name, err := readPrivateFile(recordPath); err == nil {
		_ = manager.Call(ctx, protocol.DevHost, protocol.ToolRenewSession, protocol.SessionRequest{Session: string(name)}, &session)
	}
	return session
}

func (m *Client) sessionAudience(name string) (string, error) {
	mode := protocol.ModeDevelopment
	if name == protocol.ProductionName {
		mode = protocol.ModeProduction
	}
	return protocol.SessionAudience(m.origin, mode, name)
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

func (m *Client) awaitSession(ctx context.Context, name, revision string) (protocol.SessionResponse, error) {
	var session protocol.SessionResponse
	return session, m.Call(ctx, ControlPlane(name), protocol.ToolGetSession, protocol.GetSessionRequest{SessionRequest: protocol.SessionRequest{Session: name}, Revision: revision}, &session)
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
	defer config.output.measure("production", "deploy")()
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
		checkout, paths = root, append(paths, app.Path)
	}
	if checkout == "" {
		return nil, nil
	}
	out, err := exec.CommandContext(ctx, "git", slices.Concat([]string{"-C", checkout, "status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--"}, paths)...).Output()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return nil, fmt.Errorf("git status: %w: %s", err, bytes.TrimSpace(exitErr.Stderr))
		}
		return nil, fmt.Errorf("git status: %w", err)
	}
	var revision protocol.Revision
	for line := range bytes.Lines(out) {
		if commit, ok := bytes.CutPrefix(line, []byte("# branch.oid ")); ok {
			revision.Commit = string(bytes.TrimSpace(commit))
		} else if !bytes.HasPrefix(line, []byte("# ")) {
			revision.Dirty = true
		}
	}
	if revision.Commit == "(initial)" {
		return nil, nil
	}
	return &revision, nil
}

func waitSessionReady(ctx context.Context, manager *Client, accepted protocol.SessionResponse, output *progressOutput) (protocol.SessionResponse, error) {
	defer output.measure(accepted.Name, "rollout")()
	for session := accepted; ; {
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
		var err error
		if session, err = manager.awaitSession(ctx, accepted.Name, session.Revision); err != nil {
			return session, err
		}
	}
}

func reportSessionProgress(session protocol.SessionResponse, output *progressOutput, rollout bool) {
	headline, state := watching, tea.ProgramStateIdle
	if lifecycle := ptr.Deref(session.Lifecycle, protocol.LifecycleStatus{}); lifecyclePending(session) && lifecycle.Hook != "" {
		headline, state = strings.TrimSuffix("Running "+lifecycle.Hook+" for "+lifecycle.App, " for "), tea.ProgramStateWorking
	} else if rollout || lifecyclePending(session) {
		headline, state = deployingApps, tea.ProgramStateWorking
	}
	output.headline(headline, state)
}

func (m *Client) summary(name string, apps []manifestApp) (string, error) {
	audience, err := m.sessionAudience(name)
	if err != nil || len(apps) == 0 {
		return "", err
	}
	output := fmt.Appendf(nil, "  MCP tools (all apps)  %s\n", audience+protocol.MCPPath)
	for _, app := range apps {
		output = fmt.Appendf(output, "\n  %s\n", app.Name)
		if app.Path != "" && !app.resolved.isStdio() {
			output = fmt.Appendf(output, "    Browser  %s%s/\n", audience, strings.TrimSuffix(protocol.AppBrowserMount(app.resolved.App), "/"))
		}
		output = fmt.Appendf(output, "    MCP      %s\n", audience+protocol.AppPath(app.Name))
	}
	return string(append(output, '\n')), nil
}

// StreamLogs follows session logs until ctx ends or the server rejects the request. A dropped stream resumes from
// the last record received, skipping the records the server replays.
func (m *Client) StreamLogs(ctx context.Context, input protocol.SessionLogsRequest, stdout io.Writer) error {
	records, query := &resumingWriter{out: stdout}, url.Values{"follow": {"true"}}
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
		token, err := m.bearerToken(ctx, "")
		if err == nil {
			logPath := (&url.URL{Path: path.Join(protocol.APIPathSessions, input.Session, "logs"), RawQuery: query.Encode()}).String()
			err = m.send(ctx, logPath, apiRequest{Host: ControlPlane(input.Session), Token: token, Stream: records}, nil)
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

type resumingWriter struct {
	out     io.Writer
	last    time.Time
	drop    bool
	partial []byte
	err     error
}

func (w *resumingWriter) Write(p []byte) (int, error) {
	var kept []byte
	for line := range bytes.Lines(p) {
		if line[len(line)-1] != '\n' {
			w.partial = append(w.partial, line...)
			break
		}
		if len(w.partial) > 0 {
			line, w.partial = append(w.partial, line...), line[:0]
		}
		token, _, _ := bytes.Cut(bytes.TrimSpace(line), []byte(" "))
		if at, err := time.Parse(time.RFC3339Nano, string(token)); err == nil {
			if w.drop = !at.After(w.last); !w.drop {
				w.last, line = at, bytes.Replace(line, token, []byte(at.Local().Format(time.TimeOnly)), 1)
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

func lifecyclePending(s protocol.SessionResponse) bool {
	lifecycle := ptr.Deref(s.Lifecycle, protocol.LifecycleStatus{})
	return s.Operation != nil && (lifecycle.ID != s.Operation.ID || lifecycle.Phase != protocol.PhaseSucceeded)
}

func lifecycleFailed(s protocol.SessionResponse) bool {
	lifecycle := ptr.Deref(s.Lifecycle, protocol.LifecycleStatus{})
	return s.Operation != nil && lifecycle.Phase == protocol.PhaseFailed && lifecycle.Retry == s.Operation.Retry
}

func (m *Client) authorizeOperation(ctx context.Context, s protocol.SessionResponse) error {
	lifecycle := ptr.Deref(s.Lifecycle, protocol.LifecycleStatus{})
	if !lifecyclePending(s) || m.info.OAuth == nil || lifecycle.ID != s.Operation.ID || lifecycle.Hook == "" || lifecycle.Phase == protocol.PhaseFailed {
		return nil
	}
	key := s.UID + "/" + s.Operation.ID
	if m.hookSent[key].After(time.Now()) {
		return nil
	}
	audience, err := m.sessionAudience(s.Name)
	if err != nil {
		return err
	}
	token, err := m.resourceToken(ctx, audience)
	if err != nil {
		return fmt.Errorf("authorize lifecycle: %w", err)
	}
	err = m.Call(ctx, ControlPlane(s.Name), protocol.ToolAuthorizeLifecycle, protocol.AuthorizeLifecycleRequest{
		SessionRequest: protocol.SessionRequest{Session: s.Name}, Operation: s.Operation.ID, AccessToken: token.AccessToken,
	}, nil)
	if err == nil {
		m.hookSent[key] = time.Now().Add(min(time.Minute, time.Until(token.Expiry.Add(-accessSafety))))
	}
	return err
}

func retryOperation(ctx context.Context, manager *Client, s protocol.SessionResponse) (protocol.SessionResponse, error) {
	if !lifecycleFailed(s) {
		return s, nil
	}
	var result protocol.SessionResponse
	return result, manager.Call(ctx, ControlPlane(s.Name), protocol.ToolRetryLifecycle, protocol.RetryLifecycleRequest{
		SessionRequest: protocol.SessionRequest{Session: s.Name}, Operation: s.Operation.ID, ExpectedRevision: s.Revision,
	}, &result)
}

func replaceExecution(ctx context.Context, manager *Client, name string, baseline protocol.SessionResponse, desired protocol.AppsRequest, remove ...string) (protocol.SessionResponse, error) {
	current := baseline
	desired.RequestID = cmp.Or(desired.RequestID, strings.ToLower(rand.Text()))
	for range 3 {
		input := protocol.UpdateSessionRequest{
			SessionRequest:    protocol.SessionRequest{Session: name},
			WritePrecondition: protocol.WritePrecondition{ExpectedRevision: current.Revision, CreateOnly: current.Revision == ""},
			Desired:           desired, Remove: remove,
		}
		var accepted protocol.SessionResponse
		err := manager.Call(ctx, ControlPlane(name), protocol.ToolUpdateSession, input, &accepted)
		if err == nil {
			return retryOperation(ctx, manager, accepted)
		}
		status := HTTPStatus(err)
		precondition := status == http.StatusPreconditionFailed
		if status != 0 && !precondition && status < 500 {
			return protocol.SessionResponse{}, err
		}
		latest, readErr := manager.Session(ctx, name)
		if readErr != nil {
			return protocol.SessionResponse{}, errors.Join(err, readErr)
		}
		if current.UID != "" && latest.UID != current.UID {
			return protocol.SessionResponse{}, errors.New("execution identity changed")
		}
		names := sets.New(remove...)
		for _, app := range desired.Apps {
			names.Insert(app.Name)
		}
		latestNamed := namedApps(latest.Apps, names)
		if len(protocol.ChangedApps(latestNamed, desired.Apps)) == 0 {
			return retryOperation(ctx, manager, latest)
		}
		if !precondition {
			return protocol.SessionResponse{}, errors.New("replacement outcome conflicts with current desired state")
		}
		if baseline.Revision == "" {
			return protocol.SessionResponse{}, errors.New("execution was created concurrently")
		}
		if concurrent := protocol.ChangedApps(namedApps(baseline.Apps, names), latestNamed); len(concurrent) != 0 {
			return protocol.SessionResponse{}, errors.New("another deploy changed " + strings.Join(concurrent, ", ") + " while this one was in progress")
		}
		current = latest
	}
	return protocol.SessionResponse{}, errors.New("execution kept changing after three write attempts")
}

func namedApps(apps []protocol.App, names sets.Set[string]) []protocol.App {
	selected := make([]protocol.App, 0, min(len(apps), len(names)))
	for _, app := range apps {
		if names.Has(app.Name) {
			selected = append(selected, app)
		}
	}
	return selected
}

func (m *Client) DeleteSession(ctx context.Context, name, uid string, skip bool) error {
	for range 3 {
		current, err := m.Session(ctx, name)
		if HTTPStatus(err) == http.StatusNotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if uid = cmp.Or(uid, current.UID); uid != current.UID {
			return errors.New("execution identity changed; refusing deletion")
		}
		var result protocol.DeleteSessionResult
		err = m.Call(ctx, ControlPlane(name), protocol.ToolDeleteSession, protocol.DeleteSessionRequest{
			SessionRequest: protocol.SessionRequest{Session: name}, ExpectedRevision: current.Revision, SkipHooks: skip,
		}, &result)
		if HTTPStatus(err) == http.StatusPreconditionFailed {
			continue
		}
		if err != nil || result.Deleted {
			return err
		}
		if _, err := retryOperation(ctx, m, current); err != nil {
			return err
		}
		return wait.PollUntilContextCancel(ctx, workflowPoll, true, func(ctx context.Context) (bool, error) {
			s, err := m.Session(ctx, name)
			if HTTPStatus(err) == http.StatusNotFound {
				return true, nil
			}
			if err != nil {
				return false, err
			}
			if s.UID != uid {
				return false, errors.New("execution identity changed")
			}
			if lifecycleFailed(s) {
				return false, errors.New("session failed: " + s.Lifecycle.Message)
			}
			return false, m.authorizeOperation(ctx, s)
		})
	}
	return errors.New("execution kept changing during deletion")
}
