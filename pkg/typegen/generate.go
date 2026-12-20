package typegen

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/opencontainers/go-digest"
)

const unversioned = "0.0.0"

type SignIn func(ctx context.Context, resource string) (string, error)

type Options struct {
	Env            []string
	HTTPClient     *http.Client
	Stdout, Stderr io.Writer
	SignIn         SignIn
	// Run runs one server through its language's contract runner, toolingDir/<language>/runner.mjs or
	// extract.py, with args (ROOT ENTRY EXTENSIONS CLIENTS METHODS...), copying the runner's stdout to
	// stdout. A failure the runner reports is a *RunnerError. It defaults to the host's Node.js or
	// Python interpreter, which runs the server in its own directory and stops it after 30 seconds.
	Run func(ctx context.Context, language, toolingDir string, args []string, stdout io.Writer) error
}

func (o Options) defaults() Options {
	o.HTTPClient = cmp.Or(o.HTTPClient, &http.Client{Timeout: 30 * time.Second})
	o.Stdout, o.Stderr = cmp.Or(o.Stdout, io.Discard), cmp.Or(o.Stderr, io.Discard)
	return o
}

type preparedSource struct {
	origin, entry string
	metadata      *Metadata
	server        *mcpregistry.Descriptor
}

func (s *preparedSource) language() string { return entryLanguages[filepath.Ext(s.entry)] }

func (s *preparedSource) extract(result *Served) error {
	contract, err := listCatalog(result.Capabilities, result.pages)
	if err != nil {
		return fmt.Errorf("%s: %w", s.origin, err)
	}
	s.metadata.Schema = contract
	if s.metadata.Identity == (Identity{}) {
		descriptor, err := parseDescriptor(result.ServerInfo)
		if err != nil {
			return fmt.Errorf("%s: %w; declare the server's name, version and description in its MCP constructor, or add a server.json", s.origin, err)
		}
		s.metadata.Identity, s.server = Identity{Name: descriptor.Name, Version: descriptor.Version}, descriptor
	}
	return nil
}

type preparedConsumer struct {
	Consumer
	server   *preparedSource
	packages map[string]map[string][]byte // files by target
	document *Document
}

// Prepared holds each consumer's generated clients and the documents they pin; preparation never
// modifies consumers.
type Prepared struct {
	consumers []*preparedConsumer
	documents map[string]*Document
}

func (p *Prepared) consumer(name string) *preparedConsumer {
	if i := slices.IndexFunc(p.consumers, func(c *preparedConsumer) bool { return c.Name == name }); i >= 0 {
		return p.consumers[i]
	}
	return nil
}

// Metadata returns each consumer's own contract document (identity, extracted contract and the
// expectations it holds of its sources) by consumer name.
func (p *Prepared) Metadata() map[string]*Metadata {
	result := make(map[string]*Metadata, len(p.consumers))
	for _, c := range p.consumers {
		result[c.Name] = c.document.Metadata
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
	origin, entry, err := serverEntry(path.Dir)
	if err != nil {
		return nil, err
	}
	s := &preparedSource{origin: origin, entry: entry, metadata: &Metadata{}}
	switch descriptor, err := readDescriptor(origin); {
	case err != nil:
		return nil, err
	case descriptor != nil:
		s.metadata.Identity, s.server = Identity{Name: descriptor.Name, Version: descriptor.Version}, descriptor
	case s.language() == "go":
		return nil, fmt.Errorf("%s: a Go server source needs a server.json beside its entry", origin)
	}
	if path.Served != nil && s.language() != "go" {
		err = s.extract(path.Served)
	}
	return s, err
}

func uniquePaths(consumers []Consumer) iter.Seq[Path] {
	return func(yield func(Path) bool) {
		seen := map[string]bool{}
		for _, c := range consumers {
			for _, source := range append([]Source{{Server: c.Server}}, c.Sources...) {
				if path, _ := source.Server.(Path); path.Dir != "" && !seen[path.Dir] {
					seen[path.Dir] = true
					if !yield(path) {
						return
					}
				}
			}
		}
	}
}

type fetch struct {
	document *Document
	err      error
}

type preparer struct {
	*Prepared
	paths    map[string]*preparedSource
	fetched  map[string]*fetch
	visiting map[*preparedConsumer]bool
}

// Prepare extracts every path source once, resolves every other source once, and
// generates the client files for each consumer and target. Nothing is written to the consumers.
func Prepare(ctx context.Context, consumers []Consumer, options Options) (*Prepared, error) {
	o := options.defaults()
	p := &preparer{
		Prepared: &Prepared{consumers: make([]*preparedConsumer, len(consumers)), documents: map[string]*Document{}},
		paths:    map[string]*preparedSource{}, fetched: map[string]*fetch{}, visiting: map[*preparedConsumer]bool{},
	}
	ctx, cancel := context.WithCancel(ctx)
	var group sync.WaitGroup
	for _, c := range consumers {
		for _, source := range c.Sources {
			switch source.Server.(type) {
			case Registry, Endpoint:
				if _, started := p.fetched[source.key()]; !started {
					result := &fetch{}
					p.fetched[source.key()] = result
					group.Go(func() { result.document, result.err = ResolveDocument(ctx, source, o) })
				}
			}
		}
	}
	defer group.Wait()
	defer cancel()
	var paths []*preparedSource
	for path := range uniquePaths(consumers) {
		s, err := prepareSource(path)
		if err != nil {
			return nil, err
		}
		p.paths[path.Dir], paths = s, append(paths, s)
	}
	for i, c := range consumers {
		p.consumers[i] = &preparedConsumer{Consumer: c, server: p.paths[c.Server.Dir], packages: map[string]map[string][]byte{}}
	}
	if err := extractSources(ctx, paths, o, true); err != nil {
		return nil, err
	}
	group.Wait()
	for _, c := range p.consumers {
		if err := p.prepareConsumer(ctx, c); err != nil {
			return nil, err
		}
	}
	return p.Prepared, nil
}

func (p *preparer) resolve(ctx context.Context, source Source) (*Document, error) {
	switch server := source.Server.(type) {
	case Path:
		dependency := p.paths[server.Dir]
		for _, consumer := range p.consumers {
			if consumer.server != nil && consumer.server.origin == dependency.origin {
				if err := p.prepareConsumer(ctx, consumer); err != nil {
					return nil, err
				}
				return consumer.document, nil
			}
		}
		return NewDocument(dependency.metadata)
	case *Document:
		return server, nil
	case OpenAPI:
		return compileOpenAPI(ctx, server)
	}
	if fetched := p.fetched[source.key()]; fetched.err != nil {
		return nil, fmt.Errorf("%s: %w", source.Server, fetched.err)
	} else {
		return fetched.document, nil
	}
}

func (p *preparer) prepareConsumer(ctx context.Context, c *preparedConsumer) error {
	if c.document != nil {
		return nil
	}
	if p.visiting[c] {
		return fmt.Errorf("contract dependency cycle at %s", c.Name)
	}
	p.visiting[c] = true
	identity := Identity{Name: c.Name, Version: unversioned}
	var schema *Contract
	if c.server != nil {
		if !clientutil.LexicallyInside(c.server.origin, c.Dir) {
			return fmt.Errorf("%s: own server %s is outside %s", c.Name, c.server.origin, c.Dir)
		}
		identity, schema = c.server.metadata.Identity, c.server.metadata.Schema
	} else if descriptor, err := readDescriptor(c.Dir); err != nil {
		return err
	} else if descriptor != nil {
		identity = Identity{Name: descriptor.Name, Version: descriptor.Version}
	} else if manifest, err := manifestIdentity(c.Dir, c.Targets); err != nil {
		return err
	} else if manifest.Name != "" {
		identity = manifest
	}
	own := &Metadata{Identity: identity, Schema: schema, Requires: map[string]string{}}
	contracts, aliases := map[string]*Contract{}, map[string]Server{}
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
		aliases[alias], contracts[alias], own.Requires[alias], p.documents[metadata.Digest] = source.Server, metadata.Schema, metadata.Digest, metadata
	}
	document, err := NewDocument(own)
	if err != nil {
		return err
	}
	for _, target := range c.Targets {
		if c.packages[target], err = c.clients(target, own, contracts); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	p.documents[document.Digest], c.document = document, document
	return nil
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
			pkg, node := NodePackages[target]
			if node && installedRuntime(c.Dir, pkg) != nil || target == TargetPy && pythonEnvironment(c.Dir) == "" {
				_, err := Install(ctx, c.Dir, options)
				if node {
					err = cmp.Or(err, installedRuntime(c.Dir, pkg))
				}
				if err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
			}
		}
	}
	for path := range uniquePaths(consumers) {
		origin, _, err := serverEntry(path.Dir)
		if err == nil {
			_, err = SnapshotSource(origin, origin, "")
		}
		if err != nil {
			return err
		}
	}
	prepared, err := Prepare(ctx, consumers, options)
	if err != nil {
		return err
	}
	return prepared.Write(options.defaults().Stdout)
}

// Write writes every consumer's slots and reports each written target on stdout. Callers hold AcquireLocks,
// run MapClients and install dependencies before Prepare.
func (p *Prepared) Write(stdout io.Writer) error {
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
	if c := p.consumer(consumer); c != nil {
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
