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

	"charm.land/bubbles/v2/spinner"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"

	"github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
)

const (
	workflowPoll    = time.Second
	renewalInterval = time.Minute
	sessionWait     = 30 * time.Second
	deployingApps   = "Deploying apps"
	progressItemsID = "holon/items"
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
		if arg = cli.ProjectFile("."); arg == "" {
			return manifestSpec{}, nil
		}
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
	upload := &imageUpload{buildOptions: options, manifest: resolved}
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
		for _, app := range prepared.Apps {
			if p := app.resolved.types; p != nil {
				fingerprint, err := snapshotSource(app, "")
				if err != nil {
					return protocol.AppsRequest{}, err
				}
				if fingerprint != p.fingerprint {
					return protocol.AppsRequest{}, errors.New("application source changed during preparation; discarding the superseded update")
				}
			}
		}
	}
	return protocol.AppsRequest{RequestID: strings.ToLower(rand.Text()), Apps: built.declarations()}, nil
}

func imageDestination(ctx context.Context, manager *Client, host protocol.Host, manifest manifestSpec) (protocol.UploadGrant, error) {
	if prefix := manager.info.ImageRepositoryPrefix; prefix != "" {
		registry, repository, _ := strings.Cut(prefix, "/")
		repositories := make(map[string]string, len(manifest.Apps))
		for _, app := range manifest.Apps {
			repositories[app.Name] = repository + "/" + app.Name
		}
		return protocol.UploadGrant{Registry: registry, Repositories: repositories}, nil
	}
	names := make([]string, 0, len(manifest.Apps))
	for _, app := range manifest.Apps {
		names = append(names, app.Name)
	}
	var grant protocol.UploadGrant
	err := manager.Call(ctx, host, protocol.ToolUploadGrant, protocol.UploadRequest{Apps: names}, &grant)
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
		if name, err := readPrivateFile(recordPath); err == nil &&
			manager.Call(ctx, protocol.DevHost, protocol.ToolRenewSession, protocol.SessionRequest{Session: string(name)}, &session) == nil {
			stored = session
		} else {
			session = protocol.SessionResponse{}
		}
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
	printStarting := func(name string) error {
		if _, err := fmt.Fprintf(stdout, "Session  %s\n", name); err != nil {
			return err
		}
		return config.output.endpoints(stdout, "Starting", manager, name, resolved.Apps, true)
	}
	if dev.session.Name != "" {
		if err := printStarting(dev.session.Name); err != nil {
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
		err = printStarting(dev.session.Name)
	} else if status := HTTPStatus(err); status < http.StatusBadRequest || status >= http.StatusInternalServerError {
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
	fields := []string{m.baseURL, manifest.file}
	for _, app := range manifest.sources {
		fields = append(fields, app.Name, app.Path)
	}
	fields = append(fields, strings.Join(selection, "\x00"))
	return filepath.Join(filepath.Dir(m.statePath), digest.FromString(strings.Join(fields, "\x00")).Encoded()+".dev-session")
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
	request := protocol.GetSessionRequest{SessionRequest: protocol.SessionRequest{Session: name}, Revision: revision}
	err := m.Call(ctx, ControlPlane(name), protocol.ToolGetSession, request, &session)
	return session, err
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
	var revision *protocol.Revision
	if err == nil {
		revision, err = sourceRevision(ctx, resolved.Apps)
	}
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
		config.output.status(app.Name, "", tea.ProgramStateWorking)
	}
	accepted, err := replaceExecution(ctx, manager, protocol.ProductionName, current, desired)
	var ready protocol.SessionResponse
	if err == nil {
		ready, err = waitSessionReady(ctx, manager, accepted, config.output)
	}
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
	if err == nil {
		err = command.Start()
	}
	if err != nil {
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
	defer output.measure(accepted.Name, "rollout")()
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

func reportSessionProgress(session protocol.SessionResponse, output *progressOutput, rollout bool) {
	headline, state := watching, tea.ProgramStateIdle
	if lifecycle := ptr.Deref(session.Lifecycle, protocol.LifecycleStatus{}); lifecyclePending(session) && lifecycle.Hook != "" {
		headline, state = strings.TrimSuffix("Running "+lifecycle.Hook+" for "+lifecycle.App, " for "), tea.ProgramStateWorking
	} else if rollout || lifecyclePending(session) {
		headline, state = deployingApps, tea.ProgramStateWorking
	}
	output.headline(headline, state)
}

func browserURL(audience string, app protocol.App) string {
	return audience + strings.TrimSuffix(protocol.AppBrowserMount(app), "/") + "/"
}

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

func (m *Client) pages(ctx context.Context, session protocol.SessionResponse) ([]protocol.SessionEndpoint, error) {
	audience, err := m.sessionAudience(session.Name)
	var token string
	if err == nil {
		token, err = m.bearerToken(ctx, "")
	}
	if err != nil {
		return nil, err
	}
	pages := make([]protocol.SessionEndpoint, len(session.Apps))
	var probes sync.WaitGroup
	for i, app := range session.Apps {
		endpoint := protocol.SessionEndpoint{Name: app.Name, URL: browserURL(audience, app)}
		probes.Go(func() {
			if m.serves(ctx, endpoint.URL, audience, token) {
				pages[i] = endpoint
			}
		})
	}
	probes.Wait()
	return slices.DeleteFunc(pages, func(p protocol.SessionEndpoint) bool { return p.Name == "" }), nil
}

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
		token, err := m.bearerToken(ctx, "")
		if err == nil {
			logPath := (&url.URL{Path: path.Join(protocol.APIPathSessions, input.Session, "logs"), RawQuery: query.Encode()}).String()
			err = m.send(ctx, logPath, apiRequest{Host: ControlPlane(input.Session), Token: token, Stream: records}, nil)
		} else if !errors.Is(err, errRefreshFailed) {
			return err
		}
		status := HTTPStatus(err)
		if records.err != nil || status != 0 && status < http.StatusInternalServerError || errors.Is(err, errMalformedResponse) || errors.Is(err, errResponseTooLarge) {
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

func logTime(at time.Time) string { return at.Local().Format(time.TimeOnly) }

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

func replaceExecution(ctx context.Context, manager *Client, name string,
	baseline protocol.SessionResponse, desired protocol.AppsRequest, remove ...string,
) (protocol.SessionResponse, error) {
	current := baseline
	desired.RequestID = cmp.Or(desired.RequestID, strings.ToLower(rand.Text()))
	for range 3 {
		token, err := manager.bearerToken(ctx, "")
		if err != nil {
			return protocol.SessionResponse{}, err
		}
		input := protocol.UpdateSessionRequest{
			SessionRequest:    protocol.SessionRequest{Session: name},
			WritePrecondition: protocol.WritePrecondition{ExpectedRevision: current.Revision, CreateOnly: current.Revision == ""},
			Desired:           desired, Remove: remove,
		}
		var accepted protocol.SessionResponse
		if err = manager.callWithToken(ctx, ControlPlane(name), token, protocol.ToolUpdateSession, input, &accepted); err == nil {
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
		filter := func(apps []protocol.App) []protocol.App {
			return slices.DeleteFunc(slices.Clone(apps), func(a protocol.App) bool { return !names.Has(a.Name) })
		}
		latestNamed := filter(latest.Apps)
		if len(protocol.ChangedApps(latestNamed, desired.Apps)) == 0 {
			return retryOperation(ctx, manager, latest)
		}
		if !precondition {
			return protocol.SessionResponse{}, errors.New("replacement outcome conflicts with current desired state")
		}
		if baseline.Revision == "" {
			return protocol.SessionResponse{}, errors.New("execution was created concurrently")
		}
		if concurrent := protocol.ChangedApps(filter(baseline.Apps), latestNamed); len(concurrent) != 0 {
			return protocol.SessionResponse{}, errors.New("another deploy changed " + strings.Join(concurrent, ", ") + " while this one was in progress")
		}
		current = latest
	}
	return protocol.SessionResponse{}, errors.New("execution kept changing after three write attempts")
}

func lifecyclePending(s protocol.SessionResponse) bool {
	lc := ptr.Deref(s.Lifecycle, protocol.LifecycleStatus{})
	return s.Operation != nil && (lc.ID != s.Operation.ID || lc.Phase != protocol.PhaseSucceeded)
}

func lifecycleFailed(s protocol.SessionResponse) bool {
	lc := ptr.Deref(s.Lifecycle, protocol.LifecycleStatus{})
	return s.Operation != nil && lc.Phase == protocol.PhaseFailed && lc.Retry == s.Operation.Retry
}

func (m *Client) authorizeOperation(ctx context.Context, s protocol.SessionResponse) error {
	lc := ptr.Deref(s.Lifecycle, protocol.LifecycleStatus{})
	if !lifecyclePending(s) || m.info.OAuth == nil || lc.ID != s.Operation.ID || lc.Hook == "" || lc.Phase == protocol.PhaseFailed {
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
	err := manager.Call(ctx, ControlPlane(s.Name), protocol.ToolRetryLifecycle, protocol.RetryLifecycleRequest{
		SessionRequest: protocol.SessionRequest{Session: s.Name}, Operation: s.Operation.ID, ExpectedRevision: s.Revision,
	}, &result)
	return result, err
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
		uid = cmp.Or(uid, current.UID)
		if uid != current.UID {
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

type progressOutput struct {
	mu               sync.Mutex
	program          *tea.Program
	writer           io.Writer
	verbose          bool
	clock            clock.PassiveClock
	renderer         errgroup.Group
	statuses         map[string]tea.ProgramStatus
	started          map[string]time.Time
	found            map[string]string
	preview, printed string
}

func newProgressOutput(stdout, stderr io.Writer, verbose bool, clk clock.PassiveClock) (*progressOutput, io.Writer, io.Writer) {
	output := &progressOutput{
		writer: &buildLog{writer: stderr}, verbose: verbose, clock: clk,
		statuses: map[string]tea.ProgramStatus{}, started: map[string]time.Time{}, found: map[string]string{},
	}
	_, outTerm := terminalFile(stdout)
	_, errTerm := terminalFile(stderr)
	if !outTerm || !errTerm {
		return output, stdout, output.writer
	}
	output.program = tea.NewProgram(&progressModel{spinner: spinner.New(spinner.WithSpinner(spinner.MiniDot))},
		tea.WithOutput(stderr), tea.WithInput(nil), tea.WithoutSignalHandler())
	output.writer = output
	output.renderer.Go(func() error { _, err := output.program.Run(); return err })
	output.program.Send(tea.RawMsg{Msg: ansi.ClearProgramStatusID(progressStatusID(""))})
	return output, output, output
}

func terminalFile(stream any) (*os.File, bool) {
	file, ok := stream.(*os.File)
	return file, ok && term.IsTerminal(int(file.Fd()))
}

func (o *progressOutput) Write(data []byte) (int, error) {
	o.program.Send(tea.Printf("%s", strings.TrimSuffix(string(data), "\n"))())
	return len(data), nil
}

func (o *progressOutput) headline(message string, state tea.ProgramState) {
	o.status("", message, state)
}

func (o *progressOutput) failed(app, reason, output string) {
	lines := slices.DeleteFunc(strings.Split(output, "\n"), func(l string) bool { return strings.TrimSpace(l) == "" })
	if !o.verbose {
		lines = lines[max(0, len(lines)-10):]
	}
	message := strings.TrimSuffix("failed: "+reason, ": ")
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(lines) == 0 {
		o.show(app, message, tea.ProgramStateError)
		return
	}
	status := newProgressStatus(app, message, tea.ProgramStateError)
	o.statuses[app] = status
	if o.program != nil {
		o.publish(status, ansi.SetProgramStatus(status), app, message)
	}
	_, _ = fmt.Fprintln(o.writer, strings.TrimSpace(app+" "+message)+"\n  "+strings.Join(lines, "\n  "))
}

func (o *progressOutput) showUnlessError(app string, state tea.ProgramState, message func() string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.statuses[app].State != tea.ProgramStateError {
		o.show(app, message(), state)
	}
}

func (o *progressOutput) ready(app string) {
	o.showUnlessError(app, tea.ProgramStateDone, func() string { return fmt.Sprintf("ready in %.1f s", o.clock.Since(o.started[app]).Seconds()) })
}

func (o *progressOutput) unrecorded(app string, cause error) {
	o.showUnlessError(app, tea.ProgramStateError, func() string { return fmt.Sprintf("serves this save, but a restart loses it: %v", cause) })
}

func (o *progressOutput) status(name, message string, state tea.ProgramState) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.show(name, message, state)
}

func (o *progressOutput) show(name, message string, state tea.ProgramState) {
	if prev, shown := o.statuses[name]; shown && prev.Message == message && prev.State == state {
		return
	} else if state == tea.ProgramStateWorking && prev.State != tea.ProgramStateWorking {
		o.started[name] = o.clock.Now()
	}
	status := newProgressStatus(name, message, state)
	o.statuses[name] = status
	o.publish(status, ansi.SetProgramStatus(status), name, message)
}

func (o *progressOutput) problem(name string, err error) {
	if o == nil {
		return
	}
	if err != nil {
		o.status(name, err.Error(), tea.ProgramStateError)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, shown := o.statuses[name]; shown {
		delete(o.statuses, name)
		o.publish(progressRemove(name), ansi.ClearProgramStatusID(progressStatusID(name)), name, "ok")
	}
}

func (o *progressOutput) findings(app string, findings []typegen.Finding) {
	if o == nil {
		return
	}
	var text strings.Builder
	for _, f := range findings {
		fmt.Fprintf(&text, "%s: %s\n", app, f.Message)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.found[app] != text.String() {
		o.found[app] = text.String()
		_, _ = io.WriteString(o.writer, text.String())
	}
}

func (o *progressOutput) publish(change tea.Msg, report, name, message string) {
	if o.program == nil {
		if message != "" {
			_, _ = fmt.Fprintln(o.writer, strings.TrimSpace(name+" "+message))
		}
		return
	}
	o.program.Send(change)
	o.program.Send(tea.RawMsg{Msg: report})
}

func progressStatusID(title string) string {
	if title == "" {
		return "holon"
	}
	return progressItemsID + "/" + digest.FromBytes([]byte(title)).Encoded()[:16]
}

func newProgressStatus(title, message string, state tea.ProgramState) tea.ProgramStatus {
	return tea.ProgramStatus{App: "holon", ID: progressStatusID(title), Title: title, Message: message, State: state}
}

type (
	progressPreview  string
	progressRemove   string
	progressFinished tea.ProgramStatus
)

func (o *progressOutput) endpoints(stdout io.Writer, heading string, manager *Client, name string, apps []manifestApp, provisional bool) error {
	block, err := manager.summary(name, apps)
	if err != nil || block == "" {
		return err
	}
	text := "\n" + heading + "\n" + block
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.program != nil {
		if !provisional {
			_, _ = o.Write([]byte(text))
			text = ""
		}
		o.preview = text
		o.program.Send(progressPreview(text))
		return nil
	}
	if block == o.printed {
		text = heading + "\n"
	}
	o.printed = block
	_, err = io.WriteString(stdout, text)
	return err
}

func (o *progressOutput) finish(err error, message string) error {
	if o.program != nil {
		state := tea.ProgramStateDone
		if err != nil {
			state, message = tea.ProgramStateError, err.Error()
			if errors.Is(err, context.Canceled) {
				state, message = tea.ProgramStateIdle, "Canceled"
			}
		}
		status := newProgressStatus("", message, state)
		o.mu.Lock()
		if o.preview != "" {
			_, _ = o.Write([]byte(o.preview))
			o.program.Send(progressPreview(""))
		}
		o.program.Send(tea.RawMsg{Msg: ansi.ClearProgramStatusID(progressItemsID)})
		o.publish(progressFinished(status), ansi.SetProgramStatus(status), "", message)
		o.program.Quit()
		o.mu.Unlock()
	}
	return o.renderer.Wait()
}

func (o *progressOutput) logs() io.Writer {
	if o == nil || !o.verbose {
		return io.Discard
	}
	return o.writer
}

func (o *progressOutput) measure(name, phase string) func() {
	if o == nil || !o.verbose {
		return func() {}
	}
	started := o.clock.Now()
	return func() {
		_, _ = fmt.Fprintf(o.writer, "Timing %s %s: %s\n", name, phase, o.clock.Since(started).Round(time.Millisecond))
	}
}

type progressModel struct {
	preview string
	items   []tea.ProgramStatus
	status  tea.ProgramStatus
	spinner spinner.Model
}

func (m *progressModel) Init() tea.Cmd { return nil }

func (m *progressModel) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	find := func(title string) (int, bool) {
		return slices.BinarySearchFunc(m.items, title, func(r tea.ProgramStatus, t string) int { return strings.Compare(r.Title, t) })
	}
	switch change := message.(type) {
	case progressPreview:
		m.preview = string(change)
		return m, nil
	case tea.ProgramStatus:
		if change.Title == "" {
			m.status = change
		} else if i, ok := find(change.Title); ok {
			m.items[i] = change
		} else {
			m.items = slices.Insert(m.items, i, change)
		}
	case progressRemove:
		if i, ok := find(string(change)); ok {
			m.items = slices.Delete(m.items, i, i+1)
		}
	case progressFinished:
		m.status = tea.ProgramStatus(change)
		for i := range m.items {
			if m.items[i].State == tea.ProgramStateWorking {
				m.items[i].State, m.items[i].Message = tea.ProgramStateIdle, "not updated"
			}
		}
		return m, nil
	default:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(message)
		if cmd != nil && m.status.State != tea.ProgramStateWorking &&
			!slices.ContainsFunc(m.items, func(s tea.ProgramStatus) bool { return s.State == tea.ProgramStateWorking }) {
			cmd = nil
		}
		return m, cmd
	}
	return m, m.spinner.Tick
}

func (m *progressModel) indicator(state tea.ProgramState) string {
	if state == tea.ProgramStateWorking {
		return m.spinner.View()
	}
	return cmp.Or(map[tea.ProgramState]string{tea.ProgramStateDone: "✓", tea.ProgramStateError: "✗"}[state], " ")
}

func (m *progressModel) View() tea.View {
	var b strings.Builder
	b.WriteString(m.preview)
	for _, item := range m.items {
		_, _ = fmt.Fprintf(&b, "  %s %s  %s\n", m.indicator(item.State), item.Title, item.Message)
	}
	if m.status.Message != "" {
		_, _ = fmt.Fprintf(&b, "%s %s", m.indicator(m.status.State), m.status.Message)
	}
	return tea.NewView(b.String())
}

type buildLog struct {
	mu     sync.Mutex
	writer io.Writer
}

func (l *buildLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.writer.Write(data)
}
