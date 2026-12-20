// Package typegen turns MCP server sources into typed clients written into the projects that call them.
//
// A Consumer is a project directory that receives clients for the servers it names as Sources.
// Sources can be supplied explicitly or read from sh.holon.requires with Requires/RequiredSource.
// The caller chooses which targets receive them; unresolved sources are errors. Connect opens a
// session with a source's running server instead.
package typegen

import (
	"errors"
	"fmt"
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

const (
	dockerignoreFile = ".dockerignore"
	TargetTS         = "ts"
	TargetUI         = "ui"
	TargetPy         = "py"
	TargetGo         = "go"
)

var (
	// appName constrains aliases and target names: a DNS label usable as apps.<alias>.
	appName           = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	registryPath      = regexp.MustCompile(`^/v0(?:\.1)?/servers/([^/]+)/versions/([^/]+)$`)
	serverNamePattern = regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`)
	wildcardVersion   = regexp.MustCompile(`(^|\.)[xX](\.|$)`)
	serverMention     = regexp.MustCompile(`(?i)mcp|modelcontextprotocol|holon[-_]sh`)
	notKey            = regexp.MustCompile(`[^a-z0-9-]+`)
	targets           = []string{TargetTS, TargetUI, TargetPy, TargetGo}
	NodePackages      = map[string]string{TargetTS: "holon-sh", TargetUI: "holon-ui"}
	Manifests         = map[string]string{TargetTS: "package.json", TargetUI: "package.json", TargetPy: "pyproject.toml", TargetGo: "go.mod"}
	entryLanguages    = map[string]string{".py": "python", ".ts": "typescript", ".js": "typescript", ".go": "go"}
)

// Source is one MCP server whose contract becomes a client, supplied explicitly or declared in sh.holon.requires.
type Source struct {
	Alias  string
	Server Server
}

// Server is where a contract comes from: a Path, an Endpoint, a Registry, an OpenAPI or a *Document.
type Server interface{ server() }

type Path struct {
	Dir    string
	Served *Served
}

type Endpoint string
type Registry protocol.RegistryRef
type OpenAPI string

func (p Path) String() string      { return p.Dir }
func (r Registry) String() string  { return r.Name + "@" + r.Version }
func (d *Document) String() string { return d.Identity.String() }
func (Path) server()               {}
func (Endpoint) server()           {}
func (Registry) server()           {}
func (OpenAPI) server()            {}
func (*Document) server()          {}

// ParseSource reads one [ALIAS=]PATH or URL argument.
func ParseSource(arg string) (Source, error) {
	var source Source
	if alias, rest, ok := strings.Cut(arg, "="); ok && appName.MatchString(alias) {
		source.Alias, arg = alias, rest
	}
	if arg == "" {
		return source, errors.New("a server path or URL is required")
	}
	path, err := filepath.Abs(arg)
	switch filepath.Ext(path) {
	case ".json", ".yaml", ".yml":
		source.Server = OpenAPI(path)
	default:
		source.Server = Path{Dir: path}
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

func (s Source) key() string {
	if r, ok := s.Server.(Registry); ok {
		return "registry:" + protocol.RegistryRef(r).RegistryURL() + "#" + r.String()
	}
	return "endpoint:" + s.Alias + "=" + string(s.Server.(Endpoint))
}

// Consumer is a project directory that receives typed clients.
type Consumer struct {
	Name, Dir    string
	Server       Path
	Alias        string
	ServerUnread bool
	Targets      []string
	Sources      []Source
}

func serverEntry(path string) (root, entry string, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", "", err
	}
	if info.IsDir() {
		if entry, err = SourceEntry(path); err != nil {
			return "", "", fmt.Errorf("%s: %w", path, err)
		}
		if entry == "" {
			return "", "", fmt.Errorf("%s has no server entry: expected one of %s", path, strings.Join(entryFiles, ", "))
		}
		return path, filepath.ToSlash(entry), nil
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("server entry must be a regular file: %s", path)
	}
	root, entry = filepath.Dir(path), filepath.Base(path)
	if filepath.Base(root) == "src" {
		root, entry = filepath.Dir(root), "src/"+entry
	}
	if !slices.Contains(entryFiles, entry) {
		return "", "", fmt.Errorf("%s is not a server entry: expected one of %s", path, strings.Join(entryFiles, ", "))
	}
	return root, filepath.ToSlash(entry), nil
}

// ServerKey is the client name derived from a server name.
func ServerKey(serverName string) string {
	key := strings.Trim(notKey.ReplaceAllString(strings.ToLower(serverName[strings.LastIndex(serverName, "/")+1:]), "-"), "-")
	return strings.TrimRight(key[:min(len(key), 49)], "-")
}

func lexicallyInside(path, root string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(relative)
}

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

func parseDescriptor(data []byte) (*mcpregistry.Descriptor, error) {
	if len(data) > mcpregistry.MaxDescriptorBytes {
		return nil, errors.New("server descriptor exceeds 1 MiB")
	}
	d, err := mcpregistry.ParseLocalDescriptor(data)
	if err != nil {
		return nil, err
	}
	if err := validRegistryRef(protocol.RegistryRef{Name: d.Name, Version: d.Version}); err != nil {
		return nil, err
	}
	if n := utf8.RuneCountInString(d.Description); n < 1 || n > 100 {
		return nil, errors.New("server description must contain 1 to 100 characters")
	}
	return d, nil
}

func readDescriptor(dir string) (*mcpregistry.Descriptor, error) {
	path := filepath.Join(dir, "server.json")
	data, err := readOptional(path)
	if err != nil || data == nil {
		return nil, err
	}
	d, err := parseDescriptor(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return d, nil
}

// AppConsumer is the consumer for the app kept in dir, without its dependencies.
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
	if !appName.MatchString(alias) || len(alias) > 49 {
		err = fmt.Errorf("alias %q must be a DNS label of at most 49 characters", alias)
	}
	return source, err
}
