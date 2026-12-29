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
	"maps"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/opencontainers/go-digest"
	"golang.org/x/term"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/pkg/cli"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
)

const (
	workflowPoll    = time.Second
	renewalInterval = time.Minute
	sessionWait     = 30 * time.Second
	logPoll         = time.Second
	logOverlap      = 10 * time.Second
	maxLogPage      = 1000
	maxLogPageBytes = 64 << 10 // in total of the bodies, cut between UTF-8 characters
	deployingApps   = "Deploying apps"
	progressItemsID = "holon/items"
)

var spinnerFrames = [...]string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

type commandConfig struct {
	manifest           manifestSpec
	apps               []string
	RegistryHTTPClient *http.Client
	Auth               ClientConfig
	watch              func() (fileWatcher, error)
	output             *progressOutput
}

type devOptions struct {
	ttl     *int64
	session string
	json    bool
}

func (c commandConfig) buildOptions(manager *Client, host protocol.Host) buildOptions {
	return buildOptions{manager: manager, host: host, HTTPClient: c.RegistryHTTPClient, output: c.output}
}

func canonicalDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func canonicalFile(file string) string {
	return filepath.Join(canonicalDir(filepath.Dir(file)), filepath.Base(file))
}

// resolveManifestFile reads the manifest at file, or else the one that workDir is in, if any.
func resolveManifestFile(file, workDir string) (manifestSpec, error) {
	var spec manifestSpec
	if file == "" {
		startDir := canonicalDir(workDir)
		spec = manifestSpec{startDir: startDir, baseDir: startDir, discovers: true}
		if file = cli.ProjectFile(startDir); file == "" {
			ws := cli.EnclosingProject(startDir)
			if ws.Err != nil {
				return manifestSpec{}, ws.Err
			}
			file, spec.defaultApp, spec.baseDir = ws.File, ws.App, cmp.Or(ws.Dir, startDir)
		}
		if file == "" {
			return spec, nil
		}
	}
	absolute, err := filepath.Abs(file)
	if err != nil {
		return manifestSpec{}, fmt.Errorf("resolve config file: %w", err)
	}
	spec.file = canonicalFile(absolute)
	project, err := manifest.Read(spec.file)
	if err != nil {
		return manifestSpec{}, err
	}
	spec.Origin, spec.Apps = project.Origin, manifestApps(project.Apps)
	spec.baseDir, spec.discovers = filepath.Dir(spec.file), len(project.Apps) == 0
	return spec, nil
}

func runDev(ctx context.Context, stdout, stderr io.Writer, config commandConfig, devOpts devOptions) error {
	resultWriter := stdout
	if devOpts.json {
		stdout = stderr
	}
	manager, err := NewClient(ctx, config.Auth)
	if err != nil {
		return err
	}
	defer manager.Close()
	config.output.status("", deployingApps, ansi.ProgramStateWorking)
	options := config.buildOptions(manager, protocol.DevHost)
	var session, stored protocol.SessionResponse
	if devOpts.ttl == nil {
		record := manager.sessionRecordPath(config.manifest, config.apps)
		if name, err := clientutil.ReadRegularFile(record, "", maxStateBytes); err == nil &&
			manager.Call(ctx, protocol.DevHost, protocol.ToolRenewSession, protocol.SessionRequest{Session: string(name)}, &session) == nil {
			stored = session
		} else {
			session = protocol.SessionResponse{}
		}
	} else if devOpts.session != "" {
		if stored, err = manager.Session(ctx, devOpts.session); err != nil && HTTPStatus(err) != http.StatusNotFound {
			return err
		}
	}
	resolved, err := resolveManifest(ctx, options, config.manifest, stored.Apps, config.apps...)
	if err != nil {
		return err
	}
	dev := &devLoop{
		buildOptions: options, originFlag: config.Auth.Origin, apps: config.apps, watch: config.watch, manifest: resolved, started: time.Now(),
		session: session, attached: devOpts.ttl == nil, sent: map[string]heldSource{},
		dirty: map[string]bool{}, failed: map[string]bool{}, contracts: map[string]heldContract{},
	}
	if dev.unlock, err = lockSources(resolved); err != nil {
		return err
	}
	defer func() { dev.unlock() }()
	for _, app := range dev.session.Apps {
		if app.Source {
			dev.sent[app.Name] = heldSource{}
		}
	}
	printSession := func(name string) error {
		return config.output.endpoints(stdout, "Session  "+name, manager, name, resolved.Apps)
	}
	if dev.session.Name != "" {
		if err := printSession(dev.session.Name); err != nil {
			return err
		}
	}
	request, err := uploadManifest(ctx, resolved, stored.Apps, options)
	if err != nil {
		return err
	}
	request.Session, request.TTLSeconds = devOpts.session, devOpts.ttl
	if dev.session.Name != "" {
		err = dev.update(ctx, request)
	} else if err = manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &dev.session); err == nil {
		dev.markBuilding(request.Apps)
		err = printSession(dev.session.Name)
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
			err = dev.start(ctx)
		}
		if err != nil {
			if request.Session != "" {
				return err
			}
			return errors.Join(err, deleteSessionWithTimeout(ctx, manager, dev.session.Name, dev.session.UID, 30*time.Minute))
		}
		config.output.finishApps(true)
		if devOpts.json {
			pages, err := manager.pages(ctx, dev.session)
			if err != nil {
				return err
			}
			return json.NewEncoder(resultWriter).Encode(struct {
				protocol.SessionResponse
				Pages []protocol.SessionEndpoint `json:"pages"`
			}{dev.session, pages})
		}
		if err := config.output.endpoints(stdout, "Ready", manager, dev.session.Name, resolved.Apps); err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "Expires  %s\n", dev.session.ExpiresAt)
		return err
	}
	err = dev.run(ctx, stdout)
	dev.recordSession()
	return err
}

func deleteSessionWithTimeout(ctx context.Context, manager *Client, name, uid string, timeout time.Duration) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	return manager.DeleteSession(cleanup, name, uid, true)
}

func (m *Client) sessionRecordPath(manifest manifestSpec, selection []string) string {
	fields := []string{m.baseURL, cmp.Or(manifest.file, manifest.baseDir)}
	for _, app := range manifest.sources {
		appPath := app.Path
		if appPath != "" {
			appPath = canonicalDir(appPath)
		}
		fields = append(fields, app.Name, appPath, app.remote)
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
	session, err := m.awaitSession(ctx, name, "")
	return session.SessionResponse, err
}

func (m *Client) awaitSession(ctx context.Context, name, revision string) (sessionAnswer, error) {
	var session sessionAnswer
	request := protocol.GetSessionRequest{Session: name, Revision: revision}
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

func runDeploy(ctx context.Context, stdout io.Writer, config commandConfig) error {
	defer config.output.measure("production", "deploy")()
	manager, err := NewClient(ctx, config.Auth)
	if err != nil {
		return err
	}
	defer manager.Close()
	config.output.status("", deployingApps, ansi.ProgramStateWorking)
	current, err := manager.Session(ctx, protocol.ProductionName)
	if err != nil && HTTPStatus(err) != http.StatusNotFound {
		return err
	}
	options := config.buildOptions(manager, protocol.AdminHost)
	resolved, err := resolveManifest(ctx, options, config.manifest, current.Apps, config.apps...)
	var revision *protocol.Revision
	if err == nil {
		revision, err = sourceRevision(ctx, resolved.Apps)
	}
	if err != nil {
		return err
	}
	desired, err := uploadManifest(ctx, resolved, current.Apps, options)
	if err != nil {
		return err
	}
	desired.Revision = revision
	deployed := make([]string, len(desired.Apps))
	for i, app := range desired.Apps {
		deployed[i] = app.Name
		config.output.building(app.Name, "deploying")
	}
	accepted, err := replaceExecution(ctx, manager, protocol.ProductionName, current, desired)
	if err != nil {
		return err
	}
	ready, err := waitUpdateReady(ctx, manager, accepted, config.output, deployed...)
	if err != nil {
		return err
	}
	config.output.finishApps(true)
	return config.output.endpoints(stdout, "Ready", manager, ready.Name, resolved.Apps)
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
		}
		revision.Dirty = revision.Dirty || len(line) != 0 && !bytes.HasPrefix(line, []byte("# "))
	}
	if revision.Commit == "(initial)" {
		return nil, nil
	}
	return &revision, nil
}

func ownApps(apps []protocol.App) []protocol.App {
	return slices.DeleteFunc(slices.Clone(apps), func(a protocol.App) bool { return a.Inherited })
}

func scopedApps(names []string, apps []protocol.App) []protocol.App {
	return slices.DeleteFunc(ownApps(apps), func(a protocol.App) bool { return !slices.Contains(names, a.Name) })
}

// waitSessionReady fails if another deploy replaces the named apps, or any of the session's own apps when none are named.
func waitSessionReady(ctx context.Context, manager *Client, accepted protocol.SessionResponse, output *progressOutput, apps ...string) (protocol.SessionResponse, error) {
	defer output.measure(accepted.Name, "rollout")()
	session, compute := accepted, sessionCompute{}
	scope := ownApps
	if len(apps) != 0 {
		scope = func(all []protocol.App) []protocol.App { return scopedApps(apps, all) }
	}
	expected := scope(accepted.Apps)
	for {
		replaced := len(protocol.ChangedApps(scope(session.Apps), expected)) != 0
		if accepted.Operation != nil && session.Operation != nil {
			replaced = session.Operation.ID != accepted.Operation.ID
		}
		if session.UID != accepted.UID || session.Generation < accepted.Generation || replaced {
			return session, errors.New("deployment was superseded")
		}
		reportSessionProgress(session, output, true)
		if err := manager.authorizeOperation(ctx, session); err != nil {
			return session, err
		}
		output.notices(compute)
		if ready, err := SessionReady(session); ready || err != nil {
			return session, err
		}
		next, err := manager.awaitSession(ctx, accepted.Name, session.Revision)
		if err != nil {
			return session, err
		}
		session, compute = next.SessionResponse, next.Compute
	}
}

func waitUpdateReady(ctx context.Context, manager *Client, accepted protocol.SessionResponse, output *progressOutput, apps ...string) (protocol.SessionResponse, error) {
	session, err := waitSessionReady(ctx, manager, accepted, output, apps...)
	output.settled = true
	return session, submittedError(session, err)
}

func reportSessionProgress(session protocol.SessionResponse, output *progressOutput, rollout bool) {
	headline, state := watching, ansi.ProgramStateIdle
	if lifecyclePending(session) && lifecycleCurrent(session) && session.Lifecycle.Hook != "" {
		headline, state = strings.TrimSuffix("Running "+session.Lifecycle.Hook+" for "+session.Lifecycle.App, " for "), ansi.ProgramStateWorking
	} else if rollout || lifecyclePending(session) {
		headline, state = deployingApps, ansi.ProgramStateWorking
	}
	output.status("", headline, state)
}

func browserURL(audience string, app protocol.App) string {
	return audience + strings.TrimSuffix(protocol.AppBrowserMount(app), "/") + "/"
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
		if app.Binding {
			continue
		}
		endpoint := protocol.SessionEndpoint{Name: app.Name, URL: browserURL(audience, app)}
		probes.Go(func() {
			pCtx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
			defer cancel()
			if req, err := http.NewRequestWithContext(pCtx, http.MethodHead, endpoint.URL, nil); err == nil {
				if resp, err := m.httpClient.Do(clientutil.Bearer(req, audience, token)); err == nil {
					resp.Body.Close()
					if resp.StatusCode < http.StatusBadRequest {
						pages[i] = endpoint
					}
				}
			}
		})
	}
	probes.Wait()
	return slices.DeleteFunc(pages, func(p protocol.SessionEndpoint) bool { return p.Name == "" }), nil
}

type logsRequest struct {
	protocol.SessionLogsRequest
	Before string `json:"before,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

func (m *Client) StreamLogs(ctx context.Context, input protocol.SessionLogsRequest, stdout io.Writer) error {
	return m.logs(ctx, logsRequest{SessionLogsRequest: input, Limit: maxLogPage}, true, stdout, io.Discard)
}

// logs prints the newest logs, up to the request's limit, and to follow also every later one.
func (m *Client) logs(ctx context.Context, request logsRequest, follow bool, stdout, stderr io.Writer) error {
	limit := request.Limit
	var newest time.Time
	start, _ := time.Parse(time.RFC3339, request.Since)
	if age, err := time.ParseDuration(cmp.Or(request.Since, "15m")); err == nil {
		start = time.Now().Add(-age)
	}
	if !start.IsZero() {
		request.Since = start.Format(time.RFC3339Nano)
	}
	printed := map[string]time.Time{}
	unread := func(token string) (records []protocol.LogRecord, omitted time.Time, err error) {
		for request := request; ; {
			request.Limit = min(limit-len(records), maxLogPage-1) + 1
			var logs protocol.SessionLogs
			if err := m.callTool(ctx, token, ControlPlane(request.Session), protocol.ToolGetLogs, request, &logs); err != nil {
				return nil, omitted, err
			}
			page, size := logs.Records, 0
			for _, r := range page {
				size += len(r.Body)
			}
			if extra := len(page) + len(records) - limit; extra > 0 {
				omitted, err := time.Parse(time.RFC3339Nano, page[extra-1].Time)
				return append(page[extra:], records...), omitted, err
			}
			full := len(page) == request.Limit || size > maxLogPageBytes-utf8.UTFMax
			if full {
				// A full page can lack logs of its oldest time, or the start of one, so the next page reads that time again.
				before, _ := time.Parse(time.RFC3339Nano, page[0].Time)
				if i := slices.IndexFunc(page, func(r protocol.LogRecord) bool { return r.Time != page[0].Time }); i > 0 {
					page, before = page[i:], before.Add(time.Nanosecond)
				}
				request.Before = before.Format(time.RFC3339Nano)
			}
			records = append(page, records...)
			if !full || slices.ContainsFunc(page, func(r protocol.LogRecord) bool { _, seen := printed[logKey(r)]; return seen }) {
				return records, omitted, nil
			}
		}
	}
	for delay := logPoll; ; {
		var records []protocol.LogRecord
		var omitted time.Time
		token, err := m.bearerToken(ctx, "")
		if err == nil {
			records, omitted, err = unread(token)
		} else if !errors.Is(err, errRefreshFailed) {
			return err
		}
		if status := HTTPStatus(err); err != nil && !follow || status != 0 && status < http.StatusInternalServerError || errors.Is(err, errMalformedResponse) || errors.Is(err, clientutil.ErrContentTooLarge) {
			return err
		}
		delay = min(2*delay, 30*time.Second)
		if err == nil {
			at, err := writeLogs(stdout, records, printed)
			if !omitted.IsZero() {
				start = omitted.Add(time.Nanosecond)
				before := start.Format(time.RFC3339Nano)
				_, _ = fmt.Fprintf(stderr, "Showing the newest %d logs; older logs exist before %s. Pass --since %s --before %s or increase --limit.\n",
					len(records), before, request.Since, before)
			}
			if err != nil || !follow {
				return err
			}
			limit = math.MaxInt
			if delay = logPoll; at.After(newest) {
				newest = at
				since := newest.Add(-logOverlap)
				if since.Before(start) {
					since = start
				}
				request.Since = since.Format(time.RFC3339Nano)
				maps.DeleteFunc(printed, func(_ string, at time.Time) bool { return at.Before(since) })
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func logLine(r protocol.LogRecord) string {
	line := r.Time + " " + r.Severity + " " + r.App + " " + r.Body
	if r.TraceID != "" {
		line += " trace_id=" + r.TraceID
	}
	return line + "\n"
}

func logKey(r protocol.LogRecord) string { return logLine(r) + fmt.Sprint(r.Attributes) }

func writeLogs(out io.Writer, records []protocol.LogRecord, printed map[string]time.Time) (time.Time, error) {
	var newest time.Time
	var lines strings.Builder
	for _, r := range records {
		key := logKey(r)
		if _, repeated := printed[key]; repeated {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, r.Time)
		if err == nil {
			r.Time = at.Local().Format(time.TimeOnly)
		}
		if at.After(newest) {
			newest = at
		}
		printed[key] = at
		lines.WriteString(logLine(r))
	}
	if lines.Len() == 0 {
		return newest, nil
	}
	_, err := io.WriteString(out, lines.String())
	return newest, err
}

type interruptedError string

func (e interruptedError) Error() string { return string(e) }

func submittedError(session protocol.SessionResponse, err error) error {
	switch {
	case !errors.Is(err, context.Canceled):
		return err
	case lifecyclePending(session):
		return interruptedError("deployment was submitted, but waiting was canceled while lifecycle hooks are pending")
	}
	return interruptedError("deployment was submitted and continues rolling out")
}

func replaceExecution(ctx context.Context, manager *Client, name string,
	baseline protocol.SessionResponse, desired protocol.AppsRequest, remove ...string,
) (protocol.SessionResponse, error) {
	current := baseline
	desired.RequestID = cmp.Or(desired.RequestID, strings.ToLower(rand.Text()))
	named, used := slices.Clone(remove), slices.Clone(remove)
	for _, app := range desired.Apps {
		named, used = append(named, app.Name), append(append(used, app.Name), app.Requires...)
	}
	update, abandon := context.WithCancel(context.WithoutCancel(ctx))
	defer abandon()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(5*time.Second, abandon) })()
	for range 3 {
		if err := ctx.Err(); err != nil {
			return protocol.SessionResponse{}, err
		}
		input := protocol.UpdateSessionRequest{
			Session: name, ExpectedRevision: current.Revision, CreateOnly: current.Revision == "", Desired: desired, Remove: remove,
		}
		var accepted protocol.SessionResponse
		err := manager.Call(update, ControlPlane(name), protocol.ToolUpdateSession, input, &accepted)
		if err == nil {
			result, err := retryOperation(ctx, manager, accepted)
			return result, submittedError(accepted, err)
		}
		status := HTTPStatus(err)
		conflict, unknown := status == http.StatusConflict, status == 0 || status >= 500
		if !conflict && !unknown && status != http.StatusPreconditionFailed {
			return protocol.SessionResponse{}, err
		}
		answer, readErr := manager.awaitSession(ctx, name, "")
		for readErr == nil && conflict && cmp.Or(current.UID, answer.UID) == answer.UID && lifecyclePending(answer.SessionResponse) && !lifecycleFailed(answer.SessionResponse) {
			seen, denied := answer, manager.authorizeOperation(ctx, answer.SessionResponse)
			answer, readErr = manager.awaitSession(ctx, name, seen.Revision)
			if denied != nil && seen.Lifecycle.Phase == "WaitingForAuthorization" && answer.Revision == seen.Revision {
				readErr = denied
			}
		}
		latest := answer.SessionResponse
		live := len(protocol.ChangedApps(scopedApps(named, latest.Apps), desired.Apps)) == 0
		concurrent := protocol.ChangedApps(scopedApps(used, baseline.Apps), scopedApps(used, latest.Apps))
		requiredChanged := slices.ContainsFunc(concurrent, func(app string) bool { return !slices.Contains(named, app) })
		switch {
		case readErr != nil && unknown && ctx.Err() != nil:
			return protocol.SessionResponse{}, interruptedError("update outcome is unknown; check the installation before retrying")
		case readErr != nil:
			return protocol.SessionResponse{}, errors.Join(err, readErr)
		case current.UID != "" && latest.UID != current.UID:
			return protocol.SessionResponse{}, errors.New("execution identity changed")
		case conflict && (lifecycleFailed(latest) || latest.Revision == current.Revision):
			return protocol.SessionResponse{}, err
		case live && (unknown || !requiredChanged):
			result, err := retryOperation(ctx, manager, latest)
			return result, submittedError(latest, err)
		case unknown:
			return protocol.SessionResponse{}, errors.New("replacement outcome conflicts with current desired state")
		case baseline.Revision == "":
			return protocol.SessionResponse{}, errors.New("execution was created concurrently")
		case len(concurrent) != 0:
			return protocol.SessionResponse{}, errors.New("another deploy changed " + strings.Join(concurrent, ", ") + " while this one was in progress")
		}
		current = latest
	}
	return protocol.SessionResponse{}, errors.New("execution kept changing after three write attempts")
}

func lifecycleCurrent(s protocol.SessionResponse) bool {
	return s.Operation != nil && s.Lifecycle != nil && s.Lifecycle.ID == s.Operation.ID
}

func lifecyclePending(s protocol.SessionResponse) bool {
	return s.Operation != nil && (!lifecycleCurrent(s) || s.Lifecycle.Phase != protocol.PhaseSucceeded)
}

func lifecycleFailed(s protocol.SessionResponse) bool {
	return lifecycleCurrent(s) && s.Lifecycle.Phase == protocol.PhaseFailed && s.Lifecycle.Retry == s.Operation.Retry
}

func (m *Client) authorizeOperation(ctx context.Context, s protocol.SessionResponse) error {
	if !lifecyclePending(s) || m.info.OAuth == nil || !lifecycleCurrent(s) || s.Lifecycle.Hook == "" || s.Lifecycle.Phase == protocol.PhaseFailed {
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
		Session: s.Name, Operation: s.Operation.ID, AccessToken: token.AccessToken,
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
		Session: s.Name, Operation: s.Operation.ID, ExpectedRevision: s.Revision,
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
			Session: name, ExpectedRevision: current.Revision, SkipHooks: skip,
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

const progressHeartbeat = 15 * time.Second

// progressRow is the latest that a command says of an app, or of itself under the name "".
type progressRow struct {
	message string
	state   ansi.ProgramState
	started time.Time // of an app, when its work began; of the command, when its message did
}

func (r progressRow) working() bool { return r.state == ansi.ProgramStateWorking }

func (r progressRow) text() string {
	if elapsed := time.Since(r.started).Truncate(time.Second); r.working() && elapsed >= time.Second {
		return fmt.Sprintf("%s (%s)", r.message, elapsed)
	}
	return r.message
}

// progressOutput shows what a command does. On a terminal its rows stay below all that is printed, and elsewhere each
// change of a row is a line.
type progressOutput struct {
	mu           sync.Mutex
	stderr       io.Writer
	tty          *os.File
	verbose      bool
	json         bool
	settled      bool
	frame, lines int
	rows         map[string]progressRow
	said         map[string]string
	stop         chan struct{}
	spinner      sync.WaitGroup
}

func newProgressOutput(stdout, stderr io.Writer, verbose, json bool) (*progressOutput, io.Writer) {
	o := &progressOutput{stderr: stderr, verbose: verbose, json: json, rows: map[string]progressRow{}, said: map[string]string{}, stop: make(chan struct{})}
	if json {
		return o, stdout
	}
	_, outTerm := terminalFile(stdout)
	errFile, errTerm := terminalFile(stderr)
	ticker := time.NewTicker(progressHeartbeat)
	o.stderr = heartbeatWriter{stderr, ticker}
	var out io.Writer = heartbeatWriter{stdout, ticker}
	if outTerm && errTerm {
		o.tty, out = errFile, o
		ticker.Reset(time.Second / 12)
		_, _ = io.WriteString(o.tty, ansi.HideCursor+ansi.ClearProgramStatusID("holon"))
	}
	o.spinner.Go(func() {
		defer ticker.Stop()
		for {
			select {
			case <-o.stop:
				return
			case <-ticker.C:
				o.tick()
			}
		}
	})
	return o, out
}

// heartbeatWriter puts off the next heartbeat whenever something is written.
type heartbeatWriter struct {
	io.Writer
	ticker *time.Ticker
}

func (w heartbeatWriter) Write(data []byte) (int, error) {
	w.ticker.Reset(progressHeartbeat)
	return w.Writer.Write(data)
}

func (o *progressOutput) tick() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.tty != nil {
		if slices.ContainsFunc(slices.Collect(maps.Values(o.rows)), progressRow.working) {
			o.frame = (o.frame + 1) % len(spinnerFrames)
			o.render("", "")
		}
		return
	}
	for _, name := range slices.Sorted(maps.Keys(o.rows)) {
		if row := o.rows[name]; row.working() {
			_, _ = io.WriteString(o.stderr, progressLine(name, row.text()))
			if name == "" {
				return
			}
		}
	}
}

func terminalFile(stream any) (*os.File, bool) {
	file, ok := stream.(*os.File)
	return file, ok && term.IsTerminal(int(file.Fd()))
}

func progressStatusID(title string) string {
	if title == "" {
		return "holon"
	}
	return progressItemsID + "/" + digest.FromString(title).Encoded()[:16]
}

func setProgramStatus(title, message string, state ansi.ProgramState) string {
	return ansi.SetProgramStatus(ansi.ProgramStatus{App: "holon", ID: progressStatusID(title), Title: title, Message: message, State: state})
}

func progressLine(name, message string) string {
	return strings.TrimPrefix(name+": "+message, ": ") + "\n"
}

// render draws the rows again, below what scrollback adds above them. The cursor stays on the last of them, because a line
// below it would push the first out of a terminal that they fill.
func (o *progressOutput) render(scrollback, osc string) {
	if scrollback != "" && !strings.HasSuffix(scrollback, "\n") {
		scrollback += "\n"
	}
	glyphs := map[ansi.ProgramState]string{ansi.ProgramStateWorking: spinnerFrames[o.frame], ansi.ProgramStateDone: "✓", ansi.ProgramStateError: "✗"}
	var apps, command string
	for _, name := range slices.Sorted(maps.Keys(o.rows)) {
		row := o.rows[name]
		line := cmp.Or(glyphs[row.state], " ") + " " + progressLine(name, row.text())
		if name != "" {
			apps += "  " + line
		} else if row.message != "" {
			command = line
		}
	}
	view, up := strings.TrimSuffix(apps+command, "\n"), ""
	if o.lines > 0 {
		up = ansi.CursorUp(o.lines)
	}
	_, _ = io.WriteString(o.tty, ansi.SetModeSynchronizedOutput+"\r"+up+ansi.EraseScreenBelow+scrollback+view+osc+ansi.ResetModeSynchronizedOutput)
	width, _, err := term.GetSize(int(o.tty.Fd()))
	if err != nil || width <= 0 {
		width = 80
	}
	o.lines = strings.Count(view, "\n")
	for line := range strings.Lines(view) {
		o.lines += max(0, ansi.StringWidth(line)-1) / width
	}
}

func (o *progressOutput) Write(data []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.tty == nil {
		return o.stderr.Write(data)
	}
	o.render(string(data), "")
	return len(data), nil
}

// appChange is what became of an app. With --json, each is a line of JSON on stderr.
type appChange struct {
	App     string   `json:"app"`
	State   string   `json:"state"` // building, ready or failed
	Seconds *float64 `json:"seconds,omitempty"`
	Reason  string   `json:"reason,omitempty"`
	Output  string   `json:"output,omitempty"`
}

// set changes a row. What detail says of the change is printed below it.
func (o *progressOutput) set(name, message string, state ansi.ProgramState, detail string, change *appChange) {
	o.mu.Lock()
	defer o.mu.Unlock()
	last, shown := o.rows[name]
	row := progressRow{message, state, last.started}
	if row.working() && (!last.working() || name == "" && row.message != last.message) {
		row.started = time.Now()
	}
	if shown && row == last && detail == "" {
		return
	}
	o.rows[name] = row
	if detail != "" || o.tty == nil {
		detail = progressLine(name, message) + detail
	}
	switch {
	case o.tty != nil:
		o.render(detail, setProgramStatus(name, message, state))
	case o.json && change != nil:
		_ = json.NewEncoder(o.stderr).Encode(change)
	default:
		_, _ = io.WriteString(o.stderr, detail)
	}
}

func (o *progressOutput) status(name, message string, state ansi.ProgramState) {
	o.set(name, message, state, "", nil)
}

func (o *progressOutput) building(app, message string) {
	o.set(app, message, ansi.ProgramStateWorking, "", &appChange{App: app, State: "building"})
}

func (o *progressOutput) failed(app, reason, output string) {
	lines := slices.DeleteFunc(strings.Split(output, "\n"), func(l string) bool { return strings.TrimSpace(l) == "" })
	if !o.verbose {
		lines = lines[max(0, len(lines)-10):]
	}
	var detail strings.Builder
	for _, line := range lines {
		detail.WriteString("  " + line + "\n")
	}
	o.set(app, strings.TrimSuffix("failed: "+reason, ": "), ansi.ProgramStateError, detail.String(),
		&appChange{App: app, State: "failed", Reason: reason, Output: strings.Join(lines, "\n")})
}

func (o *progressOutput) finishApps(ok bool) {
	o.mu.Lock()
	rows := maps.Clone(o.rows)
	o.mu.Unlock()
	for _, app := range slices.Sorted(maps.Keys(rows)) {
		switch {
		case app == "" || !rows[app].working():
		case ok:
			seconds := time.Since(rows[app].started).Seconds()
			o.set(app, fmt.Sprintf("ready in %.1f s", seconds), ansi.ProgramStateDone, "", &appChange{App: app, State: "ready", Seconds: &seconds})
		default:
			o.failed(app, "", "")
		}
	}
}

// problem shows err in a row of its own until it is over.
func (o *progressOutput) problem(name string, err error) {
	if err != nil {
		o.status(name, err.Error(), ansi.ProgramStateError)
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if _, shown := o.rows[name]; !shown {
		return
	}
	delete(o.rows, name)
	if o.tty != nil {
		o.render("", ansi.ClearProgramStatusID(progressStatusID(name)))
	} else {
		_, _ = io.WriteString(o.stderr, progressLine(name, "ok"))
	}
}

// fresh reports whether text is not the last that was said of a subject, and takes it as said.
func (o *progressOutput) fresh(subject, text string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	last := o.said[subject]
	o.said[subject] = text
	return text != last
}

func (o *progressOutput) findings(app string, findings []typegen.Finding) {
	var text strings.Builder
	for _, f := range findings {
		text.WriteString(progressLine(app, f.Message))
	}
	if o.fresh("findings of "+app, text.String()) {
		_, _ = io.WriteString(o, text.String())
	}
}

// notices prints each notice once, and again when what it tells of happens again.
func (o *progressOutput) notices(compute sessionCompute) {
	for _, app := range compute.Apps {
		for _, n := range app.Notices {
			if o.fresh("notice "+app.App+" "+n.Phase+" "+n.Reason, n.LastAt+" "+n.text()) {
				_, _ = io.WriteString(o, n.text()+"\n")
			}
		}
	}
}

// endpoints prints heading, and under it where the apps are, unless that has not changed since it was last printed.
func (o *progressOutput) endpoints(stdout io.Writer, heading string, manager *Client, name string, apps []manifestApp) error {
	audience, err := manager.sessionAudience(name)
	if err != nil {
		return err
	}
	block := fmt.Appendf(nil, "  MCP tools (all apps)  %s\n", audience+protocol.MCPPath)
	for _, app := range apps {
		block = fmt.Appendf(block, "\n  %s\n", app.Name)
		if app.resolved.Binding {
			block = fmt.Appendf(block, "    Binding\n")
			continue
		}
		if app.Path != "" && !app.resolved.stdio {
			block = fmt.Appendf(block, "    Browser  %s\n", browserURL(audience, app.resolved.App))
		}
		block = fmt.Appendf(block, "    MCP      %s\n", audience+protocol.AppPath(app.Name))
	}
	text := heading + "\n"
	if o.fresh("endpoints", string(block)) {
		text = "\n" + text + string(block) + "\n"
	}
	_, err = io.WriteString(stdout, text)
	return err
}

func (o *progressOutput) finish(ctx context.Context, err error, message string) {
	close(o.stop)
	o.spinner.Wait()
	if o.tty == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.settled {
		err = errors.Join(err, ctx.Err())
	}
	last := progressRow{message: message, state: ansi.ProgramStateDone}
	if interrupted, ok := errors.AsType[interruptedError](err); ok {
		last = progressRow{state: ansi.ProgramStateIdle}
		message = interrupted.Error()
	} else if errors.Is(err, context.Canceled) {
		last = progressRow{message: "Canceled", state: ansi.ProgramStateIdle}
	} else if err != nil {
		// The command prints the error itself.
		last = progressRow{state: ansi.ProgramStateError}
		message, _, _ = strings.Cut(err.Error(), "\n")
	}
	maps.DeleteFunc(o.rows, func(_ string, row progressRow) bool { return row.working() })
	o.rows[""] = last
	end := ""
	if len(o.rows) > 1 || last.message != "" {
		end = "\n"
	}
	o.render("", end+ansi.ClearProgramStatusID(progressItemsID)+setProgramStatus("", cmp.Or(last.message, message), last.state)+ansi.ShowCursor)
}

func (o *progressOutput) logs() io.Writer {
	if !o.verbose {
		return io.Discard
	}
	return o
}

func (o *progressOutput) measure(name, phase string) func() {
	if !o.verbose {
		return func() {}
	}
	started := time.Now()
	return func() {
		_, _ = fmt.Fprintf(o, "Timing %s %s: %s\n", name, phase, time.Since(started).Round(time.Millisecond))
	}
}
