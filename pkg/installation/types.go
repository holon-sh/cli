package installation

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry/remote"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
)

// preparedTypes is one path app's share of a typegen preparation: the snapshot its image is built
// from, its contract, and the generated clients typegen writes into the snapshot or the app.
type preparedTypes struct {
	prepared    *typegen.Prepared
	root        string
	fingerprint string
	metadata    *typegen.Metadata
	unserved    bool
}

func snapshotSource(app manifestApp, destination string) (string, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	if clientutil.PathInside(filepath.Join(configDir, "holon", "tls"), app.Path) {
		return "", fmt.Errorf("build context for %s must not contain Holon's certificate authority directory", app.Name)
	}
	return typegen.SnapshotSource(app.Name, app.Path, destination)
}

func sourceAppEntry(app manifestApp, root string) (string, error) {
	if _, err := hookartifact.Discover(os.DirFS(root)); err != nil {
		return "", err
	}
	entry, err := typegen.SourceEntry(root)
	if err != nil {
		return "", err
	}
	var pkg typegen.PackageJSON
	if slices.Contains([]string{".ts", ".js"}, filepath.Ext(entry)) {
		if pkg, _, err = typegen.ReadPackageJSON(root); err != nil {
			return "", err
		}
	}
	if app.resolved.isStdio() || pkg.Launches() || !slices.Contains([]string{".py", ".ts", ".js"}, filepath.Ext(entry)) {
		return "", fmt.Errorf("%s: holon dev and holon deploy run an app from a server.py, server.ts or server.js entry; ship it as an image: app", app.Name)
	}
	return entry, nil
}

func lockSources(manifest manifestSpec) (func(), error) {
	var consumers []typegen.Consumer
	for _, app := range manifest.Apps {
		if app.Path != "" {
			consumers = append(consumers, typegen.Consumer{Name: app.Name, Dir: app.Path})
		}
	}
	return typegen.AcquireLocks(consumers)
}

func prepareManifestTypes(
	ctx context.Context, manifest manifestSpec, options buildOptions, session string, served map[string]*typegen.Served,
) (_ manifestSpec, _ func(), err error) {
	defer options.output.measure("apps", "prepare contracts")()
	manifest.Apps = slices.Clone(manifest.Apps)
	byApp, typed := map[string]typegen.Server{}, map[string]bool{}
	var consumers []typegen.Consumer
	typeOptions := typegen.Options{Env: options.Env, HTTPClient: options.HTTPClient, Stderr: options.output.logs()}
	prepareOptions := typeOptions
	if options.build != nil {
		prepareOptions.Run = options.build.extract
	}
	var pathApps []*manifestApp
	for i := range manifest.Apps {
		app := &manifest.Apps[i]
		if app.Path == "" {
			continue
		}
		answer, ok := served[app.Name]
		if ok {
			findings, err := answer.Check(app.resolved.Access.Tools)
			if err != nil {
				return manifestSpec{}, nil, fmt.Errorf("%s: %w", app.Name, err)
			}
			options.output.findings(app.Name, findings)
		}
		p := &preparedTypes{unserved: served != nil && !ok}
		app.resolved.types = p
		consumer, err := typegen.AppConsumer(app.Name, app.Path)
		if err == nil && consumer != nil && !slices.Contains([]string{"", app.Path}, consumer.Server.Dir) {
			err = fmt.Errorf("holon dev and holon deploy run the server entry at an app's root, and this app keeps its MCP server in %s; ship it as an image: app", consumer.Server.Dir)
		}
		if err != nil {
			return manifestSpec{}, nil, fmt.Errorf("%s: %w", app.Name, err)
		}
		pathApps, byApp[app.Name] = append(pathApps, app), typegen.Path{Dir: app.Path, Served: answer}
		if consumer != nil {
			if p.unserved {
				consumer.Server, consumer.ServerUnread = typegen.Path{}, consumer.Server.Dir != ""
			} else if consumer.Server.Dir == app.Path {
				consumer.Server.Served = answer
			}
			for _, name := range app.resolved.Requires {
				typed[name] = true
			}
			consumers = append(consumers, *consumer)
		}
	}
	if options.host == protocol.DevHost {
		if err := typegen.MapClients(consumers, typeOptions); err != nil {
			return manifestSpec{}, nil, err
		}
	}
	remove := func() {}
	if served == nil {
		var parent string
		if parent, err = os.MkdirTemp("", "holon-types-"); err != nil {
			return manifestSpec{}, nil, err
		}
		remove = func() { _ = os.RemoveAll(parent) }
		defer func() {
			if err != nil {
				remove()
			}
		}()
		for _, app := range pathApps {
			if clientutil.PathInside(parent, app.Path) {
				return manifestSpec{}, nil, fmt.Errorf("%s: build metadata must be outside application source", app.Name)
			}
			p := app.resolved.types
			p.root = filepath.Join(parent, "sources", app.Name)
			if p.fingerprint, err = snapshotSource(*app, p.root); err != nil {
				return manifestSpec{}, nil, err
			}
		}
		if options.host == protocol.DevHost {
			return manifest, remove, nil
		}
	}
	var started []protocol.App
	needed := maps.Clone(typed)
	for _, app := range manifest.Apps {
		if app.Path == "" && typed[app.Name] {
			started = append(started, app.resolved.App)
		}
		for name := range app.resolved.expects {
			needed[name] = true
		}
	}
	running := session
	if options.build != nil {
		if err := options.build.start(ctx, pathApps, started); err != nil {
			return manifestSpec{}, nil, err
		}
		running = options.build.session.Name
	}
	unread := map[string]error{}
	readDocument := func(session, name string) error {
		document, err := options.manager.appDocument(ctx, session, name)
		if err != nil {
			unread[name] = err
			return err
		}
		byApp[name] = document
		return nil
	}
	for _, app := range started {
		_ = readDocument(running, app.Name)
	}
	for _, name := range manifest.installed() {
		if _, deployed := manifest.deployed[name]; !needed[name] && deployed {
			continue
		}
		if HTTPStatus(readDocument(cmp.Or(session, protocol.ProductionName), name)) == http.StatusNotFound {
			return manifestSpec{}, nil, fmt.Errorf("%s is neither an app in this project nor on the installation; declare it in holon.yaml or add it to the installation", name)
		}
	}
	var reported []error
	for _, name := range slices.Sorted(maps.Keys(unread)) {
		reported = append(reported, fmt.Errorf("%s: %w", name, unread[name]))
	}
	options.output.problem("MCP contracts", errors.Join(reported...))
	lookup := manifest.appLookup()
	for i := range consumers {
		for _, name := range lookup[consumers[i].Name].resolved.Requires {
			if server, ok := byApp[name]; ok {
				consumers[i].Sources = append(consumers[i].Sources, typegen.Source{Alias: name, Server: server})
			}
		}
	}
	prepared, err := typegen.Prepare(ctx, consumers, prepareOptions)
	if err != nil {
		return manifestSpec{}, nil, err
	}
	metadata, servers := prepared.Metadata(), prepared.Servers()
	for name, server := range byApp {
		if document, ok := server.(*typegen.Document); ok {
			metadata[name] = document.Metadata
		}
	}
	for _, app := range pathApps {
		p := app.resolved.types
		p.prepared, p.metadata = prepared, metadata[app.Name]
		app.resolved.descriptor = cmp.Or(app.resolved.descriptor, servers[app.Name])
		if d := app.resolved.descriptor; d != nil && p.metadata == nil {
			p.metadata = &typegen.Metadata{Identity: typegen.Identity{Name: d.Name, Version: d.Version}}
		}
		metadata[app.Name] = p.metadata
	}
	if options.host == protocol.DevHost {
		if err := prepared.Write(io.Discard); err != nil {
			return manifestSpec{}, nil, err
		}
	}
	for _, app := range manifest.Apps {
		for _, name := range slices.Sorted(maps.Keys(app.resolved.expects)) {
			if dependency, ok := lookup[name]; unread[name] != nil || ok && dependency.Path == "" {
				continue
			}
			if changes := typegen.Changes(app.resolved.expects[name], metadata[name]); len(changes) != 0 {
				return manifestSpec{}, nil, fmt.Errorf("%s has changed the typed contract expected by %s (%s); rebuild and publish the caller", name, app.Name, strings.Join(changes, ", "))
			}
		}
	}
	return manifest, remove, nil
}

func currentTypeSources(manifest manifestSpec) error {
	for _, app := range manifest.Apps {
		if p := app.resolved.types; p != nil {
			if fingerprint, err := snapshotSource(app, ""); err != nil {
				return err
			} else if fingerprint != p.fingerprint {
				return errors.New("application source changed during preparation; discarding the superseded update")
			}
		}
	}
	return nil
}

// pushTypeMetadata keeps every direct dependency blob alive in this repository.
// The returned digest names the own document, not its liveness manifest.
func pushTypeMetadata(ctx context.Context, repository *remote.Repository, metadata *typegen.Metadata, documents map[string]*typegen.Document) (ocispec.Descriptor, string, error) {
	own, err := typegen.NewDocument(metadata)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	blobs := []*typegen.Document{own}
	for _, alias := range slices.Sorted(maps.Keys(metadata.Requires)) {
		blobs = append(blobs, documents[metadata.Requires[alias]])
	}
	layers := make([]ocispec.Descriptor, 0, len(blobs))
	for _, blob := range blobs {
		layer, err := oras.PushBytes(ctx, repository, ociimage.ContractMediaType, blob.Data)
		if err != nil {
			return ocispec.Descriptor{}, "", err
		}
		layers = append(layers, layer)
	}
	descriptor, err := oras.PackManifest(ctx, repository, oras.PackManifestVersion1_1, ociimage.ContractMediaType, oras.PackManifestOptions{
		Layers: layers, ManifestAnnotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"},
	})
	descriptor.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	return descriptor, own.Digest, err
}

func imageExpectations(ctx context.Context, image string, options buildOptions) (string, map[string]*typegen.Metadata, error) {
	repository, err := ociimage.SourceRepository(image, options.HTTPClient)
	if err != nil {
		return "", nil, err
	}
	descriptor, err := repository.Resolve(ctx, image)
	if err != nil {
		return "", nil, fmt.Errorf("resolve %s: %w", image, err)
	}
	pinned := repository.Reference.String() + "@" + descriptor.Digest.String()
	own, err := typegen.ReadDocument(ctx, repository, descriptor)
	if own == nil || err != nil {
		return pinned, nil, err
	}
	expects := map[string]*typegen.Metadata{}
	for alias, reference := range own.Requires {
		expected, err := typegen.FetchDocument(ctx, repository.Blobs(), reference)
		if err != nil {
			return "", nil, fmt.Errorf("%s: fetch expected %s contract %s: %w", image, alias, reference, err)
		}
		expects[alias] = expected.Metadata
	}
	return pinned, expects, nil
}
