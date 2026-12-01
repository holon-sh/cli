package typegen

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	flong "github.com/holon-sh/flong/go"
	"github.com/holon-sh/protocol"
	"github.com/opencontainers/go-digest"
)

// unversioned stands in when no source names a version.
const unversioned = "0.0.0"

type SignIn func(ctx context.Context, resource string) (string, error)

type Options struct {
	Env            []string
	HTTPClient     *http.Client
	Stdout, Stderr io.Writer
	SignIn         SignIn
	// Run runs one server through its language's contract runner, toolingDir/<language>/runner.mjs or
	// extract.py, with args (contract ROOT ENTRY), copying the runner's stdout to stdout. A failure the
	// runner reports is a *RunnerError. It defaults to the host's Node.js or Python interpreter, which
	// runs the server in its own directory and stops it after 30 seconds.
	Run func(ctx context.Context, language, toolingDir string, args []string, stdout io.Writer) error
}

func (o Options) defaults() Options {
	o.HTTPClient = cmp.Or(o.HTTPClient, &http.Client{Timeout: 30 * time.Second})
	o.Stdout = cmp.Or(o.Stdout, io.Discard)
	o.Stderr = cmp.Or(o.Stderr, io.Discard)
	return o
}

type preparedSource struct {
	origin, entry, language string
	metadata                *flong.Metadata
	server                  *mcpregistry.Descriptor
}

func (s *preparedSource) extract(result *Served) error {
	contract, err := listCatalog(result.Capabilities, result.pages)
	if err != nil {
		return fmt.Errorf("%s: %w", s.origin, err)
	}
	s.metadata.Schema = contract
	if s.metadata.Identity == (flong.Identity{}) {
		descriptor, err := parseDescriptor(result.ServerInfo)
		if err != nil {
			return fmt.Errorf("%s: %w; declare the server's name, version and description in its MCP constructor, or add a server.json", s.origin, err)
		}
		s.metadata.Identity, s.server = flong.Identity{Name: descriptor.Name, Version: descriptor.Version}, descriptor
	}
	return nil
}

type preparedConsumer struct {
	Consumer
	server   *preparedSource
	metadata *flong.Metadata
	packages map[string]map[string][]byte // files by target
	document *Document
}

// Prepared holds each consumer's generated clients and the documents they pin; preparation never
// modifies consumers.
type Prepared struct {
	consumers   []*preparedConsumer
	firstByName map[string]*preparedConsumer
	documents   map[string]*Document
}

type preparation struct {
	*Prepared
	paths         map[string]*preparedSource
	firstByOrigin map[string]*preparedConsumer
	// fetched holds each registry and endpoint source's resolution, keyed by source.
	fetched map[string]*fetch
}

type fetch struct {
	document *Document
	err      error
}

// fetchSources resolves each distinct registry and endpoint source concurrently. The returned
// function waits for every resolution and returns them by source key.
func fetchSources(ctx context.Context, consumers []Consumer, o Options) func() map[string]*fetch {
	fetched := map[string]*fetch{}
	var group sync.WaitGroup
	for _, c := range consumers {
		for _, source := range c.Sources {
			switch source.Server.(type) {
			case Registry, Endpoint:
				if _, started := fetched[source.key()]; !started {
					result := &fetch{}
					fetched[source.key()] = result
					group.Go(func() { result.document, result.err = ResolveDocument(ctx, source, o) })
				}
			}
		}
	}
	return func() map[string]*fetch {
		group.Wait()
		return fetched
	}
}

// Metadata returns each consumer's own contract document (identity, extracted contract and the
// expectations it holds of its sources) by consumer name.
func (p *Prepared) Metadata() map[string]*flong.Metadata {
	result := map[string]*flong.Metadata{}
	for _, c := range p.consumers {
		result[c.Name] = c.metadata
	}
	return result
}

// Servers returns how each consumer's own server describes itself, by consumer name.
func (p *Prepared) Servers() map[string]*mcpregistry.Descriptor {
	result := map[string]*mcpregistry.Descriptor{}
	for _, c := range p.consumers {
		if c.server != nil {
			result[c.Name] = c.server.server
		}
	}
	return result
}

// Documents returns the own and dependency documents by digest, preserving fetched bytes.
func (p *Prepared) Documents() map[string]*Document { return maps.Clone(p.documents) }

func prepareSource(path Path) (*preparedSource, error) {
	origin, entry, language, err := serverEntry(path.Dir)
	if err != nil {
		return nil, err
	}
	s := &preparedSource{origin: origin, entry: entry, language: language, metadata: &flong.Metadata{}}
	descriptor, err := readDescriptor(origin)
	switch {
	case err != nil:
		return nil, err
	case descriptor != nil:
		s.metadata.Identity, s.server = flong.Identity{Name: descriptor.Name, Version: descriptor.Version}, descriptor
	case language == "go":
		return nil, fmt.Errorf("%s: a Go server source needs a server.json beside its entry", origin)
	}
	if path.Served != nil && language != "go" {
		err = s.extract(path.Served)
	}
	return s, err
}

// Prepare extracts every path source once, resolves every other source once, and
// generates the client files for each consumer and target. Nothing is written to the consumers.
func Prepare(ctx context.Context, consumers []Consumer, options Options) (*Prepared, error) {
	o := options.defaults()
	root, err := os.MkdirTemp("", "holon-types-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	p := &preparation{
		Prepared: &Prepared{
			consumers:   make([]*preparedConsumer, 0, len(consumers)),
			firstByName: make(map[string]*preparedConsumer, len(consumers)),
			documents:   map[string]*Document{},
		},
		paths:         map[string]*preparedSource{},
		firstByOrigin: map[string]*preparedConsumer{},
	}
	// Registry and endpoint sources are fetched while path sources are extracted, and stopped when
	// preparation fails.
	ctx, cancel := context.WithCancel(ctx)
	fetched := fetchSources(ctx, consumers, o)
	defer fetched()
	defer cancel()
	var paths []*preparedSource
	for _, c := range consumers {
		pc := &preparedConsumer{Consumer: c, packages: map[string]map[string][]byte{}}
		p.consumers = append(p.consumers, pc)
		if p.firstByName[c.Name] == nil {
			p.firstByName[c.Name] = pc
		}
		for _, source := range append([]Source{{Server: c.Server}}, c.Sources...) {
			path, _ := source.Server.(Path)
			if _, done := p.paths[path.Dir]; path.Dir == "" || done {
				continue
			}
			s, err := prepareSource(path)
			if err != nil {
				return nil, err
			}
			p.paths[path.Dir] = s
			paths = append(paths, s)
		}
		pc.server = p.paths[c.Server.Dir]
		if server := pc.server; server != nil && p.firstByOrigin[server.origin] == nil {
			p.firstByOrigin[server.origin] = pc
		}
	}
	if err = extractSources(ctx, root, paths, o, true); err != nil {
		return nil, err
	}
	p.fetched = fetched()
	for _, c := range p.consumers {
		if err = p.prepareConsumer(ctx, c); err != nil {
			return nil, err
		}
	}
	return p.Prepared, nil
}

func (p *preparation) resolve(ctx context.Context, source Source) (*Document, error) {
	switch server := source.Server.(type) {
	case Path:
		dependency := p.paths[server.Dir]
		if consumer := p.firstByOrigin[dependency.origin]; consumer != nil {
			if err := p.prepareConsumer(ctx, consumer); err != nil {
				return nil, err
			}
			return consumer.document, nil
		}
		return NewDocument(dependency.metadata)
	case *Document:
		return server, nil
	case OpenAPI:
		return compileOpenAPI(ctx, server)
	}
	fetched := p.fetched[source.key()]
	if fetched.err != nil {
		return nil, fmt.Errorf("%s: %w", source.Server, fetched.err)
	}
	return fetched.document, nil
}

func (p *preparation) prepareConsumer(ctx context.Context, c *preparedConsumer) error {
	if c.document != nil {
		return nil
	}
	// Metadata exists while visiting dependencies; a document marks completion.
	if c.metadata != nil {
		return fmt.Errorf("contract dependency cycle at %s", c.Name)
	}
	identity := flong.Identity{Name: c.Name, Version: unversioned}
	var schema *flong.Contract
	if c.server != nil {
		if !lexicallyInside(c.server.origin, c.Dir) {
			return fmt.Errorf("%s: own server %s is outside %s", c.Name, c.server.origin, c.Dir)
		}
		identity, schema = c.server.metadata.Identity, c.server.metadata.Schema
	} else if descriptor, err := readDescriptor(c.Dir); err != nil {
		return err
	} else if descriptor != nil {
		identity = flong.Identity{Name: descriptor.Name, Version: descriptor.Version}
	} else if manifest, err := manifestIdentity(c.Dir, c.Targets); err != nil {
		return err
	} else if manifest.Name != "" {
		identity = manifest
	}
	c.metadata = &flong.Metadata{Identity: identity, Schema: schema, Requires: map[string]string{}}
	request := flong.GenerateRequest{Identity: identity, Requires: map[string]flong.Identity{}, Contracts: map[string]*flong.Contract{}, App: c.Name}
	aliases := map[string]Server{}
	for _, source := range c.Sources {
		metadata, err := p.resolve(ctx, source)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		if metadata.Schema == nil {
			return fmt.Errorf("%s: %s has no contract", c.Name, source.Server)
		}
		alias := cmp.Or(source.Alias, ServerKey(metadata.Identity.Name))
		if !appName.MatchString(alias) {
			return fmt.Errorf("%s: cannot derive a client name from %q; write ALIAS=%s", c.Name, metadata.Identity.Name, source.Server)
		}
		if prior, taken := aliases[alias]; taken {
			return fmt.Errorf("%s: %s and %s both become apps.%s; write ALIAS= for one of them", c.Name, prior, source.Server, alias)
		}
		aliases[alias] = source.Server
		request.Requires[alias] = metadata.Identity
		request.Contracts[alias] = metadata.Schema
		c.metadata.Requires[alias] = metadata.Digest
		p.documents[metadata.Digest] = metadata
	}
	for _, target := range c.Targets {
		files, err := generateTypes(target, request, c.metadata, c.Alias, c.server != nil || c.ServerUnread)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		c.packages[target] = files
	}
	document, err := NewDocument(c.metadata)
	if err != nil {
		return err
	}
	p.documents[document.Digest] = document
	c.document = document
	return nil
}

var typTargets = map[string]flong.Target{TargetTS: flong.TargetNode, TargetUI: flong.TargetBrowser, TargetPy: flong.TargetPython, TargetGo: flong.TargetGo}

func generateTypes(target string, request flong.GenerateRequest, own *flong.Metadata, alias string, server bool) (map[string][]byte, error) {
	request.Target = typTargets[target]
	switch {
	case server && (target == TargetTS || target == TargetPy):
		if alias = cmp.Or(alias, request.App); !appName.MatchString(alias) {
			return nil, fmt.Errorf("cannot derive a client name for the own server from %q; write ALIAS=<own server>", alias)
		}
		request.Own, request.OwnTools = alias, cmp.Or(own.Schema, &flong.Contract{})
	case target == TargetUI && own.Schema != nil:
		alias = cmp.Or(alias, ServerKey(own.Identity.Name), "app")
		if _, exists := request.Contracts[alias]; exists {
			return nil, fmt.Errorf("own client %s conflicts with a dependency alias", alias)
		}
		request.Own, request.Endpoint = alias, protocol.AppPath(request.App)
		request.Requires, request.Contracts = maps.Clone(request.Requires), maps.Clone(request.Contracts)
		request.Requires[alias], request.Contracts[alias] = own.Identity, own.Schema
	}
	return flong.Generate(request)
}

// Generate maps #holon-sh and #holon-ui to the clients in package.json, installs missing declared
// SDK runtimes with the project's package manager, refuses a path source that links outside itself,
// prepares clients, and writes the project slots.
func Generate(ctx context.Context, consumers []Consumer, options Options) error {
	release, err := AcquireLocks(consumers)
	if err != nil {
		return err
	}
	defer release()
	if err := MapClients(consumers, options); err != nil {
		return err
	}
	for _, c := range consumers {
		for _, target := range c.Targets {
			if c.installed(target) == nil {
				continue
			}
			_, err := Install(ctx, c.Dir, options)
			if target != TargetPy {
				err = cmp.Or(err, c.installed(target))
			}
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
		}
	}
	checked := map[string]bool{}
	for _, c := range consumers {
		for _, source := range append([]Source{{Server: c.Server}}, c.Sources...) {
			path, _ := source.Server.(Path)
			if path.Dir == "" || checked[path.Dir] {
				continue
			}
			checked[path.Dir] = true
			origin, _, _, err := serverEntry(path.Dir)
			if err == nil {
				_, err = SnapshotSource(origin, origin, "")
			}
			if err != nil {
				return err
			}
		}
	}
	prepared, err := Prepare(ctx, consumers, options)
	if err != nil {
		return err
	}
	return prepared.Write(options.defaults().Stdout)
}

// Write validates all consumer slots before writing any of them, then reports each written target on
// stdout. Callers hold AcquireLocks and install dependencies before Prepare.
func (p *Prepared) Write(stdout io.Writer) error {
	for _, c := range p.consumers {
		for _, target := range c.Targets {
			if err := validateSlot(c.Dir, target); err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
		}
	}
	for _, c := range p.consumers {
		if err := c.write(c.Dir); err != nil {
			return err
		}
		for _, target := range c.Targets {
			fmt.Fprintf(stdout, "%s: generated %s types\n", c.Name, target)
		}
	}
	return nil
}

// WriteClients writes a consumer's clients into dir, and nothing for an unknown one. It refuses to
// overwrite files it did not generate.
func (p *Prepared) WriteClients(consumer, dir string) error {
	if c := p.firstByName[consumer]; c != nil {
		return c.write(dir)
	}
	return nil
}

func (c *preparedConsumer) write(dir string) error {
	for _, target := range c.Targets {
		if err := writeSlot(dir, target, c.packages[target]); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	return nil
}

// AcquireLocks locks each consumer directory until the returned release function is called. A
// failure releases every acquired lock.
func AcquireLocks(consumers []Consumer) (func(), error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	directory := filepath.Join(cache, "holon", "type-locks")
	if err = os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, c := range consumers {
		real, err := filepath.EvalSymlinks(c.Dir)
		if err != nil {
			return nil, err
		}
		paths[real] = true
	}
	var locks []*flock.Flock
	release := func() {
		for _, lock := range locks {
			_ = lock.Unlock()
		}
	}
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		lock := flock.New(filepath.Join(directory, digest.FromString(path).Encoded()+".lock"))
		ok, err := lock.TryLock()
		if err == nil && !ok {
			err = fmt.Errorf("%s is already managed by another holon command; stop it before changing dependency bindings", path)
		}
		if err != nil {
			release()
			return nil, err
		}
		locks = append(locks, lock)
	}
	return release, nil
}
