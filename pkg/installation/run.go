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
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/opencontainers/go-digest"
	"k8s.io/utils/clock"

	"github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
)

const (
	workflowPoll    = time.Second
	renewalInterval = time.Minute
	sessionWait     = 30 * time.Second
	deployingApps   = "Deploying apps"
)

type commandConfig struct {
	RegistryHTTPClient *http.Client
	Auth               ClientConfig
	Clock              clock.WithTickerAndDelayedExecution
	watch              func() (fileWatcher, error)
	verbose            bool
	output             *progressOutput
}

func (c commandConfig) buildOptions(manager *Client, host protocol.Host) buildOptions {
	return buildOptions{manager: manager, host: host, HTTPClient: c.RegistryHTTPClient, Env: c.Auth.Env, output: c.output}
}

func (c commandConfig) clock() clock.WithTickerAndDelayedExecution {
	return cmp.Or[clock.WithTickerAndDelayedExecution](c.Clock, clock.RealClock{})
}

func resolveManifestFile(arg string) (manifestSpec, error) {
	if arg = cmp.Or(arg, cli.ProjectFile(".")); arg == "" {
		return manifestSpec{}, nil
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("resolve config file: %w", err)
	}
	data, err := readRegularFile(abs, "manifest", 0)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("read manifest %s: %w", abs, err)
	}
	return parseManifest(data, abs)
}

func resolveManifest(ctx context.Context, options buildOptions, manifest manifestSpec, deployed []protocol.App, apps ...string) (manifestSpec, error) {
	if _, err := options.manager.controlToken(ctx); err != nil {
		return manifestSpec{}, err
	}
	resolved, err := resolveManifestGraph(ctx, manifest, deployed, apps...)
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

func uploadManifest(ctx context.Context, resolved manifestSpec, deployed []protocol.App, options buildOptions) (protocol.AppsRequest, error) {
	resolved.Apps = slices.Clone(resolved.Apps)
	names := make([]string, len(resolved.Apps))
	for i, app := range resolved.Apps {
		names[i] = app.Name
	}
	upload := &imageUpload{buildOptions: options, apps: names}
	if err := shipApps(ctx, resolved.Apps, upload, options); err != nil {
		return protocol.AppsRequest{}, err
	}
	cleanup, err := snapshotPathApps(resolved.Apps)
	if err != nil {
		return protocol.AppsRequest{}, err
	}
	defer cleanup()
	if options.host == protocol.DevHost {
		_, consumers, _, _, err := pathConsumers(resolved.Apps, nil, options.output)
		if err == nil {
			err = typegen.MapClients(consumers, typegen.Options{Env: options.Env, HTTPClient: options.HTTPClient, Stderr: options.output.logs()})
		}
		if err != nil {
			return protocol.AppsRequest{}, err
		}
		for i := range resolved.Apps {
			if app := &resolved.Apps[i]; app.Path != "" {
				if _, err := sourceAppEntry(*app, app.resolved.types.root); err != nil {
					return protocol.AppsRequest{}, err
				}
				app.resolved.Port, app.resolved.Source = 0, true
			}
		}
	} else {
		if err := prepareManifestTypes(ctx, resolved, deployed, options, nil); err != nil {
			return protocol.AppsRequest{}, err
		}
		if err := forEachApp(ctx, resolved.Apps, func(ctx context.Context, app *manifestApp) error {
			if app.Path == "" {
				return nil
			}
			defer options.output.measure(app.Name, "build and upload")()
			var err error
			app.resolved.Image, err = buildSource(ctx, *app, upload, options)
			return err
		}); err != nil {
			return protocol.AppsRequest{}, err
		}
		if err := currentTypeSources(resolved.Apps); err != nil {
			return protocol.AppsRequest{}, err
		}
	}
	return protocol.AppsRequest{RequestID: strings.ToLower(rand.Text()), Apps: resolved.declarations()}, nil
}

type devOptions struct {
	ttlSeconds *int64
	session    string
	jsonOutput bool
}

func runDev(ctx context.Context, manifest manifestSpec, apps []string, stdout, stderr io.Writer, config commandConfig, devOpts devOptions) error {
	resultWriter := stdout
	if devOpts.jsonOutput {
		stdout = stderr
	}
	config.output.headline(deployingApps, tea.ProgramStateWorking)
	manager, err := NewClient(ctx, config.Auth)
	if err != nil {
		return err
	}
	options := config.buildOptions(manager, protocol.DevHost)
	fields := append(make([]string, 0, 3+2*len(manifest.sources)), manager.baseURL, manifest.file)
	for _, app := range manifest.sources {
		fields = append(fields, app.Name, app.Path)
	}
	recordPath := filepath.Join(filepath.Dir(manager.statePath), digest.FromString(strings.Join(append(fields, strings.Join(apps, "\x00")), "\x00")).Encoded()+".dev-session")
	var session, stored protocol.SessionResponse
	if devOpts.ttlSeconds == nil {
		if name, err := readPrivateFile(recordPath); err == nil {
			_ = manager.Call(ctx, protocol.DevHost, protocol.ToolRenewSession, protocol.SessionRequest{Session: string(name)}, &session)
		}
		stored = session
	} else if devOpts.session != "" {
		if stored, err = manager.Session(ctx, devOpts.session); err != nil && HTTPStatus(err) != http.StatusNotFound {
			return err
		}
	}
	resolved, err := resolveManifest(ctx, options, manifest, stored.Apps, apps...)
	if err != nil {
		return err
	}
	dev := &devLoop{
		manifest: resolved, apps: apps, clock: config.clock(), watch: config.watch, options: options, session: session,
		sent: map[string]string{}, recording: map[string]context.CancelCauseFunc{}, accepted: map[string]*preparedTypes{},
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
		return manager.printEndpoints(stdout, config.output, "Starting", dev.session.Name, resolved.Apps, true)
	}
	if dev.session.Name != "" {
		if err := printStarting(); err != nil {
			return err
		}
	}
	request, err := uploadManifest(ctx, resolved, stored.Apps, options)
	if err != nil {
		return err
	}
	request.Session, request.TTLSeconds = devOpts.session, devOpts.ttlSeconds
	if dev.session.Name != "" {
		err = dev.update(ctx, request)
	} else if err = manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &dev.session); err == nil {
		dev.rollout = true
		for _, app := range request.Apps {
			config.output.status(app.Name, "building", tea.ProgramStateWorking)
		}
		err = printStarting()
	} else if status := HTTPStatus(err); status < 400 || status >= 500 {
		console, _ := protocol.HostOrigin(manager.baseURL, protocol.ConsoleHost, "")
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
		config.output.finishApps(true)
		if devOpts.jsonOutput {
			pages, err := manager.pages(ctx, dev.session)
			if err != nil {
				return err
			}
			return json.NewEncoder(resultWriter).Encode(struct {
				protocol.SessionResponse
				Pages []protocol.SessionEndpoint `json:"pages"`
			}{dev.session, pages})
		}
		if err := manager.printEndpoints(stdout, config.output, "Ready", dev.session.Name, resolved.Apps, false); err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "Expires  %s\n", dev.session.ExpiresAt)
		return err
	}
	err = dev.run(ctx, stdout)
	_ = writeAtomicFile(recordPath, []byte(dev.session.Name), true)
	return err
}

func runDeploy(ctx context.Context, manifest manifestSpec, selection []string, stdout io.Writer, config commandConfig) error {
	defer config.output.measure("production", "deploy")()
	config.output.headline(deployingApps, tea.ProgramStateWorking)
	manager, err := NewClient(ctx, config.Auth)
	if err != nil {
		return err
	}
	current, err := manager.Session(ctx, protocol.ProductionName)
	if err != nil && HTTPStatus(err) != http.StatusNotFound {
		return err
	}
	options := config.buildOptions(manager, protocol.AdminHost)
	resolved, err := resolveManifest(ctx, options, manifest, current.Apps, selection...)
	if err != nil {
		return err
	}
	revision, err := sourceRevision(ctx, resolved.Apps)
	if err != nil {
		return err
	}
	options.build = &buildSession{manager: manager, output: config.output}
	desired, err := uploadManifest(ctx, resolved, current.Apps, options)
	if err = errors.Join(err, options.build.close(ctx)); err != nil {
		return err
	}
	desired.Revision = revision
	for _, app := range desired.Apps {
		config.output.status(app.Name, "", tea.ProgramStateWorking)
	}
	accepted, err := replaceExecution(ctx, manager, protocol.ProductionName, current, desired)
	if err != nil {
		return err
	}
	ready, err := waitSessionReady(ctx, manager, accepted, config.output)
	if err != nil {
		return err
	}
	config.output.finishApps(true)
	return manager.printEndpoints(stdout, config.output, "Ready", ready.Name, resolved.Apps, false)
}

func (m *Client) sessionAudience(name string) (string, error) {
	mode := protocol.ModeDevelopment
	if name == protocol.ProductionName {
		mode = protocol.ModeProduction
	}
	return protocol.SessionAudience(m.baseURL, mode, name)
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

func lifecyclePending(s protocol.SessionResponse) bool {
	return s.Operation != nil && (s.Lifecycle == nil || s.Lifecycle.ID != s.Operation.ID || s.Lifecycle.Phase != protocol.PhaseSucceeded)
}

func lifecycleFailed(s protocol.SessionResponse) bool {
	return s.Operation != nil && s.Lifecycle != nil && s.Lifecycle.Phase == protocol.PhaseFailed && s.Lifecycle.Retry == s.Operation.Retry
}

func SessionReady(session protocol.SessionResponse) (bool, error) {
	if lifecyclePending(session) {
		if lifecycleFailed(session) {
			return false, errors.New("session failed: " + strings.TrimPrefix(session.Lifecycle.Hook+": "+session.Lifecycle.Message, ": "))
		}
		return false, nil
	}
	cond := session.Condition(protocol.ConditionReady)
	if cond.Status == protocol.ConditionTrue {
		return true, nil
	}
	if terminalCondition(cond) {
		return false, errors.New("session failed: " + strings.TrimSuffix(cond.Reason+": "+cond.Message, ": "))
	}
	return false, nil
}

func terminalCondition(c protocol.Condition) bool {
	if c.Status != protocol.ConditionFalse {
		return false
	}
	switch c.Reason {
	case protocol.ReasonInvalidIdentity, protocol.ReasonInvalidExpiry, protocol.ReasonInvalidSpec,
		protocol.ReasonLeaseExpired, protocol.ReasonDeleting, protocol.ReasonProgressDeadline:
		return true
	}
	return false
}

func (m *Client) authorizeOperation(ctx context.Context, s protocol.SessionResponse) error {
	if !lifecyclePending(s) || m.info.OAuth == nil || s.Lifecycle == nil || s.Lifecycle.ID != s.Operation.ID || s.Lifecycle.Hook == "" || s.Lifecycle.Phase == protocol.PhaseFailed {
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
		return poll(ctx, workflowPoll, func(ctx context.Context) (bool, error) {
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

func replaceExecution(ctx context.Context, manager *Client, name string, baseline protocol.SessionResponse, desired protocol.AppsRequest, remove ...string) (protocol.SessionResponse, error) {
	current := baseline
	desired.RequestID = cmp.Or(desired.RequestID, strings.ToLower(rand.Text()))
	named := func(apps []protocol.App) []protocol.App {
		return slices.DeleteFunc(slices.Clone(apps), func(a protocol.App) bool {
			return !slices.Contains(remove, a.Name) && !slices.ContainsFunc(desired.Apps, func(d protocol.App) bool { return d.Name == a.Name })
		})
	}
	for range 3 {
		var accepted protocol.SessionResponse
		err := manager.Call(ctx, ControlPlane(name), protocol.ToolUpdateSession, protocol.UpdateSessionRequest{
			SessionRequest:    protocol.SessionRequest{Session: name},
			WritePrecondition: protocol.WritePrecondition{ExpectedRevision: current.Revision, CreateOnly: current.Revision == ""},
			Desired:           desired, Remove: remove,
		}, &accepted)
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
		latestNamed := named(latest.Apps)
		if len(protocol.ChangedApps(latestNamed, desired.Apps)) == 0 {
			return retryOperation(ctx, manager, latest)
		}
		if !precondition {
			return protocol.SessionResponse{}, errors.New("replacement outcome conflicts with current desired state")
		}
		if baseline.Revision == "" {
			return protocol.SessionResponse{}, errors.New("execution was created concurrently")
		}
		if concurrent := protocol.ChangedApps(named(baseline.Apps), latestNamed); len(concurrent) != 0 {
			return protocol.SessionResponse{}, errors.New("another deploy changed " + strings.Join(concurrent, ", ") + " while this one was in progress")
		}
		current = latest
	}
	return protocol.SessionResponse{}, errors.New("execution kept changing after three write attempts")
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
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", slices.Concat([]string{"-C", checkout, "status", "--porcelain=v2", "--branch", "--untracked-files=normal", "--"}, paths)...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git status: %w: %s", err, bytes.TrimSpace(stderr.Bytes()))
	}
	var rev protocol.Revision
	for line := range bytes.Lines(out) {
		if commit, ok := bytes.CutPrefix(line, []byte("# branch.oid ")); ok {
			rev.Commit = string(bytes.TrimSpace(commit))
		}
		rev.Dirty = rev.Dirty || len(line) != 0 && !bytes.HasPrefix(line, []byte("# "))
	}
	if rev.Commit == "(initial)" {
		return nil, nil
	}
	return &rev, nil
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
		next, err := manager.awaitSession(ctx, accepted.Name, session.Revision)
		if err != nil {
			return session, err
		}
		session = next
	}
}

func reportSessionProgress(session protocol.SessionResponse, output *progressOutput, rollout bool) {
	headline, state := watching, tea.ProgramStateIdle
	if lifecyclePending(session) && session.Lifecycle != nil && session.Lifecycle.Hook != "" {
		headline, state = strings.TrimSuffix("Running "+session.Lifecycle.Hook+" for "+session.Lifecycle.App, " for "), tea.ProgramStateWorking
	} else if rollout || lifecyclePending(session) {
		headline, state = deployingApps, tea.ProgramStateWorking
	}
	output.headline(headline, state)
}

func (m *Client) printEndpoints(stdout io.Writer, output *progressOutput, heading, name string, apps []manifestApp, provisional bool) error {
	audience, err := m.sessionAudience(name)
	if err != nil || len(apps) == 0 {
		return err
	}
	out := fmt.Appendf(nil, "  MCP tools (all apps)  %s\n", audience+protocol.MCPPath)
	for _, app := range apps {
		out = fmt.Appendf(out, "\n  %s\n", app.Name)
		if app.Path != "" && !app.resolved.stdio {
			out = fmt.Appendf(out, "    Browser  %s\n", audience+strings.TrimSuffix(protocol.AppBrowserMount(app.resolved.App), "/")+"/")
		}
		out = fmt.Appendf(out, "    MCP      %s\n", audience+protocol.AppPath(app.Name))
	}
	return output.endpoints(stdout, heading, string(append(out, '\n')), provisional)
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
		ep := protocol.SessionEndpoint{Name: app.Name, URL: audience + strings.TrimSuffix(protocol.AppBrowserMount(app), "/") + "/"}
		probes.Go(func() {
			if m.serves(ctx, ep.URL, audience, token) {
				pages[i] = ep
			}
		})
	}
	probes.Wait()
	return slices.DeleteFunc(pages, func(p protocol.SessionEndpoint) bool { return p.Name == "" }), nil
}

func (m *Client) StreamLogs(ctx context.Context, input protocol.SessionLogsRequest, stdout io.Writer) error {
	records := &resumingWriter{out: stdout}
	query := url.Values{"follow": {"true"}}
	for k, v := range map[string]string{
		"app": input.App, "since": input.Since, "traceId": input.TraceID, "text": input.Text,
		"operation": input.Operation, "hook": input.Hook, "event": input.Event, "tool": input.Tool, "status": input.Status,
	} {
		if v != "" {
			query.Set(k, v)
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
			err = m.send(ctx, ControlPlane(input.Session), logPath, token, nil, "", records, nil)
		} else if !errors.Is(err, errRefreshFailed) {
			return err
		}
		status := HTTPStatus(err)
		if records.err != nil || (status != 0 && status < http.StatusInternalServerError) || errors.Is(err, errMalformedResponse) || errors.Is(err, errResponseTooLarge) {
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
			line = append(w.partial, line...)
			w.partial = line[:0]
		}
		token, _, _ := bytes.Cut(bytes.TrimSpace(line), []byte(" "))
		if at, err := time.Parse(time.RFC3339Nano, string(token)); err == nil {
			w.drop = !at.After(w.last)
			if !w.drop {
				w.last = at
				line = bytes.Replace(line, token, []byte(at.Local().Format(time.TimeOnly)), 1)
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
