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
	"strings"
	"sync"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	"oras.land/oras-go/v2/registry/remote"

	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
	"github.com/holon-sh/protocol/runtimecontract"
)

func deploySources(ctx context.Context, apps []manifestApp, read map[string]string, deployed []protocol.App, upload *imageUpload) error {
	sources, typed := map[string]*manifestApp{}, map[string]bool{}
	for i := range apps {
		app := &apps[i]
		if app.Path == "" {
			continue
		}
		if consumer, err := pathAppConsumer(*app); err != nil {
			return err
		} else if consumer != nil {
			for _, name := range app.uses() {
				typed[name] = true
			}
		}
		sources[app.Name] = app
	}

	docs, needed := map[string]*typegen.Document{}, maps.Clone(typed)
	var started []protocol.App
	for _, app := range apps {
		if app.Path == "" {
			if app.resolved.document != nil && app.resolved.document.Schema != nil {
				docs[app.Name] = app.resolved.document
			} else if typed[app.Name] {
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
			if slices.ContainsFunc(sources[name].uses(), func(req string) bool { return sources[req] != nil && !built[req] }) {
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
			group.Go(func() error {
				defer upload.output.measure(name, "build and upload")()
				return buildSourceApp(gctx, upload, sources[name], read[name], docs, &mu)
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
	for name, app := range sources {
		archive, _, err := packApp(ctx, *app)
		archive.remove()
		if err != nil {
			return err
		}
		if archive.Digest.String() != read[name] {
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
	return checkExpectations(apps, published)
}

// packApp packs the source of app. The digest logic leaves out what only its page is made from, on which neither its contract
// nor its declaration depends.
func packApp(ctx context.Context, app manifestApp) (archive packedArchive, logic string, err error) {
	dir, err := os.MkdirTemp("", "holon-source-")
	if err != nil {
		return archive, "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	root, err := snapshotApp(app, dir)
	if err != nil {
		return archive, "", err
	}
	steps, err := recipe.Read(os.DirFS(root), app.Entry, recipe.Development)
	if err != nil {
		return archive, "", fmt.Errorf("%w; ship it as an image: app", err)
	}
	files, err := listSource(root, "")
	if err == nil {
		logic, _, err = digestSource(ctx, files, steps.Page)
	}
	if err == nil {
		archive, err = packSourceArchive(ctx, files, nil)
	}
	return archive, logic, err
}

// source uploads the source of app, which Holon reads and builds.
func (u *imageUpload) source(ctx context.Context, app string, archive packedArchive) error {
	elsewhere := u.manager.info.ImageRepositoryPrefix != ""
	if elsewhere && u.production {
		return errors.New("holon deploy builds source apps in the installation's registry, and this installation keeps its images in another; ship it as an image: app")
	}
	defer u.output.measure(app, "source upload")()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	err := u.repository(ctx, app, func(repository *remote.Repository, _ protocol.UploadGrant) error {
		if exists, err := repository.Blobs().Exists(ctx, archive.Descriptor); err == nil && exists {
			return nil
		}
		body, err := archive.open()
		if err != nil {
			return err
		}
		defer func() { _ = body.Close() }()
		return repository.Blobs().Push(ctx, archive.Descriptor, body)
	})
	if err != nil && elsewhere {
		err = fmt.Errorf("%w; an installation without its own registry runs only image: apps", err)
	}
	return err
}

// build has Holon build or read an app, and returns an error that says why if it cannot.
func (m *Client) build(ctx context.Context, spec runtimecontract.BuildSpec) (res runtimecontract.BuildResult, err error) {
	token, err := m.bearerToken(ctx, m.console)
	if err == nil {
		body, _ := json.Marshal(spec)
		err = m.send(ctx, http.MethodPost, m.console+runtimecontract.BuildsPath, token, protocol.MIMEApplicationJSON, bytes.NewReader(body), int64(len(body)), 15*time.Minute, int64(3*typegen.MaxContractBytes+maxHTTPBody), &res)
	}
	if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
		return res, fmt.Errorf("%s\n%s", failure.Message, strings.TrimSpace(failure.Output))
	}
	if err == nil && (res.ExitCode != 0 || res.Error != "") {
		out := strings.TrimSpace(res.Output)
		detail := cmp.Or(res.Error, out, fmt.Sprintf("exit status %d", res.ExitCode))
		if res.Error != "" && out != "" {
			detail = res.Error + "\n" + out
		}
		err = errors.New(detail)
	}
	return res, err
}

// sourceRead is what Holon read from a source, which digest names.
type sourceRead struct {
	served *typegen.Served
	digest string
}

// read has Holon start app from its source, in the pod that builds it, to read what it declares and what methods list. It asks
// only once until the logic of the source changes.
func (u *imageUpload) read(ctx context.Context, app manifestApp, clients []typegen.Source, methods []string) (sourceRead, error) {
	defer u.output.measure(app.Name, "read")()
	archive, logic, err := packApp(ctx, app)
	if err != nil {
		return sourceRead{}, err
	}
	defer archive.remove()
	spec := runtimecontract.BuildSpec{App: app.Name, SourceDigest: logic, Entry: app.Entry, Read: append([]string{}, methods...), Dependencies: map[string]json.RawMessage{}}
	for _, client := range clients {
		spec.Dependencies[client.Alias] = client.Server.(*typegen.Document).Data
	}
	asked, _ := json.Marshal(spec)
	if held, ok := u.reads.Load(string(asked)); ok {
		return held.(sourceRead), nil
	}
	if err := u.source(ctx, app.Name, archive); err != nil {
		return sourceRead{}, err
	}
	spec.SourceDigest = archive.Digest.String()
	res, err := u.manager.build(ctx, spec)
	if err != nil {
		return sourceRead{}, err
	}
	read := sourceRead{&typegen.Served{}, spec.SourceDigest}
	if json.Unmarshal(res.Served, read.served) != nil {
		return sourceRead{}, errMalformedResponse
	}
	u.reads.Store(string(asked), read)
	return read, nil
}

func buildSourceApp(ctx context.Context, upload *imageUpload, app *manifestApp, source string, docs map[string]*typegen.Document, mu *sync.Mutex) error {
	d := app.resolved.descriptor
	spec := runtimecontract.BuildSpec{App: app.Name, SourceDigest: source, Entry: app.Entry, Page: true, Labels: map[string]string{
		"io.modelcontextprotocol.server.name": d.Name, ocispec.AnnotationTitle: cmp.Or(d.Title, d.Name),
		ocispec.AnnotationVersion: d.Version, ocispec.AnnotationDescription: d.Description, ocispec.AnnotationURL: d.WebsiteURL,
	}}
	mu.Lock()
	for _, req := range app.uses() {
		if doc := docs[req]; doc != nil {
			if spec.Dependencies == nil {
				spec.Dependencies = map[string]json.RawMessage{}
			}
			spec.Dependencies[req] = doc.Data
		}
	}
	mu.Unlock()

	buildDone := upload.output.measure(app.Name, "build")
	res, err := upload.manager.build(ctx, spec)
	buildDone()
	if err == nil && res.Image == "" {
		err = errMalformedResponse
	}
	if err != nil {
		return fmt.Errorf("build %s: %w", app.Name, err)
	}
	if len(res.Contract) > 0 {
		doc, err := typegen.ParseDocument(res.Contract)
		if err != nil {
			return fmt.Errorf("%s: invalid build contract: %w", app.Name, err)
		}
		mu.Lock()
		docs[app.Name] = doc
		mu.Unlock()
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
	err = options.manager.Call(ctx, protocol.ToolCreateSession, request, &session)
	created()
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		err = errors.Join(err, deleteSessionWithTimeout(ctx, options.manager, session.Name, session.UID, time.Minute))
	}()
	if session, err = waitSessionReady(ctx, options.manager, session, options.output, request.Apps); err != nil {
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
