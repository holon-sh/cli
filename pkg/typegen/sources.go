// Package typegen turns MCP server sources into typed clients written into the projects that call them.
//
// A Consumer is a project directory that receives clients for the servers it names as Sources.
// Sources can be supplied explicitly or read from sh.holon.requires with DeclaredSources.
// The caller chooses which targets receive them; unresolved sources are errors. Connect opens a
// session with a source's running server instead.
package typegen

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
)

const dockerignoreFile = ".dockerignore"

// appName constrains aliases and target names: a DNS label usable as apps.<alias>.
var appName = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

// Targets name the language and runtime a consumer receives clients for; slots names where they go.
const (
	TargetTS = "ts"
	TargetUI = "ui"
	TargetPy = "py"
	TargetGo = "go"
)

var NodePackages = map[string]string{TargetTS: "holon-sh", TargetUI: "holon-ui"}

// Manifests are the files that declare each target's runtime dependency.
var Manifests = map[string]string{TargetTS: "package.json", TargetUI: "package.json", TargetPy: "pyproject.toml", TargetGo: "go.mod"}

// Source is one MCP server whose contract becomes a client, supplied explicitly or declared in
// sh.holon.requires.
type Source struct {
	// Alias names the client (apps.<alias>). Empty derives it: the last segment of the server's
	// name (example.com/orders → orders), or the live server's serverInfo name for an Endpoint.
	Alias  string
	Server Server
}

// Server is where a contract comes from: a Path, an Endpoint, a Registry, an OpenAPI or a *Document.
type Server interface{ server() }

// Path is the absolute path of a server entry file, or of a directory holding exactly one.
type Path struct {
	Dir string
	// Served is what its running server answered, when it already has.
	Served *Served
}

// Endpoint is a live MCP endpoint; with an Alias, <ALIAS>_MCP_TOKEN supplies a bearer token for its origin.
type Endpoint string

// Registry is an MCP registry server version, read from its OCI package's document or its streamable-http remote.
type Registry protocol.RegistryRef

// OpenAPI is the absolute path of an OpenAPI document, compiled where the generator runs: its tools
// are the ones om serves for it, and its response schemas type their results.
type OpenAPI string

func (p Path) String() string      { return p.Dir }
func (r Registry) String() string  { return r.Name + "@" + r.Version }
func (d *Document) String() string { return d.Identity.String() }
func (Path) server()               {}
func (Endpoint) server()           {}
func (Registry) server()           {}
func (OpenAPI) server()            {}
func (*Document) server()          {}

var registryPath = regexp.MustCompile(`^/v0(?:\.1)?/servers/([^/]+)/versions/([^/]+)$`)

// ParseSource reads one [ALIAS=]PATH or URL argument. Paths are resolved against the working directory.
// A URL is an MCP endpoint or registry server version, a path ending in .json, .yaml or .yml is an
// OpenAPI document, and any other path is a server entry or its directory.
func ParseSource(arg string) (Source, error) {
	var source Source
	if alias, rest, ok := strings.Cut(arg, "="); ok && appName.MatchString(alias) {
		source.Alias, arg = alias, rest
	}
	if arg == "" {
		return source, errors.New("a server path or URL is required")
	}
	path, err := filepath.Abs(arg)
	source.Server = Path{Dir: path}
	if slices.Contains([]string{".json", ".yaml", ".yml"}, filepath.Ext(path)) {
		source.Server = OpenAPI(path)
	}
	if u, parseErr := url.Parse(arg); parseErr == nil && (u.Scheme == "http" || u.Scheme == "https") {
		if m := registryPath.FindStringSubmatch(u.EscapedPath()); m != nil {
			name, _ := url.PathUnescape(m[1])
			version, _ := url.PathUnescape(m[2])
			ref := protocol.RegistryRef{Name: name, Version: version, Registry: u.Scheme + "://" + u.Host}
			source.Server, err = Registry(ref), validRegistryRef(ref)
		} else {
			source.Server, err = Endpoint(arg), mcpregistry.ValidateEndpoint(arg)
		}
	}
	if len(source.Alias) > 49 {
		err = fmt.Errorf("alias %q must be a DNS label of at most 49 characters", source.Alias)
	}
	return source, err
}

// key identifies a fetched source (a registry version, or an endpoint with the alias that names its
// token), so it resolves once per Prepare; path and document sources never reach it.
func (s Source) key() string {
	if r, ok := s.Server.(Registry); ok {
		return "registry:" + protocol.RegistryRef(r).RegistryURL() + "#" + r.String()
	}
	return "endpoint:" + s.Alias + "=" + string(s.Server.(Endpoint))
}

// Consumer is a project directory that receives typed clients.
type Consumer struct {
	// Name labels output, and names the consumer's endpoint and, without an Alias, its own client.
	Name string
	// Dir is the absolute project directory.
	Dir string
	// Server is the consumer's own MCP server, inside Dir, or empty for none. It supplies the
	// consumer's identity, contract (Metadata) and check configuration.
	Server       Path
	Alias        string
	ServerUnread bool
	// Targets are the clients to write.
	// A server can have no targets when only its contract is needed.
	Targets []string
	// Sources are the servers that become apps.<alias> clients.
	Sources []Source
}

// serverEntry resolves a path source: path is an entry file, or a directory holding exactly one of
// server.py, src/server.py, server.ts, src/server.ts, server.js, src/server.js (and server.go).
// It returns the application root (the directory above src/) and the entry relative to it.
func serverEntry(path string) (root, entry string, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", "", err
	}
	if info.IsDir() {
		root = path
		if entry, err = SourceEntry(root); err != nil {
			return "", "", fmt.Errorf("%s: %w", path, err)
		}
		if entry == "" {
			return "", "", fmt.Errorf("%s has no server entry: expected one of %s", path, strings.Join(entryFiles, ", "))
		}
	} else {
		if !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("server entry must be a regular file: %s", path)
		}
		root = filepath.Dir(path)
		entry = filepath.Base(path)
		if filepath.Base(root) == "src" {
			root = filepath.Dir(root)
			entry = "src/" + entry
		}
		if !slices.Contains(entryFiles, entry) {
			return "", "", fmt.Errorf("%s is not a server entry: expected one of %s", path, strings.Join(entryFiles, ", "))
		}
	}
	return root, filepath.ToSlash(entry), nil
}

var entryLanguages = map[string]string{".py": "python", ".ts": "typescript", ".js": "typescript", ".go": "go"}

var notKey = regexp.MustCompile(`[^a-z0-9-]+`)

// ServerKey is the client name derived from a server name: its last segment, lower-cased, with
// runs of other characters as hyphens, trimmed to a 49-character label.
func ServerKey(serverName string) string {
	key := serverName[strings.LastIndex(serverName, "/")+1:]
	key = strings.Trim(notKey.ReplaceAllString(strings.ToLower(key), "-"), "-")
	return strings.TrimRight(key[:min(len(key), 49)], "-")
}

var (
	serverMention     = regexp.MustCompile(`(?i)mcp|modelcontextprotocol|holon[-_]sh`)
	serverNamePattern = regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`)
	wildcardVersion   = regexp.MustCompile(`(^|\.)[xX](\.|$)`)
)

func ValidServerName(name string) bool {
	return len(name) <= 200 && serverNamePattern.MatchString(name)
}

func validRegistryRef(r protocol.RegistryRef) error {
	if !ValidServerName(r.Name) {
		return errors.New("server name must have the form namespace/name")
	}
	if len(r.Version) > 255 || strings.ContainsAny(r.Version, "^~<>=*| \t\r\n") || wildcardVersion.MatchString(r.Version) {
		return errors.New("server version must be exact; ranges and latest are unsupported")
	}
	return r.Validate()
}

func validateLocalDescriptor(d *mcpregistry.Descriptor) error {
	if err := validRegistryRef(protocol.RegistryRef{Name: d.Name, Version: d.Version}); err != nil {
		return err
	}
	if n := utf8.RuneCountInString(d.Description); n < 1 || n > 100 {
		return errors.New("server description must contain 1 to 100 characters")
	}
	return nil
}

func parseDescriptor(data []byte) (*mcpregistry.Descriptor, error) {
	if len(data) > mcpregistry.MaxDescriptorBytes {
		return nil, errors.New("server descriptor exceeds 1 MiB")
	}
	d, err := mcpregistry.ParseLocalDescriptor(data)
	if err == nil {
		err = validateLocalDescriptor(d)
	}
	return d, err
}

func readDescriptor(dir string) (*mcpregistry.Descriptor, error) {
	path := filepath.Join(dir, "server.json")
	d, err := mcpregistry.ReadLocalDescriptor(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = validateLocalDescriptor(d)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

// AppConsumer is the consumer for the app kept in dir, without its dependencies: the slots its SDK
// dependencies declare and its own MCP server, kept in dir or dir/server as the directory holding its
// entry. Only an entry that mentions MCP counts, since a project can keep a plain web server under the
// same file name, and more than one is an error. It returns nil for an app with neither, which has
// nothing to generate or check.
func AppConsumer(name, dir string) (*Consumer, error) {
	targets, err := DeclaredTargets(dir)
	if err != nil {
		return nil, err
	}
	var own Path
	for _, root := range []string{dir, filepath.Join(dir, "server")} {
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		entry, err := SourceEntry(root)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", root, err)
		}
		if entry == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, entry))
		if err != nil {
			return nil, err
		}
		if !serverMention.Match(data) {
			continue
		}
		if own.Dir != "" {
			return nil, fmt.Errorf("keep exactly one server entry (found them in %s and %s)", own, root)
		}
		own = Path{Dir: root}
	}
	if len(targets) == 0 && own.Dir == "" {
		return nil, nil
	}
	return &Consumer{Name: name, Dir: dir, Targets: targets, Server: own}, nil
}

// Requires returns the dependencies the server.json in dir declares in sh.holon.requires, by alias.
func Requires(dir string) (map[string]mcpregistry.Requirement, error) {
	d, err := readDescriptor(dir)
	if err != nil || d == nil {
		return nil, err
	}
	return d.Requires, nil
}

// RequiredSource is the source an sh.holon.requires entry names: path when given, else its URL or registry version.
func RequiredSource(alias string, r mcpregistry.Requirement, path Path) (Source, error) {
	source := Source{Alias: alias}
	var err error
	switch {
	case path.Dir != "":
		source.Server = path
	case r.URL != "":
		source.Server, err = Endpoint(r.URL), mcpregistry.ValidateEndpoint(r.URL)
	case r.Name != "":
		source.Server, err = Registry(r.RegistryRef), validRegistryRef(r.RegistryRef)
	default:
		return source, fmt.Errorf("dependency %s has no server to read outside holon dev and holon deploy, which read it from the installation: make it a path app in holon.yaml, name its source with -s, or give it a published version or url in server.json", alias)
	}
	if !appName.MatchString(alias) {
		err = fmt.Errorf("alias %q must be a DNS label of at most 49 characters", alias)
	}
	return source, err
}
