package installation

import (
	"cmp"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/errgroup"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/pkg/appartifact"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/runtimecontract"
)

const (
	dockerignoreFile    = ".dockerignore"
	buildSessionSeconds = 60 * 60
)

//go:embed bridge-payloads/*
var bridgePayloads embed.FS

var (
	bridges, _      = fs.Sub(bridgePayloads, "bridge-payloads")
	checkedLayers   sync.Map
	contractRunners = map[string]struct {
		program string
		check   []string
	}{
		"typescript": {"node", []string{"node"}},
		"python":     {".venv/bin/python", []string{"uv", "run", "--no-sync", "--with", "mypy==2.4.0", "python"}},
	}
)

type manifestSpec struct {
	Origin  string        `json:"origin,omitempty" jsonschema:"Installation this project runs on, such as acme.holon.tools. --origin and HOLON_ORIGIN override it."`
	Apps    []manifestApp `json:"apps,omitempty" jsonschema:"Applications in this project."`
	file    string
	sources []manifestApp
}

type resolvedApp struct {
	protocol.App
	pkg        *protocol.RegistrySource
	descriptor *mcpregistry.Descriptor
	stdio      bool
	expects    map[string]*typegen.Metadata
}

type manifestApp struct {
	Mount      string `json:"mount,omitempty" jsonschema:"Browser path; defaults to /APP. Use / for the origin root."`
	Name       string `json:"name" jsonschema:"Unique app DNS label."`
	Image      string `json:"image,omitempty" jsonschema:"SHA-256-pinned OCI image."`
	Descriptor string `json:"descriptor,omitempty" jsonschema:"Image apps only: relative path of the image's server.json, which declares its inputs, egress and the apps it requires."`
	Path       string `json:"path,omitempty" jsonschema:"Relative source directory."`
	registry   *protocol.RegistryRef
	remote     string
	resolved   resolvedApp
}

func poll(ctx context.Context, interval time.Duration, fn func(context.Context) (bool, error)) error {
	for {
		if done, err := fn(ctx); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func parseManifest(data []byte, file string) (manifestSpec, error) {
	parsed, err := manifest.Parse(data, file)
	if err != nil {
		return manifestSpec{}, err
	}
	apps := make([]manifestApp, len(parsed.Apps))
	for i, a := range parsed.Apps {
		apps[i] = manifestApp{Mount: a.Mount, Name: a.Name, Image: a.Image, Descriptor: a.Descriptor, Path: a.Path}
	}
	return manifestSpec{Origin: parsed.Origin, Apps: apps, file: file}, nil
}

func (p *manifestSpec) selectApps(args []string) ([]string, error) {
	if len(args) == 0 && p.file != "" {
		return nil, nil
	}
	lookup := p.appLookup()
	var names []string
	for _, arg := range args {
		source, err := typegen.ParseSource(arg)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", arg, err)
		}
		if source.Alias == "" {
			names = append(names, arg)
			continue
		}
		if _, exists := lookup[source.Alias]; exists {
			return nil, fmt.Errorf("app %s is declared twice", source.Alias)
		}
		app := manifestApp{Name: source.Alias}
		switch server := source.Server.(type) {
		case typegen.Path:
			app.Path = server.Dir
		case typegen.Registry:
			app.registry = new(protocol.RegistryRef(server))
		case typegen.Endpoint:
			app.remote = string(server)
		case typegen.OpenAPI:
			return nil, fmt.Errorf("%s: an OpenAPI document is a source of types only (holon types generate -s)", arg)
		}
		p.sources, lookup[app.Name], names = append(p.sources, app), app, append(names, app.Name)
	}
	if len(args) == 0 {
		matches, _ := filepath.Glob(filepath.Join("*", "server.json"))
		for _, match := range matches {
			app, err := lookup.app(filepath.Dir(match))
			if err != nil {
				return nil, err
			}
			p.sources = append(p.sources, app)
		}
		if len(p.sources) == 0 {
			return nil, errors.New("no holon.yaml and no ./*/server.json; name apps as APP=SOURCE")
		}
	}
	for _, name := range names {
		if _, err := lookup.app(name); err != nil {
			return nil, err
		}
	}
	return names, nil
}

type manifestAppLookup map[string]manifestApp

func (p manifestSpec) appLookup() manifestAppLookup {
	lookup := make(manifestAppLookup, len(p.Apps)+len(p.sources))
	for _, app := range slices.Concat(p.Apps, p.sources) {
		if _, exists := lookup[app.Name]; !exists {
			lookup[app.Name] = app
		}
	}
	return lookup
}

func (lookup manifestAppLookup) app(name string) (manifestApp, error) {
	if !protocol.ValidAppName(name) {
		return manifestApp{}, fmt.Errorf("invalid app name %q", name)
	}
	if app, ok := lookup[name]; ok {
		return app, nil
	}
	p, err := filepath.Abs(name)
	if _, statErr := os.Stat(filepath.Join(p, "server.json")); err != nil || statErr != nil {
		return manifestApp{}, fmt.Errorf("unknown app %q", name)
	}
	return manifestApp{Name: name, Path: p}, nil
}

func resolveManifest(ctx context.Context, options buildOptions, manifest manifestSpec, deployed []protocol.App, apps ...string) (manifestSpec, error) {
	if _, err := options.manager.bearerToken(ctx, ""); err != nil {
		return manifestSpec{}, err
	}
	lookup := manifest.appLookup()
	if len(apps) == 0 {
		for _, app := range slices.Concat(manifest.Apps, manifest.sources) {
			apps = append(apps, app.Name)
		}
	}
	resolved, identity := manifest, options.manager.info.OAuth != nil
	resolved.Apps = nil
	done, roots := make(map[string]bool, len(apps)), len(apps)
	for i := 0; i < len(apps); i++ {
		name := apps[i]
		if done[name] {
			continue
		}
		app, err := lookup.app(name)
		if err != nil {
			if i >= roots || slices.Contains(apps[roots:], name) {
				done[name] = true
				continue
			}
			return manifestSpec{}, err
		}
		var stored protocol.App
		if idx := slices.IndexFunc(deployed, func(a protocol.App) bool { return !a.Inherited && a.Name == name }); idx >= 0 {
			stored = deployed[idx]
		}
		app.resolved = resolvedApp{App: protocol.App{
			Name: app.Name, Mount: app.Mount, Image: app.Image, Access: stored.Access, Registries: stored.Registries,
		}}
		if app.remote != "" {
			app.resolved.Remote = &protocol.Remote{URL: app.remote}
		}
		if app.resolved.Access == nil {
			app.resolved.Access = &protocol.AppAccess{Server: &protocol.AccessRule{}}
			if identity {
				app.resolved.Access.Server.OAuth = &protocol.OAuthRequirement{}
			}
		}
		switch {
		case app.Path != "":
			if info, statErr := os.Stat(app.Path); statErr != nil {
				return manifestSpec{}, fmt.Errorf("%s path: %w", app.Name, statErr)
			} else if !info.IsDir() {
				return manifestSpec{}, fmt.Errorf("%s path must be a directory", app.Name)
			}
			if app.resolved.descriptor, err = readServerDescriptor(filepath.Join(app.Path, "server.json")); errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		case app.Descriptor != "":
			app.resolved.descriptor, err = readServerDescriptor(app.Descriptor)
		case app.registry != nil:
			app.resolved.descriptor, err = mcpregistry.Fetch(ctx, nil, *app.registry)
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s descriptor: %w", app.Name, err)
		}
		if d := app.resolved.descriptor; d != nil {
			d.Declare(&app.resolved.BuildRuntime)
			app.resolved.WellKnown = d.WellKnown
		}
		if app.resolved.Binding {
			app.resolved.Access = &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}}
		}
		if app.resolved.Remote != nil {
			err = app.resolved.Remote.Validate(nil)
		} else {
			var pkg mcpregistry.Package
			var port int
			if app.resolved.descriptor != nil && (len(app.resolved.descriptor.Packages) != 0 || app.registry != nil) {
				registryType := "oci"
				if app.registry != nil {
					registryType = ""
				}
				if pkg, err = mcpregistry.SelectPackage(app.resolved.descriptor, protocol.PackageSelection{RegistryType: registryType}); err == nil {
					port, err = pkg.Port()
				}
			}
			if err == nil && app.registry != nil {
				if pkg.RegistryType == "oci" {
					app.resolved.Image = pkg.Identifier
				} else {
					app.resolved.pkg = &protocol.RegistrySource{RegistryRef: *app.registry, Package: &protocol.PackageSelection{RegistryType: pkg.RegistryType, Identifier: pkg.Identifier}}
				}
			}
			if err == nil {
				app.resolved.stdio = pkg.Transport.Type == "stdio"
				if catalog, cErr := pkg.App(); cErr != nil {
					err = cErr
				} else {
					app.resolved.Env, app.resolved.EnvTemplates, app.resolved.Args, app.resolved.Port = catalog.Env, catalog.EnvTemplates, catalog.Args, int32(cmp.Or(port, 3000))
					err = app.resolved.Egress.Validate(app.resolved.Env)
				}
			}
		}
		if err != nil {
			return manifestSpec{}, fmt.Errorf("%s: %w", name, err)
		}
		resolved.Apps, done[name], apps = append(resolved.Apps, app), true, slices.Concat(apps, app.resolved.Requires, app.resolved.Bindings)
	}
	slices.SortFunc(resolved.Apps, func(a, b manifestApp) int { return strings.Compare(a.Name, b.Name) })
	declared := declarations(resolved.Apps)
	if err := cmp.Or(protocol.ValidateAppMounts(declared), protocol.AccessPolicy(declared, identity)); err != nil {
		return manifestSpec{}, err
	}
	declared = append(declared, externalApps(resolved.Apps, deployed, options.host == protocol.AdminHost)...)
	if problems := protocol.Dependencies(declared); len(problems) != 0 {
		return manifestSpec{}, errors.New(strings.Join(problems, "; "))
	}
	for i := range resolved.Apps {
		if app := &resolved.Apps[i]; app.resolved.Image != "" {
			var err error
			if app.resolved.Image, app.resolved.expects, err = imageExpectations(ctx, app.resolved.Image, app.resolved.Binding, options); err != nil {
				return manifestSpec{}, err
			}
		}
	}
	return resolved, nil
}

func externalApps(apps []manifestApp, deployed []protocol.App, production bool) []protocol.App {
	seen := make(map[string]bool, len(apps))
	for _, app := range apps {
		seen[app.Name] = true
	}
	byDeployed := make(map[string]protocol.App, len(deployed))
	for _, app := range deployed {
		byDeployed[app.Name] = app
	}
	var external []protocol.App
	add := func(name string, binding bool) {
		if seen[name] {
			return
		}
		seen[name] = true
		if existing, ok := byDeployed[name]; ok {
			external = append(external, protocol.App{Name: existing.Name, Binding: existing.Binding})
			return
		}
		if binding && production {
			return
		}
		external = append(external, protocol.App{Name: name, Binding: binding})
	}
	for _, app := range apps {
		for _, name := range app.resolved.Requires {
			add(name, false)
		}
		for _, name := range app.resolved.Bindings {
			add(name, true)
		}
	}
	return external
}

func installedApps(apps []manifestApp) (names []string) {
	seen := make(map[string]bool, len(apps))
	for _, app := range apps {
		seen[app.Name] = true
	}
	for _, app := range apps {
		for _, name := range app.resolved.Requires {
			if !seen[name] {
				names, seen[name] = append(names, name), true
			}
		}
	}
	return names
}

func declarations(apps []manifestApp) []protocol.App {
	out := make([]protocol.App, len(apps))
	for i, app := range apps {
		out[i] = app.resolved.App
	}
	return out
}

func readRegularFile(p, label string, limit int64) ([]byte, error) {
	return clientutil.ReadRegularFile(p, label, limit)
}

func readServerDescriptor(p string) (*mcpregistry.Descriptor, error) {
	data, err := readRegularFile(p, "server descriptor", mcpregistry.MaxDescriptorBytes)
	if err != nil {
		return nil, err
	}
	return mcpregistry.ParseLocalDescriptor(data)
}

func marshalJSONSchema(s *jsonschema.Schema, id, title, desc string) ([]byte, error) {
	s.ID, s.Schema, s.Title, s.Description = id, "https://json-schema.org/draft/2020-12/schema", title, desc
	return json.MarshalIndent(s, "", "  ")
}

func ProjectJSONSchema() ([]byte, error) {
	s, err := jsonschema.For[manifest.Spec](nil)
	if err != nil {
		return nil, err
	}
	apps := s.Properties["apps"]
	apps.Type, apps.Types = "array", nil
	apps.Items.Description = "Declare exactly one source: path or image."
	return marshalJSONSchema(s, "https://holon.sh/schema/v1/project.schema.json", "Holon project manifest",
		"Field reference for holon.yaml. Declare at least one app. The CLI validates source choices, app names, paths, and references.")
}

func ServerJSONSchema() ([]byte, error) {
	type (
		delegation struct {
			MayAct bool `json:"mayAct,omitempty" jsonschema:"Whether the required app may act for this server: a call it makes as this server counts as this server's own, for a person who lets this server act for them."`
		}
		registryRequirement struct {
			Name     string `json:"name" jsonschema:"MCP Registry server identity in namespace/name form."`
			Version  string `json:"version" jsonschema:"Exact server version; ranges and latest are unsupported."`
			Registry string `json:"registry,omitempty" jsonschema:"Registry URL; defaults to https://registry.modelcontextprotocol.io."`
			delegation
		}
		endpointRequirement struct {
			URL string `json:"url" jsonschema:"URL of a running MCP server."`
			delegation
		}
		egressDestination struct {
			Host  string  `json:"host" jsonschema:"Exact DNS hostname or public IP address; {NAME} stands for a non-secret input."`
			Ports []int32 `json:"ports" jsonschema:"Nonempty list of TCP ports from 1 to 65535."`
		}
		document struct {
			Meta struct {
				Publisher struct {
					Holon mcpregistry.HolonMetadata `json:"sh.holon,omitempty"`
				} `json:"io.modelcontextprotocol.registry/publisher-provided,omitempty"`
			} `json:"_meta,omitempty"`
		}
	)
	var firstErr error
	infer := func(t reflect.Type, opts *jsonschema.ForOptions) *jsonschema.Schema {
		if firstErr != nil {
			return nil
		}
		s, err := jsonschema.ForType(t, opts)
		firstErr = err
		return s
	}
	del := infer(reflect.TypeFor[delegation](), nil)
	reg := infer(reflect.TypeFor[registryRequirement](), nil)
	ep := infer(reflect.TypeFor[endpointRequirement](), nil)
	dest := infer(reflect.TypeFor[egressDestination](), nil)
	if firstErr != nil {
		return nil, firstErr
	}
	ep.Properties["url"].Format = "uri"
	ports := dest.Properties["ports"]
	ports.Type, ports.Types, ports.MinItems = "array", nil, new(1)
	ports.Items.Minimum, ports.Items.Maximum = new(1.0), new(65535.0)
	s, err := jsonschema.For[document](&jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
		reflect.TypeFor[mcpregistry.Requirement](): {OneOf: []*jsonschema.Schema{del, reg, ep}},
		reflect.TypeFor[protocol.Reach]():          {Type: "string", Enum: []any{protocol.ReachPerson}},
		reflect.TypeFor[protocol.Egress]():         {Type: "array", Items: dest},
	}})
	if err != nil {
		return nil, err
	}
	meta := s.Properties["_meta"]
	pub := meta.Properties[mcpregistry.PublisherMetadata]
	s.AdditionalProperties, meta.AdditionalProperties, pub.AdditionalProperties = nil, nil, nil
	holon := pub.Properties["sh.holon"]
	holon.Properties["requires"].Type, holon.Properties["requires"].Types = "", []string{"object", "null"}
	for _, item := range []struct {
		field            string
		maxItems, maxLen int
		pattern          string
	}{
		{"bindings", 64, 49, "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$"},
		{"wellKnown", 16, 128, "^[a-z0-9]([-._a-z0-9]*[a-z0-9])?$"},
	} {
		p := holon.Properties[item.field]
		p.Type, p.Types, p.MaxItems, p.UniqueItems = "array", nil, new(item.maxItems), true
		p.Items.MaxLength, p.Items.Pattern = new(item.maxLen), item.pattern
	}
	return marshalJSONSchema(s, "https://holon.sh/schema/v1/server.schema.json", "Holon server metadata",
		"Holon publisher metadata in server.json. Standard descriptor fields are defined by the MCP Registry specification.")
}

type buildOptions struct {
	manager    *Client
	host       protocol.Host
	Env        []string
	HTTPClient *http.Client
	output     *progressOutput
}

type sourceBuild struct {
	app         *manifestApp
	root, entry string
	fingerprint string
	recipe      recipe.Recipe
	signatures  json.RawMessage
}

func snapshotApp(app manifestApp, snapDir string) (root, fp, entry string, err error) {
	if clientutil.PathInside(snapDir, app.Path) {
		return "", "", "", fmt.Errorf("%s: build metadata must be outside application source", app.Name)
	}
	root = filepath.Join(snapDir, "sources", app.Name)
	if fp, err = snapshotSource(app, root); err == nil {
		if _, err = hookartifact.Discover(os.DirFS(root)); err == nil {
			entry, err = sourceAppEntry(app, root)
		}
	}
	if err == nil && filepath.Ext(entry) == ".ts" {
		err = materializeTSConfig(app.Path, root)
	}
	return root, fp, entry, err
}

func stripJSONC(data []byte) []byte {
	out := make([]byte, 0, len(data))
	inString, escaped := false, false
	for i := 0; i < len(data); {
		c := data[i]
		if inString {
			out = append(out, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			i++
			continue
		}
		if c == '"' {
			inString = true
			out = append(out, c)
			i++
			continue
		}
		if c == '/' && i+1 < len(data) && data[i+1] == '/' {
			for i += 2; i < len(data) && data[i] != '\n'; i++ {
			}
			continue
		}
		if c == '/' && i+1 < len(data) && data[i+1] == '*' {
			for i += 2; i+1 < len(data) && !(data[i] == '*' && data[i+1] == '/'); i++ {
			}
			if i+1 < len(data) {
				i += 2
			}
			continue
		}
		out = append(out, c)
		i++
	}
	// Strip trailing commas before } or ] outside strings.
	clean := make([]byte, 0, len(out))
	inString, escaped = false, false
	for i := 0; i < len(out); i++ {
		c := out[i]
		if inString {
			clean = append(clean, c)
			if escaped {
				escaped = false
			} else if c == '\\' {
				escaped = true
			} else if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			clean = append(clean, c)
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(out) && (out[j] == ' ' || out[j] == '\t' || out[j] == '\r' || out[j] == '\n') {
				j++
			}
			if j < len(out) && (out[j] == '}' || out[j] == ']') {
				continue
			}
		}
		clean = append(clean, c)
	}
	return clean
}

func readTSConfigMap(p string) (map[string]any, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(stripJSONC(data), &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

type resolvedTSConfig struct {
	compilerOptions map[string]any
	files           []string
	hasFiles        bool
	filesDir        string
	include         []string
	hasInclude      bool
	includeDir      string
	exclude         []string
	hasExclude      bool
	excludeDir      string
	hasReferences   bool
}

func stringSliceField(doc map[string]any, key string) ([]string, bool) {
	raw, exists := doc[key]
	if !exists {
		return nil, false
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}

func resolveTSConfig(cfgPath string, depth int) (resolvedTSConfig, map[string]any, error) {
	if depth > 8 {
		return resolvedTSConfig{}, nil, nil
	}
	doc, err := readTSConfigMap(cfgPath)
	if err != nil {
		return resolvedTSConfig{}, nil, err
	}
	res := resolvedTSConfig{compilerOptions: map[string]any{}}
	cfgDir := filepath.Dir(cfgPath)
	var parents []string
	switch ext := doc["extends"].(type) {
	case string:
		parents = []string{ext}
	case []any:
		for _, v := range ext {
			if s, ok := v.(string); ok {
				parents = append(parents, s)
			}
		}
	}
	for _, ext := range parents {
		if !strings.HasPrefix(ext, ".") {
			continue
		}
		parent := filepath.Join(cfgDir, filepath.FromSlash(ext))
		if !typegen.IsFile(parent) && typegen.IsFile(parent+".json") {
			parent += ".json"
		}
		if typegen.IsFile(parent) {
			if base, _, err := resolveTSConfig(parent, depth+1); err == nil {
				maps.Copy(res.compilerOptions, base.compilerOptions)
				if base.hasFiles {
					res.files, res.hasFiles, res.filesDir = base.files, true, base.filesDir
				}
				if base.hasInclude {
					res.include, res.hasInclude, res.includeDir = base.include, true, base.includeDir
				}
				if base.hasExclude {
					res.exclude, res.hasExclude, res.excludeDir = base.exclude, true, base.excludeDir
				}
			}
		}
	}
	if opts, ok := doc["compilerOptions"].(map[string]any); ok {
		maps.Copy(res.compilerOptions, opts)
	}
	if files, ok := stringSliceField(doc, "files"); ok {
		res.files, res.hasFiles, res.filesDir = files, true, cfgDir
	}
	if include, ok := stringSliceField(doc, "include"); ok {
		res.include, res.hasInclude, res.includeDir = include, true, cfgDir
	}
	if exclude, ok := stringSliceField(doc, "exclude"); ok {
		res.exclude, res.hasExclude, res.excludeDir = exclude, true, cfgDir
	}
	if refs, ok := doc["references"].([]any); ok && len(refs) > 0 {
		res.hasReferences = true
	}
	return res, doc, nil
}

func rebaseTSPatterns(defDir, appPath string, patterns []string) []string {
	relApp, err := filepath.Rel(defDir, appPath)
	if err != nil {
		return nil
	}
	relApp = filepath.ToSlash(filepath.Clean(relApp))
	if relApp == "." {
		return slices.Clone(patterns)
	}
	if strings.HasPrefix(relApp, "../") || relApp == ".." || filepath.IsAbs(relApp) {
		return nil
	}
	appSegs := strings.Split(relApp, "/")
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, raw := range patterns {
		cleaned := strings.TrimPrefix(path.Clean(strings.ReplaceAll(raw, "\\", "/")), "./")
		if cleaned == "" || cleaned == "." {
			add(".")
			continue
		}
		if cleaned == "**" || strings.HasPrefix(cleaned, "**/") {
			add(cleaned)
			continue
		}
		if cleaned == relApp {
			add(".")
			continue
		}
		if rest, ok := strings.CutPrefix(cleaned, relApp+"/"); ok {
			add(rest)
			continue
		}
		patSegs := strings.Split(cleaned, "/")
		if len(patSegs) >= len(appSegs) {
			matched := true
			for i, appSeg := range appSegs {
				ok, matchErr := path.Match(patSegs[i], appSeg)
				if matchErr != nil || !ok {
					matched = false
					break
				}
			}
			if matched {
				if len(patSegs) == len(appSegs) {
					add(".")
				} else {
					add(strings.Join(patSegs[len(appSegs):], "/"))
				}
				continue
			}
		}
		if patSegs[len(patSegs)-1] == "**" && len(patSegs)-1 <= len(appSegs) {
			matched := true
			for i := range len(patSegs) - 1 {
				ok, matchErr := path.Match(patSegs[i], appSegs[i])
				if matchErr != nil || !ok {
					matched = false
					break
				}
			}
			if matched {
				add("**")
			}
		}
	}
	return out
}

func materializeTSConfig(appPath, snapRoot string) error {
	localCfg := filepath.Join(snapRoot, "tsconfig.json")
	if typegen.IsFile(localCfg) {
		doc, err := readTSConfigMap(localCfg)
		if err != nil {
			return nil
		}
		ext, ok := doc["extends"].(string)
		if !ok || !strings.HasPrefix(ext, ".") {
			return nil
		}
		target := filepath.Join(appPath, filepath.FromSlash(ext))
		if clientutil.PathInside(target, appPath) {
			return nil
		}
		resolved, _, err := resolveTSConfig(filepath.Join(appPath, "tsconfig.json"), 0)
		if err != nil {
			return nil
		}
		delete(doc, "extends")
		if len(resolved.compilerOptions) > 0 {
			doc["compilerOptions"] = resolved.compilerOptions
		}
		if _, has := doc["exclude"]; !has && resolved.hasExclude {
			if rebased := rebaseTSPatterns(resolved.excludeDir, appPath, resolved.exclude); len(rebased) > 0 {
				doc["exclude"] = rebased
			}
		}
		if _, has := doc["include"]; !has && resolved.hasInclude {
			doc["include"] = rebaseTSPatterns(resolved.includeDir, appPath, resolved.include)
		}
		isSolution := resolved.hasReferences && resolved.hasFiles && len(resolved.files) == 0 && !resolved.hasInclude
		if _, has := doc["files"]; !has && resolved.hasFiles && !isSolution {
			doc["files"] = rebaseTSPatterns(resolved.filesDir, appPath, resolved.files)
		}
		out, err := json.MarshalIndent(doc, "", "  ")
		if err != nil {
			return err
		}
		return os.WriteFile(localCfg, append(out, '\n'), 0o644)
	}
	stop := typegen.CheckoutRoot(appPath)
	parent := ""
	for d := filepath.Dir(appPath); d != filepath.Dir(d); d = filepath.Dir(d) {
		if candidate := filepath.Join(d, "tsconfig.json"); typegen.IsFile(candidate) {
			parent = candidate
			break
		}
		if stop != "" && d == stop {
			break
		}
	}
	if parent == "" {
		return nil
	}
	resolved, _, err := resolveTSConfig(parent, 0)
	if err != nil {
		return nil
	}
	for _, key := range []string{"rootDir", "outDir", "declarationDir", "tsBuildInfoFile", "baseUrl", "paths", "rootDirs", "typeRoots"} {
		delete(resolved.compilerOptions, key)
	}
	doc := map[string]any{"compilerOptions": resolved.compilerOptions}
	if resolved.hasExclude {
		if rebased := rebaseTSPatterns(resolved.excludeDir, appPath, resolved.exclude); len(rebased) > 0 {
			doc["exclude"] = rebased
		}
	}
	if resolved.hasInclude {
		rebased := rebaseTSPatterns(resolved.includeDir, appPath, resolved.include)
		if rebased == nil {
			rebased = []string{}
		}
		doc["include"] = rebased
	}
	isSolution := resolved.hasReferences && resolved.hasFiles && len(resolved.files) == 0 && !resolved.hasInclude
	if resolved.hasFiles && !isSolution {
		rebased := rebaseTSPatterns(resolved.filesDir, appPath, resolved.files)
		if rebased == nil {
			rebased = []string{}
		}
		doc["files"] = rebased
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(localCfg, append(out, '\n'), 0o644)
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

func pathAppConsumer(app manifestApp) (*typegen.Consumer, error) {
	c, err := typegen.AppConsumer(app.Name, app.Path)
	if err == nil && c != nil && c.Server.Dir != "" && c.Server.Dir != app.Path {
		err = fmt.Errorf("holon dev and holon deploy run the server entry at an app's root, and this app keeps its MCP server in %s; ship it as an image: app", c.Server.Dir)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", app.Name, err)
	}
	return c, nil
}

func uploadManifest(ctx context.Context, resolved manifestSpec, deployed []protocol.App, options buildOptions) (_ protocol.AppsRequest, err error) {
	apps := slices.Clone(resolved.Apps)
	names := make([]string, len(apps))
	for i, app := range apps {
		names[i] = app.Name
	}
	upload := &imageUpload{buildOptions: options, apps: names}
	if err := shipApps(ctx, apps, upload, options); err != nil {
		return protocol.AppsRequest{}, err
	}
	parent, err := os.MkdirTemp("", "holon-types-")
	if err != nil {
		return protocol.AppsRequest{}, err
	}
	defer func() { _ = os.RemoveAll(parent) }()

	if options.host == protocol.DevHost {
		var consumers []typegen.Consumer
		for i := range apps {
			app := &apps[i]
			if app.Path == "" {
				continue
			}
			c, err := pathAppConsumer(*app)
			if err != nil {
				return protocol.AppsRequest{}, err
			}
			if c != nil {
				consumers = append(consumers, *c)
			}
			if _, _, _, err := snapshotApp(*app, parent); err != nil {
				return protocol.AppsRequest{}, err
			}
			app.resolved.Port, app.resolved.Source = 0, true
		}
		if err := typegen.MapClients(consumers, typegen.Options{Env: options.Env, HTTPClient: options.HTTPClient, Stderr: options.output.logs()}); err != nil {
			return protocol.AppsRequest{}, err
		}
		return protocol.AppsRequest{RequestID: strings.ToLower(rand.Text()), Apps: declarations(apps)}, nil
	}

	bs := &buildSession{options: options, snapDir: parent, sources: map[string]*sourceBuild{}, signatures: map[string]json.RawMessage{}}
	defer func() { err = errors.Join(err, bs.close(ctx)) }()
	prepared, err := prepareContracts(ctx, apps, deployed, options, bs)
	if err != nil {
		return protocol.AppsRequest{}, err
	}
	metadata, servers := prepared.Metadata(), prepared.Servers()
	group, buildCtx := errgroup.WithContext(ctx)
	for i := range apps {
		app := &apps[i]
		if app.Path == "" {
			continue
		}
		src := bs.sources[app.Name]
		app.resolved.descriptor = cmp.Or(app.resolved.descriptor, servers[app.Name])
		meta := metadata[app.Name]
		if app.resolved.descriptor != nil && meta == nil {
			meta = &typegen.Metadata{Identity: typegen.Identity{Name: app.resolved.descriptor.Name, Version: app.resolved.descriptor.Version}}
		}
		group.Go(func() error {
			defer options.output.measure(app.Name, "build and upload")()
			var buildErr error
			app.resolved.Image, buildErr = bs.buildSource(buildCtx, src, prepared, meta, upload)
			return buildErr
		})
	}
	if err := group.Wait(); err != nil {
		return protocol.AppsRequest{}, err
	}
	for _, src := range bs.sources {
		if fp, err := snapshotSource(*src.app, ""); err != nil {
			return protocol.AppsRequest{}, err
		} else if fp != src.fingerprint {
			return protocol.AppsRequest{}, errors.New("application source changed during preparation; discarding the superseded update")
		}
	}
	return protocol.AppsRequest{RequestID: strings.ToLower(rand.Text()), Apps: declarations(apps)}, nil
}

type contractTarget interface{ contractTarget() }

type devContractTarget struct {
	session string
	served  map[string]*typegen.Served
}

func (devContractTarget) contractTarget() {}
func (*buildSession) contractTarget()     {}

func prepareContracts(ctx context.Context, apps []manifestApp, deployed []protocol.App, options buildOptions, target contractTarget) (*typegen.Prepared, error) {
	defer options.output.measure("apps", "prepare contracts")()
	dev, isDev := target.(devContractTarget)
	bs, _ := target.(*buildSession)
	byApp, typed := map[string]typegen.Server{}, map[string]bool{}
	var consumers []typegen.Consumer
	var pathApps []*manifestApp
	typeOptions := typegen.Options{Env: options.Env, HTTPClient: options.HTTPClient, Stderr: options.output.logs()}
	for i := range apps {
		app := &apps[i]
		if app.Path == "" {
			continue
		}
		var answer *typegen.Served
		var ok bool
		if isDev {
			answer, ok = dev.served[app.Name]
		}
		if ok {
			findings, err := answer.Check(app.resolved.descriptor, app.resolved.Access.Tools)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", app.Name, err)
			}
			options.output.findings(app.Name, findings)
		}
		consumer, err := pathAppConsumer(*app)
		if err != nil {
			return nil, err
		}
		pathApps, byApp[app.Name] = append(pathApps, app), typegen.Path{Dir: app.Path, Served: answer}
		if consumer != nil {
			if isDev && !ok {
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
	if isDev {
		if err := typegen.MapClients(consumers, typeOptions); err != nil {
			return nil, err
		}
	}
	if bs != nil {
		for _, app := range pathApps {
			if options.manager.info.ImageRepositoryPrefix != "" {
				return nil, fmt.Errorf("%s: holon deploy builds source apps in the installation's registry, which this installation turns off; ship it as an image: app", app.Name)
			}
			root, fp, entry, err := snapshotApp(*app, bs.snapDir)
			if err != nil {
				return nil, err
			}
			bs.sources[app.Name] = &sourceBuild{app: app, root: root, entry: entry, fingerprint: fp}
		}
	}
	var started []protocol.App
	needed := maps.Clone(typed)
	for _, app := range apps {
		if app.Path == "" && typed[app.Name] {
			started = append(started, app.resolved.App)
		}
		for name := range app.resolved.expects {
			needed[name] = true
		}
	}
	running := dev.session
	if bs != nil {
		if err := bs.start(ctx, pathApps, started); err != nil {
			return nil, err
		}
		running, typeOptions.Run = bs.session.Name, bs.extract
	}
	unread := map[string]error{}
	readContract := func(sess, name string) error {
		doc, err := options.manager.appDocument(ctx, sess, name)
		if err != nil {
			return err
		}
		byApp[name] = doc
		return nil
	}
	for _, app := range started {
		if err := readContract(running, app.Name); err != nil {
			unread[app.Name] = err
		}
	}
	for _, name := range installedApps(apps) {
		if !needed[name] && slices.ContainsFunc(deployed, func(a protocol.App) bool { return !a.Inherited && a.Name == name }) {
			continue
		}
		if err := readContract(cmp.Or(dev.session, protocol.ProductionName), name); HTTPStatus(err) == http.StatusNotFound {
			return nil, fmt.Errorf("%s is neither an app in this project nor on the installation; declare it in holon.yaml or add it to the installation", name)
		} else if err != nil {
			unread[name] = err
		}
	}
	var reported []error
	for _, name := range slices.Sorted(maps.Keys(unread)) {
		reported = append(reported, fmt.Errorf("%s: %w", name, unread[name]))
	}
	options.output.problem("MCP contracts", errors.Join(reported...))
	for i := range consumers {
		idx := slices.IndexFunc(apps, func(a manifestApp) bool { return a.Name == consumers[i].Name })
		for _, name := range apps[idx].resolved.Requires {
			if server, ok := byApp[name]; ok {
				consumers[i].Sources = append(consumers[i].Sources, typegen.Source{Alias: name, Server: server})
			}
		}
	}
	prepared, err := typegen.Prepare(ctx, consumers, typeOptions)
	if err != nil {
		return nil, err
	}
	metadata := prepared.Metadata()
	for name, server := range byApp {
		if doc, ok := server.(*typegen.Document); ok {
			metadata[name] = doc.Metadata
		}
	}
	for _, app := range apps {
		if !app.resolved.Binding {
			continue
		}
		if meta := metadata[app.Name]; meta != nil && meta.Schema != nil {
			if err := typegen.ValidateBinding(meta.Schema); err != nil {
				return nil, fmt.Errorf("%s: %w", app.Name, err)
			}
		} else if bs != nil && app.Path != "" {
			return nil, fmt.Errorf("%s: %w", app.Name, typegen.ValidateBinding(nil))
		}
	}
	if isDev {
		if err := prepared.Write(io.Discard); err != nil {
			return nil, err
		}
	}
	for _, app := range apps {
		for _, name := range slices.Sorted(maps.Keys(app.resolved.expects)) {
			idx := slices.IndexFunc(apps, func(a manifestApp) bool { return a.Name == name })
			if unread[name] == nil && (idx < 0 || apps[idx].Path != "") {
				if changes := typegen.Changes(app.resolved.expects[name], metadata[name]); len(changes) != 0 {
					return nil, fmt.Errorf("%s has changed the typed contract expected by %s (%s); rebuild and publish the caller", name, app.Name, strings.Join(changes, ", "))
				}
			}
		}
	}
	return prepared, nil
}

func shipApps(ctx context.Context, apps []manifestApp, upload *imageUpload, options buildOptions) error {
	group, ctx := errgroup.WithContext(ctx)
	for i := range apps {
		app := &apps[i]
		if app.Path != "" || app.resolved.Remote != nil {
			continue
		}
		group.Go(func() error {
			defer options.output.measure(app.Name, "build and upload")()
			if app.resolved.pkg != nil {
				build, err := importRegistryBuild(ctx, options.manager, options.host, *app)
				app.resolved.Image, app.resolved.Port = build.Image, build.Runtime.Port
				return err
			}
			var err error
			app.resolved.Image, err = upload.push(ctx, *app, func(repository *remote.Repository, _ protocol.UploadGrant) (ocispec.Descriptor, error) {
				source, err := typegen.ImageRepository(app.resolved.Image, options.Env, cmp.Or(options.HTTPClient, retry.DefaultClient))
				var image ocispec.Descriptor
				if err == nil {
					image, err = ociimage.Copy(ctx, source, repository, app.resolved.Image)
				}
				if err != nil {
					return image, fmt.Errorf("import %s: %w", app.Name, err)
				}
				if app.resolved.stdio {
					opts := ociimage.AdaptOptions{
						Origin: options.manager.baseURL, Source: repository.Reference.String() + "@" + image.Digest.String(),
						CheckedLayers: &checkedLayers, Bridges: bridges,
					}
					image, err = ociimage.Rewrite(ctx, repository, image, func(c *ociimage.Image) error {
						return ociimage.AdaptRuntime(ctx, repository, c, opts)
					})
					if err != nil {
						return image, fmt.Errorf("adapt stdio app %s: %w", app.Name, err)
					}
				}
				return image, nil
			})
			return err
		})
	}
	return group.Wait()
}

type buildSession struct {
	options    buildOptions
	snapDir    string
	session    protocol.SessionResponse
	sources    map[string]*sourceBuild
	mu         sync.Mutex
	signatures map[string]json.RawMessage
}

func (b *buildSession) start(ctx context.Context, apps []*manifestApp, dependencies []protocol.App) error {
	if len(apps)+len(dependencies) == 0 {
		return nil
	}
	request := protocol.AppsRequest{TTLSeconds: new(int64(buildSessionSeconds))}
	for _, app := range apps {
		src := b.sources[app.Name]
		var err error
		if src.recipe, err = recipe.Read(os.DirFS(src.root)); err != nil {
			return fmt.Errorf("%s: %w; ship it as an image: app", app.Name, err)
		}
		request.Apps = append(request.Apps, protocol.App{
			Name: app.Name, Source: true, Access: &protocol.AppAccess{Server: &protocol.AccessRule{Callers: []string{}}},
		})
	}
	for _, app := range dependencies {
		app.Requires, app.MayAct, app.Bindings = nil, nil, nil
		request.Apps = append(request.Apps, app)
	}
	created := b.options.output.measure("build session", "create")
	err := b.options.manager.Call(ctx, protocol.DevHost, protocol.ToolCreateSession, request, &b.session)
	created()
	if err != nil {
		return err
	}
	b.session, err = waitSessionReady(ctx, b.options.manager, b.session, b.options.output)
	return err
}

func (b *buildSession) close(ctx context.Context) error {
	if b.session.Name == "" {
		return nil
	}
	return deleteSessionWithTimeout(ctx, b.options.manager, b.session.Name, b.session.UID, time.Minute)
}

func (b *buildSession) extract(ctx context.Context, language, toolingDir string, args []string, stdout io.Writer) error {
	var src *sourceBuild
	for _, name := range slices.Sorted(maps.Keys(b.sources)) {
		if s := b.sources[name]; s.app.Path == args[0] {
			src = s
			break
		}
	}
	defer b.options.output.measure(src.app.Name, "contract")()
	directory, err := os.MkdirTemp("", "holon-contract-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(directory) }()
	holon := filepath.Join(directory, "holon")
	if err := os.CopyFS(filepath.Join(holon, ".holon", "tooling"), os.DirFS(filepath.Join(toolingDir, language))); err != nil {
		return err
	}
	var command []string
	if language == "typescript" {
		var clients map[string]string
		_ = json.Unmarshal([]byte(args[3]), &clients)
		freshClients := len(clients) > 1
		if freshClients {
			for rel, content := range clients {
				cleanRel := filepath.FromSlash(path.Clean(rel))
				if !filepath.IsLocal(cleanRel) {
					continue
				}
				dest := filepath.Join(holon, cleanRel)
				if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
					return err
				}
				if err := os.WriteFile(dest, []byte(content), 0o644); err != nil {
					return err
				}
			}
			if err := os.WriteFile(filepath.Join(holon, ".holon", "tooling", "clients.json"), []byte(args[3]), 0o644); err != nil {
				return err
			}
		}
		var pkg typegen.PackageJSON
		if data, readErr := os.ReadFile(filepath.Join(src.root, "package.json")); readErr == nil {
			_ = json.Unmarshal(data, &pkg)
		}
		extractArgs := slices.Clone(args[1:])
		var extraFlags []string
		if freshClients {
			extraFlags = append(extraFlags, "--fresh-clients", "--clients-file="+path.Join(".holon", "tooling", "clients.json"))
			extractArgs[2] = "{}"
		}
		if pkg.Declares(typegen.NodePackages[typegen.TargetTS]) {
			command = slices.Concat([]string{contractRunners[language].program, path.Join(".holon", "tooling", "extract.mjs")}, extraFlags, []string{"."}, extractArgs)
		} else {
			command = slices.Concat([]string{contractRunners[language].program}, typegen.RunnerCommand(language, path.Join(".holon", "tooling"), "."), extraFlags, []string{"."}, extractArgs)
		}
	} else {
		command = slices.Concat([]string{contractRunners[language].program}, typegen.RunnerCommand(language, path.Join(".holon", "tooling"), "."), []string{"."}, args[1:])
	}
	reply, err := b.build(ctx, src.app.Name, []string{holon, src.root}, runtimecontract.Plan{Install: runtimecontract.Install{Commands: src.recipe.Deploy.Install}}, runtimecontract.Build{Run: command})
	if err != nil {
		return err
	}
	if reply.Ran.ExitCode != 0 {
		return &typegen.RunnerError{Status: reply.Ran.ExitCode, Stderr: reply.Ran.Stderr}
	}
	if language == "typescript" {
		var served typegen.Served
		if json.Unmarshal([]byte(reply.Ran.Stdout), &served) == nil {
			if err := served.CheckNodePackages(src.app.Name); err != nil {
				return err
			}
			if len(served.Signatures) > 0 {
				b.mu.Lock()
				b.signatures[args[0]] = served.Signatures
				for _, s := range b.sources {
					if s.app.Path == args[0] {
						s.signatures = served.Signatures
					}
				}
				b.mu.Unlock()
			}
		}
	}
	_, err = io.WriteString(stdout, reply.Ran.Stdout)
	return err
}

func (b *buildSession) build(ctx context.Context, app string, roots []string, plan runtimecontract.Plan, build runtimecontract.Build) (runtimecontract.BuildReply, error) {
	if err := errors.Join(writeHolonFile(roots[0], runtimecontract.PlanFile, plan), writeHolonFile(roots[0], runtimecontract.BuildFile, build)); err != nil {
		return runtimecontract.BuildReply{}, err
	}
	_, file, err := packOverlay(ctx, roots...)
	if err != nil {
		return runtimecontract.BuildReply{}, err
	}
	defer func() { _ = os.Remove(file) }()
	var reply runtimecontract.BuildReply
	if err = b.options.manager.postOverlay(ctx, b.session.Name, app, "build", file, &reply); err == nil {
		return reply, nil
	}
	if failure, ok := errors.AsType[*httpError](err); ok && failure.Message != "" {
		return reply, fmt.Errorf("build %s: %s\n%s", app, failure.Message, strings.TrimSpace(failure.Output))
	}
	return reply, fmt.Errorf("build %s: %w", app, err)
}

func (b *buildSession) buildSource(ctx context.Context, src *sourceBuild, prepared *typegen.Prepared, meta *typegen.Metadata, upload *imageUpload) (string, error) {
	app := *src.app
	if err := prepared.WriteClients(app.Name, src.root); err != nil {
		return "", err
	}
	b.mu.Lock()
	sigs := src.signatures
	if len(sigs) == 0 {
		sigs = b.signatures[src.app.Path]
	}
	b.mu.Unlock()
	if len(sigs) > 0 {
		if err := writeHolonFile(src.root, ".holon/signatures.json", sigs); err != nil {
			return "", err
		}
	}
	build := runtimecontract.Build{Freeze: &src.recipe.Deploy.Freeze}
	if checked, language, ok := prepared.CheckEntry(app.Name); ok {
		build.Run = slices.Concat(contractRunners[language].check, typegen.CheckArgs(typegen.CheckSpec{
			Language: language, Entry: checked, Extra: typegen.HookFiles(src.root, language),
			HasConfig: typegen.IsFile(filepath.Join(src.root, "tsconfig.json")), DevNull: "/dev/null",
		}))
	}
	built := b.options.output.measure(app.Name, "build")
	reply, err := b.build(ctx, app.Name, []string{src.root},
		runtimecontract.Plan{Install: runtimecontract.Install{Commands: src.recipe.Deploy.Install}, Prepare: src.recipe.Deploy.Build}, build)
	built()
	if err != nil {
		return "", err
	}
	if reply.Ran != nil && reply.Ran.ExitCode != 0 {
		return "", fmt.Errorf("%s does not type-check against its typed contracts:\n%s", app.Name, strings.TrimSpace(reply.Ran.Stdout+reply.Ran.Stderr))
	}
	frozen, err := digest.Parse(reply.Image)
	if err != nil {
		return "", fmt.Errorf("build %s: the build froze no image: %w", app.Name, err)
	}
	defer b.options.output.measure(app.Name, "assemble")()
	return upload.push(ctx, app, func(repository *remote.Repository, grant protocol.UploadGrant) (ocispec.Descriptor, error) {
		development, err := remote.NewRepository(grant.Registry + "/" + protocol.BaseRepository)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		development.Client = repository.Client
		ctx := auth.AppendRepositoryScope(auth.AppendRepositoryScope(ctx, repository.Reference, auth.ActionPull, auth.ActionPush), development.Reference, auth.ActionPull)
		var labels map[string]string
		if d := app.resolved.descriptor; d != nil {
			labels = map[string]string{
				"io.modelcontextprotocol.server.name": d.Name, ocispec.AnnotationTitle: cmp.Or(d.Title, d.Name),
				ocispec.AnnotationVersion: d.Version, ocispec.AnnotationDescription: d.Description,
				ocispec.AnnotationURL: d.WebsiteURL, ocispec.AnnotationSource: d.Repository.URL,
			}
		}
		manifest, err := assembleImage(ctx, repository, development, frozen, slices.Concat(src.recipe.Serve, []string{src.entry}), labels)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		entries, annotations := []ocispec.Descriptor{manifest}, map[string]string{}
		if meta != nil {
			metadata, ownDigest, err := pushTypeMetadata(ctx, repository, meta, prepared.Documents())
			if err != nil {
				return ocispec.Descriptor{}, err
			}
			entries, annotations[ociimage.DigestAnnotation] = append(entries, metadata), ownDigest
		}
		return oras.PushBytes(ctx, repository, ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", entries, annotations))
	})
}

func assembleImage(ctx context.Context, repository, development *remote.Repository, frozen digest.Digest, start []string, labels map[string]string) (ocispec.Descriptor, error) {
	var frozenManifest ocispec.Manifest
	if err := ociimage.FetchReferenceJSON(ctx, repository, frozen.String(), &frozenManifest); err != nil {
		return ocispec.Descriptor{}, err
	}
	base, err := digest.Parse(frozenManifest.Annotations[ocispec.AnnotationBaseImageDigest])
	if err != nil {
		return ocispec.Descriptor{}, fmt.Errorf("the image the build pushed has no %s annotation naming its base image", ocispec.AnnotationBaseImageDigest)
	}
	var frozenConfig ocispec.Image
	if err := ociimage.FetchJSON(ctx, repository, frozenManifest.Config, &frozenConfig); err != nil {
		return ocispec.Descriptor{}, err
	}
	named := development.Reference
	named.Reference = base.String()
	missing := fmt.Errorf("the registry does not hold the development image %s yet; it is copied there after each upgrade, so deploy again in a minute", named)
	var index ocispec.Index
	if err = ociimage.FetchReferenceJSON(ctx, development, named.Reference, &index); errors.Is(err, errdef.ErrNotFound) {
		return ocispec.Descriptor{}, missing
	} else if err != nil {
		return ocispec.Descriptor{}, err
	}
	i := slices.IndexFunc(index.Manifests, func(c ocispec.Descriptor) bool {
		return c.Platform != nil && c.Platform.OS == frozenConfig.OS && c.Platform.Architecture == frozenConfig.Architecture
	})
	if i < 0 {
		return ocispec.Descriptor{}, fmt.Errorf("the development image has no %s/%s image", frozenConfig.OS, frozenConfig.Architecture)
	}
	child := index.Manifests[i]
	data, err := content.FetchAll(ctx, development, child)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	assembled, err := ociimage.Edit(ctx, development, repository, child.MediaType, data, func(image *ociimage.Image) error {
		mounts, mountCtx := errgroup.WithContext(ctx)
		for _, layer := range image.Layers {
			mounts.Go(func() error {
				return repository.Mount(mountCtx, layer, development.Reference.Repository, func() (io.ReadCloser, error) { return nil, missing })
			})
		}
		image.Config = cmp.Or(image.Config, &ociimage.ImageConfig{})
		production := []string{"HOME=/tmp", "NODE_ENV=production", "PYTHONUNBUFFERED=1"}
		env := slices.DeleteFunc(slices.Clone(image.Config.Env), func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			return slices.ContainsFunc(production, func(v string) bool { return strings.HasPrefix(v, name+"=") })
		})
		if len(labels) > 0 && image.Config.Labels == nil {
			image.Config.Labels = map[string]string{}
		}
		maps.Copy(image.Config.Labels, labels)
		image.Config.Entrypoint, image.Config.Cmd, image.Config.WorkingDir, image.Config.Env = start, nil, frozenConfig.Config.WorkingDir, append(env, production...)
		for i, layer := range frozenManifest.Layers {
			image.AppendLayer(layer, frozenConfig.RootFS.DiffIDs[i], appartifact.FrozenBy)
		}
		return mounts.Wait()
	})
	assembled.Platform = child.Platform
	return assembled, err
}

type imageUpload struct {
	buildOptions
	apps    []string
	mu      sync.Mutex
	grant   protocol.UploadGrant
	renewed bool
}

func (u *imageUpload) push(ctx context.Context, app manifestApp, image func(*remote.Repository, protocol.UploadGrant) (ocispec.Descriptor, error)) (string, error) {
	var reference string
	err := u.repository(ctx, app.Name, func(repository *remote.Repository, grant protocol.UploadGrant) error {
		pushed, err := image(repository, grant)
		if err != nil {
			return err
		}
		if u.host == protocol.AdminHost && grant.Grant != "" {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			defer cancel()
			if _, err = appartifact.Publish(ctx, repository, pushed, mcpregistry.BuildRecord(app.resolved.App, app.resolved.descriptor), u.host); err != nil {
				return err
			}
		}
		reference = repository.Reference.String() + "@" + pushed.Digest.String()
		return nil
	})
	return reference, err
}

func (u *imageUpload) destination(ctx context.Context, app, rejected string) (*remote.Repository, protocol.UploadGrant, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.grant.Registry == "" || rejected != "" && rejected == u.grant.Grant && !u.renewed {
		var grant protocol.UploadGrant
		var err error
		if prefix := u.manager.info.ImageRepositoryPrefix; prefix != "" {
			registry, repository, _ := strings.Cut(prefix, "/")
			repositories := make(map[string]string, len(u.apps))
			for _, name := range u.apps {
				repositories[name] = repository + "/" + name
			}
			grant = protocol.UploadGrant{Registry: registry, Repositories: repositories}
		} else {
			err = u.manager.Call(ctx, u.host, protocol.ToolUploadGrant, protocol.UploadRequest{Apps: u.apps}, &grant)
		}
		if err == nil {
			switch {
			case !protocol.ValidRegistryHost(grant.Registry):
				err = errors.New("upload grant has an invalid registry")
			case grant.Grant != "" && !validToken(grant.Grant):
				err = errors.New("upload grant is invalid")
			default:
				if i := slices.IndexFunc(u.apps, func(name string) bool { return !protocol.ValidRepository(grant.Repositories[name]) }); i >= 0 {
					err = fmt.Errorf("upload grant has an invalid repository for %s", u.apps[i])
				}
			}
		}
		if err != nil {
			return nil, grant, err
		}
		if u.grant.Registry != "" {
			if grant.Registry != u.grant.Registry || !maps.Equal(grant.Repositories, u.grant.Repositories) {
				return nil, grant, errors.New("upload destination changed during renewal")
			}
			u.renewed = true
		}
		u.grant = grant
	}
	repo, err := imageRepository(u.grant.Registry+"/"+u.grant.Repositories[app], u.grant.Grant, u.Env, u.HTTPClient)
	return repo, u.grant, err
}

func (u *imageUpload) repository(ctx context.Context, app string, operation func(*remote.Repository, protocol.UploadGrant) error) error {
	repository, grant, err := u.destination(ctx, app, "")
	if err != nil {
		return err
	}
	err = operation(repository, grant)
	if response, ok := errors.AsType[*errcode.ErrorResponse](err); grant.Grant != "" && ok &&
		slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden}, response.StatusCode) {
		if repository, grant, err = u.destination(ctx, app, grant.Grant); err == nil {
			err = operation(repository, grant)
		}
	}
	return err
}

func importRegistryBuild(ctx context.Context, manager *Client, host protocol.Host, app manifestApp) (protocol.ResolvedAppBuild, error) {
	var build protocol.ResolvedAppBuild
	var imported protocol.Import
	err := manager.Call(ctx, host, protocol.ToolImportRegistryPackage, protocol.ImportRegistryPackageRequest{App: app.Name, Registry: *app.resolved.pkg}, &imported)
	if err == nil {
		err = poll(ctx, workflowPoll, func(ctx context.Context) (bool, error) {
			if err := manager.Call(ctx, host, protocol.ToolGetImport, protocol.GetImportRequest{ID: imported.ID}, &imported); err != nil {
				return false, err
			}
			if imported.Phase == protocol.PhaseFailed {
				return false, errors.New("import failed: " + imported.Message)
			}
			return imported.Build != nil, nil
		})
	}
	if err != nil {
		return build, fmt.Errorf("import %s: %w", app.Name, err)
	}
	if err := manager.Call(ctx, host, protocol.ToolResolveAppBuild, *imported.Build, &build); err != nil {
		return build, err
	}
	if len(build.UnsupportedReasons) != 0 {
		return build, errors.New(strings.Join(build.UnsupportedReasons, "; "))
	}
	return build, nil
}

func imageRepository(name, grant string, env []string, client *http.Client) (*remote.Repository, error) {
	repository, err := remote.NewRepository(name)
	if err != nil {
		return nil, err
	}
	credential := auth.StaticCredential(repository.Reference.Registry, auth.Credential{Username: protocol.UploadUsername, Password: grant})
	if grant == "" {
		if credential, err = typegen.DockerCredential(env); err != nil {
			return nil, err
		}
	}
	repository.Client = &auth.Client{Client: cmp.Or(client, retry.DefaultClient), Cache: auth.NewCache(), Credential: credential}
	return repository, nil
}

func pushTypeMetadata(ctx context.Context, repository *remote.Repository, metadata *typegen.Metadata, documents map[string]*typegen.Document) (ocispec.Descriptor, string, error) {
	own, err := typegen.NewDocument(metadata)
	if err != nil {
		return ocispec.Descriptor{}, "", err
	}
	var layers []ocispec.Descriptor
	push := func(doc *typegen.Document) error {
		layer, err := oras.PushBytes(ctx, repository, ociimage.ContractMediaType, doc.Data)
		layers = append(layers, layer)
		return err
	}
	if err := push(own); err != nil {
		return ocispec.Descriptor{}, "", err
	}
	for _, alias := range slices.Sorted(maps.Keys(metadata.Requires)) {
		if err := push(documents[metadata.Requires[alias]]); err != nil {
			return ocispec.Descriptor{}, "", err
		}
	}
	descriptor, err := oras.PackManifest(ctx, repository, oras.PackManifestVersion1_1, ociimage.ContractMediaType, oras.PackManifestOptions{
		Layers: layers, ManifestAnnotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"},
	})
	descriptor.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	return descriptor, own.Digest, err
}

func imageExpectations(ctx context.Context, image string, binding bool, options buildOptions) (string, map[string]*typegen.Metadata, error) {
	repository, err := typegen.ImageRepository(image, options.Env, cmp.Or(options.HTTPClient, retry.DefaultClient))
	var descriptor ocispec.Descriptor
	if err == nil {
		if descriptor, err = repository.Resolve(ctx, image); err != nil {
			err = fmt.Errorf("resolve %s: %w", image, err)
		}
	}
	if err != nil {
		return "", nil, err
	}
	pinned := repository.Reference.String() + "@" + descriptor.Digest.String()
	own, err := typegen.ReadDocument(ctx, repository, descriptor)
	if own == nil || err != nil {
		return pinned, nil, err
	}
	if binding && own.Schema != nil {
		if err := typegen.ValidateBinding(own.Schema); err != nil {
			return "", nil, fmt.Errorf("%s: %w", image, err)
		}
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

func snapshotSource(app manifestApp, destination string) (string, error) {
	dir, err := clientConfigDir("")
	if err != nil {
		return "", err
	}
	if clientutil.PathInside(filepath.Join(dir, "tls"), app.Path) {
		return "", fmt.Errorf("build context for %s must not contain Holon's certificate authority directory", app.Name)
	}
	return typegen.SnapshotSource(app.Name, app.Path, destination)
}

func sourceAppEntry(app manifestApp, root string) (string, error) {
	entry, err := typegen.SourceEntry(root)
	if err != nil {
		return "", err
	}
	ext := filepath.Ext(entry)
	var pkg typegen.PackageJSON
	if !app.resolved.stdio && (ext == ".ts" || ext == ".js") {
		if data, readErr := os.ReadFile(filepath.Join(root, "package.json")); readErr == nil {
			err = json.Unmarshal(data, &pkg)
		} else if !errors.Is(readErr, fs.ErrNotExist) {
			err = readErr
		}
		if err != nil {
			return "", err
		}
	}
	if app.resolved.stdio || pkg.Launches() || !slices.Contains([]string{".py", ".ts", ".js"}, ext) {
		return "", fmt.Errorf("%s: holon dev and holon deploy run an app from a server.py, server.ts or server.js entry; ship it as an image: app", app.Name)
	}
	return entry, nil
}
