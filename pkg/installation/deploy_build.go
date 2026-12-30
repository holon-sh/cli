package installation

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	"oras.land/oras-go/v2/registry/remote"

	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
	"github.com/holon-sh/protocol/runtimecontract"
)

func deploySources(ctx context.Context, apps []manifestApp, projectApps []string, deployed []protocol.App, snapDir string, upload *imageUpload) error {
	sources, typed := map[string]*sourceBuild{}, map[string]bool{}
	for i := range apps {
		app := &apps[i]
		if app.Path == "" {
			continue
		}
		if consumer, err := pathAppConsumer(*app); err != nil {
			return err
		} else if consumer != nil {
			for _, name := range app.resolved.Requires {
				typed[name] = true
			}
		}
		if upload.manager.info.ImageRepositoryPrefix != "" {
			return fmt.Errorf("%s: holon deploy builds source apps in the installation's registry, which this installation turns off; ship it as an image: app", app.Name)
		}
		root, fp, err := snapshotApp(*app, snapDir)
		if err != nil {
			return err
		}
		if _, err := recipe.Read(os.DirFS(root), recipe.Deployment); err != nil {
			return fmt.Errorf("%s: %w; ship it as an image: app", app.Name, err)
		}
		sources[app.Name] = &sourceBuild{app: app, root: root, fingerprint: fp}
	}

	dependents := map[string][]string{}
	for _, app := range deployed {
		if !app.Inherited && !slices.Contains(upload.apps, app.Name) {
			for _, req := range app.Requires {
				dependents[req] = append(dependents[req], app.Name)
			}
		}
	}

	docs, needed := map[string]*typegen.Document{}, maps.Clone(typed)
	var started []protocol.App
	for _, app := range apps {
		if app.Path == "" {
			if app.resolved.document != nil && app.resolved.document.Schema != nil {
				docs[app.Name] = app.resolved.document
			} else if typed[app.Name] || len(dependents[app.Name]) > 0 {
				started = append(started, app.resolved.App)
			}
		}
		for name := range app.resolved.expects {
			needed[name] = true
		}
	}
	inspected, unread, err := inspectExternalDependencies(ctx, upload.buildOptions, started)
	if err != nil {
		return err
	}
	maps.Copy(docs, inspected)
	for _, name := range installedApps(apps) {
		if !needed[name] && slices.ContainsFunc(deployed, func(a protocol.App) bool { return !a.Inherited && a.Name == name }) {
			continue
		}
		doc, err := upload.manager.appDocument(ctx, protocol.ProductionName, name)
		if HTTPStatus(err) == http.StatusNotFound {
			return fmt.Errorf("%s is neither an app in this project nor on the installation; declare it in holon.yaml or add it to the installation", name)
		}
		if err != nil {
			unread = append(unread, fmt.Errorf("%s: %w", name, err))
			continue
		}
		docs[name] = doc
	}
	upload.output.problem("MCP contracts", errors.Join(unread...))

	var mu sync.Mutex
	built := map[string]bool{}
	for remaining := slices.Sorted(maps.Keys(sources)); len(remaining) > 0; {
		var wave, next []string
		for _, name := range remaining {
			if slices.ContainsFunc(sources[name].app.resolved.Requires, func(req string) bool { return sources[req] != nil && !built[req] }) {
				next = append(next, name)
			} else {
				wave = append(wave, name)
			}
		}
		if len(wave) == 0 {
			return fmt.Errorf("dependency cycle among %s", strings.Join(remaining, ", "))
		}
		group, gctx := errgroup.WithContext(ctx)
		for _, name := range wave {
			src := sources[name]
			group.Go(func() error {
				defer upload.output.measure(name, "build and upload")()
				return buildSourceApp(gctx, upload, src, docs, &mu)
			})
		}
		if err := group.Wait(); err != nil {
			return err
		}
		for _, name := range wave {
			built[name] = true
		}
		remaining = next
	}
	for _, src := range sources {
		if fp, err := snapshotSource(*src.app, ""); err != nil {
			return err
		} else if fp != src.fingerprint {
			return errors.New("application source changed during preparation; discarding the superseded update")
		}
	}
	published := make(map[string]*typegen.Metadata, len(docs)+len(sources))
	for name := range sources {
		published[name] = &typegen.Metadata{}
	}
	for name, doc := range docs {
		published[name] = doc.Metadata
	}
	if err := checkExpectations(apps, published); err != nil {
		return err
	}
	return checkDependents(ctx, apps, projectApps, dependents, published, upload.buildOptions)
}

func checkDependents(ctx context.Context, apps []manifestApp, projectApps []string, dependents map[string][]string, published map[string]*typegen.Metadata, options buildOptions) error {
	var unread, broken []error
	for _, app := range apps {
		deps, next := dependents[app.Name], published[app.Name]
		if len(deps) == 0 || next == nil {
			continue
		}
		current, err := options.manager.appDocument(ctx, protocol.ProductionName, app.Name)
		if err != nil {
			unread = append(unread, fmt.Errorf("%s: %w", app.Name, err))
			continue
		}
		changes := typegen.BreakingChanges(current.Metadata, next)
		if len(changes) == 0 {
			continue
		}
		slices.Sort(deps)
		var local, external []string
		for _, dep := range deps {
			if slices.Contains(projectApps, dep) {
				local = append(local, dep)
			} else {
				external = append(external, dep)
			}
		}
		summary := strings.Join(changes, ", ")
		if strings.ContainsFunc(summary, unicode.IsControl) {
			summary = strconv.Quote(summary)
		}
		msg := fmt.Sprintf("%s has breaking contract changes (%s) required by deployed ", app.Name, summary)
		if len(external) > 0 {
			_, _ = fmt.Fprintf(options.output, "warning: %s%s\n", msg, strings.Join(external, ", "))
		}
		if len(local) > 0 {
			broken = append(broken, fmt.Errorf("%s%s; deploy them together by passing %s to holon deploy",
				msg, strings.Join(local, ", "), strings.Join(append([]string{shellArg(cmp.Or(app.arg, app.Name))}, local...), " ")))
		}
	}
	if err := errors.Join(unread...); err != nil {
		options.output.problem("MCP contracts", err)
	}
	return errors.Join(broken...)
}

func shellArg(s string) string {
	switch {
	case strings.ContainsFunc(s, unicode.IsControl):
		return strconv.Quote(s)
	case s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_@%+=:,./-", r)
	}):
		return s
	default:
		return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
	}
}

func buildSourceApp(ctx context.Context, upload *imageUpload, src *sourceBuild, docs map[string]*typegen.Document, mu *sync.Mutex) error {
	app := src.app
	files, err := listSource(src.root, "")
	if err != nil {
		return err
	}
	archive, err := packSourceArchive(ctx, files, false)
	if err != nil {
		return err
	}
	defer archive.remove()

	uploadDone := upload.output.measure(app.Name, "source upload")
	pushCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	err = upload.repository(pushCtx, app.Name, func(repository *remote.Repository, _ protocol.UploadGrant) error {
		if exists, err := repository.Blobs().Exists(pushCtx, archive.Descriptor); err == nil && exists {
			return nil
		}
		body, err := archive.open()
		if err != nil {
			return err
		}
		defer func() { _ = body.Close() }()
		return repository.Blobs().Push(pushCtx, archive.Descriptor, body)
	})
	cancel()
	uploadDone()
	if err != nil {
		return fmt.Errorf("upload the source of %s: %w", app.Name, err)
	}

	spec := runtimecontract.BuildSpec{App: app.Name, SourceDigest: archive.Digest.String(), Page: true}
	if d := app.resolved.descriptor; d != nil {
		spec.Labels = map[string]string{
			"io.modelcontextprotocol.server.name": d.Name, ocispec.AnnotationTitle: cmp.Or(d.Title, d.Name),
			ocispec.AnnotationVersion: d.Version, ocispec.AnnotationDescription: d.Description,
			ocispec.AnnotationURL: d.WebsiteURL, ocispec.AnnotationSource: d.Repository.URL,
		}
	}
	mu.Lock()
	for _, req := range app.resolved.Requires {
		if doc := docs[req]; doc != nil {
			if spec.Dependencies == nil {
				spec.Dependencies = map[string]json.RawMessage{}
			}
			spec.Dependencies[req] = doc.Data
		}
	}
	mu.Unlock()

	buildDone := upload.output.measure(app.Name, "build")
	token, err := upload.manager.bearerToken(ctx, "")
	var res runtimecontract.BuildResult
	if err == nil {
		body, _ := json.Marshal(spec)
		err = upload.manager.send(ctx, upload.host, http.MethodPost, runtimecontract.BuildsPath, token, protocol.MIMEApplicationJSON, bytes.NewReader(body), int64(len(body)), 15*time.Minute, int64(3*typegen.MaxContractBytes+maxHTTPBody), &res)
	}
	buildDone()
	if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
		return fmt.Errorf("build %s: %s\n%s", app.Name, failure.Message, strings.TrimSpace(failure.Output))
	}
	if err != nil {
		return fmt.Errorf("build %s: %w", app.Name, err)
	}
	if res.ExitCode != 0 || res.Error != "" {
		out := strings.TrimSpace(res.Output)
		detail := cmp.Or(res.Error, out, fmt.Sprintf("exit status %d", res.ExitCode))
		if res.Error != "" && out != "" {
			detail = res.Error + "\n" + out
		}
		return fmt.Errorf("build %s: %s", app.Name, detail)
	}
	if res.Image == "" {
		return fmt.Errorf("build %s: %w", app.Name, errMalformedResponse)
	}
	if len(res.Contract) > 0 {
		doc, err := typegen.ParseDocument(res.Contract)
		if err != nil {
			return fmt.Errorf("%s: invalid build contract: %w", app.Name, err)
		}
		if app.resolved.Binding {
			if err := typegen.ValidateBinding(doc.Schema); err != nil {
				return fmt.Errorf("%s: %w", app.Name, err)
			}
		}
		if app.resolved.descriptor == nil && doc.Identity.Name != "" {
			app.resolved.descriptor = &mcpregistry.Descriptor{Name: doc.Identity.Name, Version: doc.Identity.Version}
		}
		mu.Lock()
		docs[app.Name] = doc
		mu.Unlock()
	} else if app.resolved.Binding {
		return fmt.Errorf("%s: %w", app.Name, typegen.ValidateBinding(nil))
	}

	app.resolved.Image, err = upload.push(ctx, *app, func(repository *remote.Repository) (ocispec.Descriptor, error) {
		desc, err := repository.Resolve(ctx, res.Image)
		if err != nil {
			return ocispec.Descriptor{}, fmt.Errorf("read the image the build made: %w", err)
		}
		return desc, nil
	})
	return err
}

func inspectExternalDependencies(ctx context.Context, options buildOptions, dependencies []protocol.App) (_ map[string]*typegen.Document, unread []error, err error) {
	if len(dependencies) == 0 {
		return nil, nil, nil
	}
	request := protocol.AppsRequest{TTLSeconds: new(int64(5 * 60))}
	for _, app := range dependencies {
		app.Requires, app.MayAct, app.Bindings = nil, nil, nil
		request.Apps = append(request.Apps, app)
	}
	var session protocol.SessionResponse
	created := options.output.measure("dependency inspection", "create")
	err = options.manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &session)
	created()
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		err = errors.Join(err, deleteSessionWithTimeout(ctx, options.manager, session.Name, session.UID, time.Minute))
	}()
	if session, err = waitSessionReady(ctx, options.manager, session, options.output); err != nil {
		return nil, nil, err
	}
	docs := make(map[string]*typegen.Document, len(dependencies))
	for _, app := range dependencies {
		doc, readErr := options.manager.appDocument(ctx, session.Name, app.Name)
		if readErr != nil {
			unread = append(unread, fmt.Errorf("%s: %w", app.Name, readErr))
			continue
		}
		docs[app.Name] = doc
	}
	return docs, unread, nil
}
