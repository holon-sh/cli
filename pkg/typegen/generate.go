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
	// Run runs one server through its language's contract runner with args (ROOT ENTRY ...), copying stdout.
	Run func(ctx context.Context, language, toolingDir string, args []string, stdout io.Writer) error
}

func (o Options) defaults() Options {
	o.HTTPClient = cmp.Or(o.HTTPClient, &http.Client{Timeout: 30 * time.Second})
	o.Stdout = cmp.Or(o.Stdout, io.Discard)
	o.Stderr = cmp.Or(o.Stderr, io.Discard)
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
	packages map[string]map[string][]byte
	document *Document
}

// Prepared holds each consumer's generated clients and the documents they pin; preparation never modifies consumers.
type Prepared struct {
	consumers []*preparedConsumer
	documents map[string]*Document
}

func (p *Prepared) byName(name string) *preparedConsumer {
	if i := slices.IndexFunc(p.consumers, func(c *preparedConsumer) bool { return c.Name == name }); i >= 0 {
		return p.consumers[i]
	}
	return nil
}

func (p *Prepared) Metadata() map[string]*Metadata {
	result := make(map[string]*Metadata, len(p.consumers))
	for _, c := range p.consumers {
		result[c.Name] = c.document.Metadata
	}
	return result
}

func (p *Prepared) Servers() map[string]*mcpregistry.Descriptor {
	result := map[string]*mcpregistry.Descriptor{}
	for _, c := range p.consumers {
		if c.server != nil {
			result[c.Name] = c.server.server
		}
	}
	return result
}

func (p *Prepared) Documents() map[string]*Document { return maps.Clone(p.documents) }

func sourcePaths(consumers []Consumer) iter.Seq[Path] {
	return func(yield func(Path) bool) {
		seen := map[string]bool{}
		visit := func(s Server) bool {
			p, _ := s.(Path)
			if p.Dir == "" || seen[p.Dir] {
				return true
			}
			seen[p.Dir] = true
			return yield(p)
		}
		for _, c := range consumers {
			if !visit(c.Server) {
				return
			}
			for _, source := range c.Sources {
				if !visit(source.Server) {
					return
				}
			}
		}
	}
}

func prepareSource(path Path) (*preparedSource, error) {
	origin, entry, err := serverEntry(path.Dir)
	if err != nil {
		return nil, err
	}
	s := &preparedSource{origin: origin, entry: entry, metadata: &Metadata{}}
	descriptor, err := readDescriptor(origin)
	switch {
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

// Prepare extracts every path source once, resolves every other source once, and generates the client files.
func Prepare(ctx context.Context, consumers []Consumer, options Options) (*Prepared, error) {
	o := options.defaults()
	p := &Prepared{consumers: make([]*preparedConsumer, len(consumers)), documents: map[string]*Document{}}
	ctx, cancel := context.WithCancel(ctx)
	type fetchedResult struct {
		document *Document
		err      error
	}
	fetched := map[string]*fetchedResult{}
	var group sync.WaitGroup
	for _, c := range consumers {
		for _, source := range c.Sources {
			switch source.Server.(type) {
			case Registry, Endpoint:
				if _, started := fetched[source.key()]; !started {
					res := &fetchedResult{}
					fetched[source.key()] = res
					group.Go(func() { res.document, res.err = ResolveDocument(ctx, source, o) })
				}
			}
		}
	}
	defer group.Wait()
	defer cancel()

	pathMap := map[string]*preparedSource{}
	var pathList []*preparedSource
	for path := range sourcePaths(consumers) {
		s, err := prepareSource(path)
		if err != nil {
			return nil, err
		}
		pathMap[path.Dir] = s
		pathList = append(pathList, s)
	}
	for i, c := range consumers {
		p.consumers[i] = &preparedConsumer{Consumer: c, server: pathMap[c.Server.Dir], packages: map[string]map[string][]byte{}}
	}
	if err := extractSources(ctx, pathList, o, true); err != nil {
		return nil, err
	}
	group.Wait()

	visiting := map[*preparedConsumer]bool{}
	var prepareConsumer func(*preparedConsumer) error
	prepareConsumer = func(c *preparedConsumer) error {
		if c.document != nil {
			return nil
		}
		if visiting[c] {
			return fmt.Errorf("contract dependency cycle at %s", c.Name)
		}
		visiting[c] = true
		identity := Identity{Name: c.Name, Version: unversioned}
		var schema *Contract
		if c.server != nil {
			if !lexicallyInside(c.server.origin, c.Dir) {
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
		metadata := &Metadata{Identity: identity, Schema: schema, Requires: map[string]string{}}
		aliases := map[string]Server{}
		for _, source := range c.Sources {
			var dep *Document
			var err error
			switch server := source.Server.(type) {
			case Path:
				dependency := pathMap[server.Dir]
				if i := slices.IndexFunc(p.consumers, func(pc *preparedConsumer) bool { return pc.server != nil && pc.server.origin == dependency.origin }); i >= 0 {
					if err = prepareConsumer(p.consumers[i]); err == nil {
						dep = p.consumers[i].document
					}
				} else {
					dep, err = NewDocument(dependency.metadata)
				}
			case *Document:
				dep = server
			case OpenAPI:
				dep, err = compileOpenAPI(ctx, server)
			default:
				res := fetched[source.key()]
				if res.err != nil {
					err = fmt.Errorf("%s: %w", source.Server, res.err)
				}
				dep = res.document
			}
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
			if dep.Schema == nil {
				return fmt.Errorf("%s: %s has no contract", c.Name, source.Server)
			}
			alias := cmp.Or(source.Alias, ServerKey(dep.Identity.Name))
			if !appName.MatchString(alias) {
				return fmt.Errorf("%s: cannot derive a client name from %q; write ALIAS=%s", c.Name, dep.Identity.Name, source.Server)
			}
			if prior, taken := aliases[alias]; taken {
				return fmt.Errorf("%s: %s and %s both become apps.%s; write ALIAS= for one of them", c.Name, prior, source.Server, alias)
			}
			aliases[alias], metadata.Requires[alias], p.documents[dep.Digest] = source.Server, dep.Digest, dep
		}
		document, err := NewDocument(metadata)
		if err != nil {
			return err
		}
		for _, target := range c.Targets {
			if c.packages[target], err = c.clients(target, metadata, p.documents); err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
		}
		p.documents[document.Digest], c.document = document, document
		return nil
	}
	for _, c := range p.consumers {
		if err := prepareConsumer(c); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Generate maps #holon-sh and #holon-ui in package.json, installs missing SDK runtimes, prepares clients, and writes slots.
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
	for path := range sourcePaths(consumers) {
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

func (p *Prepared) WriteClients(consumer, dir string) error {
	if c := p.byName(consumer); c != nil {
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

// AcquireLocks locks each consumer directory until the returned release function is called.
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
