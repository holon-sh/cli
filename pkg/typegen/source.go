package typegen

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-git/go-git/v5/plumbing/format/config"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/mod/modfile"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
)

const (
	dockerignoreFile = ".dockerignore"
	pageSDK          = "@holon-sh/ui"
	GoRuntimeModule  = "github.com/holon-sh/sdk-go"
	PythonRuntime    = "holon-sh"
	TargetTS         = "ts"
	TargetUI         = "ui"
	TargetPy         = "py"
	TargetGo         = "go"
)

var (
	ErrNoRuntime      = errors.New("declares no runtime: depend on holon-sh or @holon-sh/ui in package.json, on holon-sh in pyproject.toml, or on " + GoRuntimeModule + " in go.mod")
	ErrNoServer       = errors.New("has no server to read outside holon dev and holon deploy, which read it from the installation: make it a path app in holon.yaml, name its source with -s NAME=SOURCE, or require it by its url or published version")
	NodePackages      = map[string]string{TargetTS: "holon-sh", TargetUI: "holon-ui"}
	Manifests         = map[string]string{TargetTS: "package.json", TargetUI: "package.json", TargetPy: "pyproject.toml", TargetGo: "go.mod"}
	entryTargets      = map[string]string{".py": TargetPy, ".ts": TargetTS, ".js": TargetTS, ".go": TargetGo}
	serverNamePattern = regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`)
	variableName      = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	notKey            = regexp.MustCompile(`[^a-z0-9-]+`)
)

type Source struct {
	Alias    string
	Server   Server
	Declared bool
}

type Server interface{ server() }

type Path struct {
	Dir    string
	Served *Served
}

type (
	Endpoint  string
	Registry  protocol.RegistryRef
	OpenAPI   string
	Installed string
)

func (p Path) String() string      { return p.Dir }
func (r Registry) String() string  { return r.Name + "@" + r.Version }
func (i Installed) String() string { return string(i) }
func (d *Document) String() string { return d.Identity.String() }
func (Path) server()               {}
func (Endpoint) server()           {}
func (Registry) server()           {}
func (OpenAPI) server()            {}
func (Installed) server()          {}
func (*Document) server()          {}

type Consumer struct {
	Name, Dir    string
	Server       Path
	Alias        string
	ServerUnread bool
	Targets      []string
	Descriptor   *mcpregistry.Descriptor // what its server declares, if it has one
	Sources      []Source
}

// callsAs reports whether c calls and binds the same apps as other, as two apps do that run one source.
func (c Consumer) callsAs(other Consumer) bool {
	own, others := cmp.Or(c.Descriptor, &mcpregistry.Descriptor{}), cmp.Or(other.Descriptor, &mcpregistry.Descriptor{})
	return maps.Equal(own.Requires, others.Requires) && slices.Equal(slices.Sorted(slices.Values(own.Bindings)), slices.Sorted(slices.Values(others.Bindings)))
}

type PackageJSON struct {
	Name, Version, Main                                                   string
	Scripts                                                               map[string]string
	Dependencies, DevDependencies, PeerDependencies, OptionalDependencies map[string]string
}

func (p PackageJSON) Launches() bool { return p.Main != "" || p.Scripts["start"] != "" }

func (p PackageJSON) Declares(pkg string) bool { return p.version(pkg) != "" }

func (p PackageJSON) version(pkg string) string {
	return cmp.Or(p.Dependencies[pkg], p.DevDependencies[pkg], p.PeerDependencies[pkg], p.OptionalDependencies[pkg])
}

func (p PackageJSON) runtime(dir, target string) string {
	if p.Declares(NodePackages[target]) {
		return NodePackages[target]
	}
	version := strings.TrimLeft(p.version(pageSDK), "^~<>=v ")
	unclear := strings.HasPrefix(version, "0.1") || strings.ContainsAny(version, ":/")
	if target != TargetUI || version == "" || unclear && installedRuntime(dir, pageSDK) != nil {
		return ""
	}
	return pageSDK
}

func nodePackage(dir, target string) (string, error) {
	manifest, err := ReadPackageJSON(dir)
	return cmp.Or(manifest.runtime(dir, target), NodePackages[target]), err
}

func IsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func lexicallyInside(p, root string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && filepath.IsLocal(rel)
}

func ServerKey(serverName string) string {
	key := strings.Trim(notKey.ReplaceAllString(strings.ToLower(serverName[strings.LastIndex(serverName, "/")+1:]), "-"), "-")
	return strings.TrimRight(key[:min(len(key), 49)], "-")
}

func ValidServerName(name string) bool {
	return len(name) <= 200 && serverNamePattern.MatchString(name)
}

// validAlias reports whether alias can name an app in every language: a DNS label that starts with a letter.
func validAlias(alias string) bool {
	return protocol.ValidDNSLabel(alias) && unicode.IsLetter(rune(alias[0]))
}

func ParseSource(arg string) (Source, error) {
	var source Source
	if alias, rest, ok := strings.Cut(arg, "="); ok && validAlias(alias) {
		source.Alias, arg = alias, rest
	}
	if arg == "" {
		return source, errors.New("a server path or URL is required")
	}
	p, err := filepath.Abs(arg)
	switch filepath.Ext(p) {
	case ".json", ".yaml", ".yml":
		source.Server = OpenAPI(p)
	default:
		source.Server = Path{Dir: p}
	}
	if u, parseErr := url.Parse(arg); parseErr == nil && (u.Scheme == "http" || u.Scheme == "https") {
		parts := strings.Split(strings.TrimPrefix(u.EscapedPath(), "/"), "/")
		if len(parts) == 5 && (parts[0] == "v0" || parts[0] == "v0.1") && parts[1] == "servers" && parts[2] != "" && parts[3] == "versions" && parts[4] != "" {
			name, _ := url.PathUnescape(parts[2])
			version, _ := url.PathUnescape(parts[4])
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
	switch server := s.Server.(type) {
	case Registry:
		return "registry:" + protocol.RegistryRef(server).RegistryURL() + "#" + server.String()
	case Installed:
		return "installed:" + string(server)
	}
	return "endpoint:" + s.Alias + "=" + string(s.Server.(Endpoint))
}

func validRegistryRef(r protocol.RegistryRef) error {
	if !ValidServerName(r.Name) {
		return errors.New("server name must have the form namespace/name")
	}
	if len(r.Version) > 255 || strings.ContainsAny(r.Version, "^~<>=*| \t\r\n") || slices.Contains(strings.Split(strings.ToLower(r.Version), "."), "x") {
		return errors.New("server version must be exact; ranges and latest are unsupported")
	}
	return r.Validate()
}

func validIdentity(d *mcpregistry.Descriptor) error {
	if err := validRegistryRef(protocol.RegistryRef{Name: d.Name, Version: d.Version}); err != nil {
		return err
	}
	if n := utf8.RuneCountInString(d.Description); n < 1 || n > 100 {
		return errors.New("server description must contain 1 to 100 characters")
	}
	return nil
}

// identityOf returns the identity for the contract of an app that declares d, and an error if d does not say who the app is.
func identityOf(d *mcpregistry.Descriptor) (Identity, error) {
	if err := validIdentity(d); err != nil {
		return Identity{}, fmt.Errorf("%w; declare the server's name, version and description in its MCP constructor, or add a server.json", err)
	}
	return Identity{Name: d.Name, Version: d.Version}, nil
}

func readOptional(p string) ([]byte, error) {
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

// ServerJSON returns what the server.json in dir declares, or nil if dir has none.
func ServerJSON(dir string) (*mcpregistry.Descriptor, error) {
	p := filepath.Join(dir, "server.json")
	d, err := mcpregistry.ReadDescriptor(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = validIdentity(d)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return d, nil
}

func SourceEntry(root string) (string, error) {
	var entry string
	for _, name := range recipe.Entries {
		p := filepath.Join(root, name)
		info, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("server entry must be a regular file: %s", p)
		}
		if entry != "" {
			return "", fmt.Errorf("keep exactly one server entry (found %s and %s): rename the helper, or name the entry in the app's path in holon.yaml", entry, name)
		}
		entry = name
	}
	return entry, nil
}

// SplitSource returns the folder of the app at p, and its entry if p names that file instead of the folder. The folder is then
// the one that holds the entry, or that holds src for an entry in recipe.Entries. If Holon does not run that one from source,
// it is the nearest one with a server.json or a manifest of the entry's language, if any.
func SplitSource(p string) (root, entry string) {
	if !IsFile(p) {
		return p, ""
	}
	root = filepath.Dir(p)
	manifest := findUp(root, "server.json", Manifests[entryTargets[filepath.Ext(p)]])
	if filepath.Base(root) == "src" && slices.Contains(recipe.Entries, "src/"+filepath.Base(p)) {
		root = filepath.Dir(root)
	}
	if manifest != "" && !RunsFromSource(root) {
		root = filepath.Dir(manifest)
	}
	entry, _ = filepath.Rel(root, p)
	return root, filepath.ToSlash(entry)
}

func serverEntry(p string) (root, entry string, err error) {
	info, err := os.Lstat(p)
	if err != nil {
		return "", "", err
	}
	if info.IsDir() {
		root = p
		if entry, err = SourceEntry(root); err != nil {
			return "", "", fmt.Errorf("%s: %w", p, err)
		}
		if entry == "" {
			return "", "", fmt.Errorf("%s has no server entry: expected one of %s, or the entry named in the app's path", p, strings.Join(recipe.Entries, ", "))
		}
	} else {
		if !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("server entry must be a regular file: %s", p)
		}
		root, entry = SplitSource(p)
		target := entryTargets[filepath.Ext(entry)]
		if target == "" {
			return "", "", fmt.Errorf("%s cannot be an app's entry: name a .py, .ts, .js or .go file", p)
		}
		if target == TargetPy && strings.Contains(strings.TrimSuffix(entry, ".py"), ".") {
			return "", "", fmt.Errorf("%s cannot be an app's entry: Python imports %s as a module, whose name has no dots", p, entry)
		}
	}
	for dir := path.Dir(entry); dir != "."; dir = path.Dir(dir) {
		if file := filepath.Join(root, dir, "server.json"); IsFile(file) {
			return "", "", fmt.Errorf("%s is not read, because the app's folder is %s: move the file there or delete it", file, root)
		}
	}
	return root, entry, nil
}

// AppConsumer reads what the project at source calls and, if it is an app, where its server is. Whether it is one is known
// from the project's list of apps or from how holon dev finds them, so its source does not have to tell.
func AppConsumer(name, source string, app bool) (*Consumer, error) {
	dir, _ := SplitSource(source)
	targets, err := DeclaredTargets(dir)
	var own Path
	if err == nil && app {
		own.Dir = source
		_, _, err = serverEntry(source)
	}
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 && !app {
		return nil, nil
	}
	return &Consumer{Name: name, Dir: dir, Targets: targets, Server: own}, nil
}

// RequiredSources returns the source of every requirement and binding of an app, given the other apps in its workspace.
func RequiredSources(app *mcpregistry.Descriptor, paths map[string]Path) ([]Source, error) {
	var sources []Source
	aliases := slices.AppendSeq(slices.Clone(app.Bindings), maps.Keys(app.Requires))
	slices.Sort(aliases)
	for _, alias := range slices.Compact(aliases) {
		source, err := RequiredSource(alias, app.Requires[alias], paths[alias])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", alias, err)
		}
		source.Declared = true
		sources = append(sources, source)
	}
	return sources, nil
}

func RequiredSource(alias string, r mcpregistry.Requirement, p Path) (Source, error) {
	source, err := Source{Alias: alias}, error(nil)
	if !validAlias(alias) {
		return source, fmt.Errorf("alias %q must be a DNS label that starts with a letter", alias)
	}
	switch {
	case p.Dir != "":
		source.Server = p
	case r.URL != "":
		source.Server = Endpoint(r.URL)
	case r.Name != "":
		source.Server, err = Registry(r.RegistryRef), validRegistryRef(r.RegistryRef)
	default:
		source.Server = Installed(alias)
	}
	return source, err
}

func MapClients(consumers []Consumer, options Options) error {
	o := options.defaults()
	for _, c := range consumers {
		for _, target := range c.Targets {
			if _, err := validateSlot(c.Dir, target); err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
		}
	}
	for _, c := range consumers {
		for _, target := range c.Targets {
			if _, ok := NodePackages[target]; !ok {
				continue
			}
			directory := slots[target].directory
			name := "#" + path.Base(directory)
			file := filepath.Join(c.Dir, "package.json")
			data, err := readOptional(file)
			if err == nil && data != nil {
				if data, err = AddPackageMember(data, "imports", name, "./"+directory+"/"+typeScriptModule); err == nil && data != nil {
					fmt.Fprintf(o.Stderr, "%s: mapped %s in package.json\n", filepath.Base(c.Dir), name)
					err = os.WriteFile(file, data, 0o644)
				}
			}
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
		}
	}
	return nil
}

type sourceFS struct {
	fs.FS
	rules *SourceRules
}

func resolvedRules(dir string) (*SourceRules, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	return ReadSourceRules(resolved)
}

func (f sourceFS) ReadDir(name string) ([]fs.DirEntry, error) {
	dir := filepath.Join(f.rules.root, filepath.FromSlash(name))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(entries, func(entry fs.DirEntry) bool {
		if entry.Name() == dockerignoreFile && name == "." {
			return true
		}
		ignored, below, ignoredErr := f.rules.Ignored(filepath.Join(dir, entry.Name()), entry.IsDir())
		if ignoredErr != nil {
			err = cmp.Or(err, ignoredErr)
			return false
		}
		return ignored && (!entry.IsDir() || below)
	}), err
}

func Install(ctx context.Context, dir string, options Options) error {
	o := options.defaults()
	rules, err := resolvedRules(dir)
	var steps recipe.Recipe
	if err == nil {
		steps, err = recipe.Project(sourceFS{os.DirFS(rules.root), rules}, recipe.Development)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	return commandenv.RunEach(ctx, dir, filepath.Base(dir), steps.Install, os.Environ(), o.Stderr)
}

func AddPackageMember(data []byte, object, name, value string) ([]byte, error) {
	entry := fmt.Sprintf("%q: %q", name, value)
	decoder := jsontext.NewDecoder(bytes.NewReader(data), jsontext.AllowDuplicateNames(true))
	if token, err := decoder.ReadToken(); err != nil || token.Kind() != '{' {
		return nil, errors.New("package.json is not a JSON object")
	}
	open := int(decoder.InputOffset())
	newline, indent := " ", ""
	space := data[open : len(data)-len(bytes.TrimLeft(data[open:], " \t\r\n"))]
	if i := bytes.LastIndexByte(space, '\n'); i >= 0 {
		newline, indent = "\n", string(space[i+1:])
		if i > 0 && space[i-1] == '\r' {
			newline = "\r\n"
		}
	}
	member := func(start, end int, depth, text string) []byte {
		if end == start {
			return slices.Concat(data[:end], []byte(newline+depth+indent+text+newline+depth), data[end:])
		}
		return slices.Concat(data[:end], []byte(","+newline+depth+indent+text), data[end:])
	}
	scan := func(target string) (start, end int, found bool, err error) {
		start = int(decoder.InputOffset())
		end = start
		for decoder.PeekKind() != '}' {
			key, err := decoder.ReadToken()
			if err != nil {
				return 0, 0, false, err
			}
			if key.String() == target {
				return start, end, true, nil
			}
			if err = decoder.SkipValue(); err != nil {
				return 0, 0, false, err
			}
			end = int(decoder.InputOffset())
		}
		return start, end, false, nil
	}
	_, end, found, err := scan(object)
	if err != nil {
		return nil, err
	}
	if found {
		if token, err := decoder.ReadToken(); err != nil || token.Kind() != '{' {
			return nil, fmt.Errorf("package.json %s is not a JSON object", object)
		}
		start, last, exists, err := scan(name)
		if err != nil || exists {
			return nil, err
		}
		return member(start, last, indent, entry), nil
	}
	return member(open, end, "", strconv.Quote(object)+": {"+newline+indent+indent+entry+newline+indent+"}"), nil
}

// RunsFromSource reports whether Holon runs dir's server entry: a server.json is beside it, or its project depends on an MCP
// server SDK or can't be read.
func RunsFromSource(dir string) bool {
	return slices.ContainsFunc(recipe.Entries, func(entry string) bool {
		if _, err := os.Lstat(filepath.Join(dir, entry)); err != nil {
			return false
		}
		if IsFile(filepath.Join(dir, "server.json")) {
			return true
		}
		switch filepath.Ext(entry) {
		case ".py":
			found, err := pythonRequires(dir, PythonRuntime, "mcp")
			return found || err != nil
		case ".ts", ".js":
			manifest, err := ReadPackageJSON(dir)
			return err != nil || manifest.Declares("@modelcontextprotocol/server")
		case ".go":
			found, err := goRequires(dir, GoRuntimeModule, "github.com/modelcontextprotocol/go-sdk")
			return found || err != nil
		}
		return false
	})
}

// checkGoMod refuses a module outside dir in place of one that entry's package uses, because a deploy uploads dir alone.
func checkGoMod(ctx context.Context, program, dir, entry, overlay string) error {
	const replaced = `{{with .Module}}{{with .Replace}}{{if and $.Module.Dir (not .Version)}}{{$.Module.Path}}{{"\t"}}{{.Path}}{{"\t"}}{{$.Module.Dir}}{{end}}{{end}}{{end}}`
	root, err := filepath.Abs(dir)
	if err != nil || !IsFile(filepath.Join(dir, "go.mod")) {
		return err
	}
	var stdout, stderr bytes.Buffer
	if err := commandenv.RunStreaming(ctx, dir, program, []string{"list", "-e", "-deps", "-overlay=" + overlay, "-f", replaced, "./" + path.Dir(entry)}, append(os.Environ(), hermetic...), &stdout, &stderr); err != nil {
		return fmt.Errorf("%s: %w\n%s", dir, err, &stderr)
	}
	for line := range strings.Lines(stdout.String()) {
		module := strings.Split(strings.TrimSpace(line), "\t")
		if !filepath.IsLocal(module[1]) || !clientutil.PathInside(module[2], root) {
			return fmt.Errorf("%s: replace %s => %s escapes the application directory", filepath.Join(dir, "go.mod"), module[0], module[1])
		}
	}
	return nil
}

func goRequires(dir string, modules ...string) (bool, error) {
	p := filepath.Join(dir, "go.mod")
	data, err := readOptional(p)
	if err != nil || data == nil {
		return false, err
	}
	file, err := modfile.ParseLax(p, data, nil)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(file.Require, func(r *modfile.Require) bool {
		return slices.Contains(modules, r.Mod.Path)
	}), nil
}

// ReadPackageJSON reads dir's package.json, and returns an empty one if dir has none.
func ReadPackageJSON(dir string) (manifest PackageJSON, err error) {
	err = readManifest(dir, TargetTS, json.Unmarshal, &manifest)
	return manifest, err
}

func DeclaredTargets(dir string) ([]string, error) {
	var targets []string
	manifest, err := ReadPackageJSON(dir)
	if err != nil {
		return nil, err
	}
	for _, target := range []string{TargetTS, TargetUI} {
		if manifest.runtime(dir, target) != "" {
			targets = append(targets, target)
		}
	}
	if hasPython, err := pythonRequires(dir, PythonRuntime); err != nil {
		return nil, err
	} else if hasPython {
		targets = append(targets, TargetPy)
	}
	if hasGo, err := goRequires(dir, GoRuntimeModule); err != nil {
		return nil, err
	} else if hasGo {
		targets = append(targets, TargetGo)
	}
	return targets, nil
}

// requirementName returns the name that a requirement starts with, normalized as [PyPI compares names].
//
// [PyPI compares names]: https://packaging.python.org/en/latest/specifications/name-normalization/
func requirementName(requirement string) string {
	separator := func(r rune) bool { return strings.ContainsRune("-_.", r) }
	name := strings.ToLower(strings.TrimSpace(requirement))
	if end := strings.IndexFunc(name, func(r rune) bool { return !separator(r) && !unicode.IsLetter(r) && !unicode.IsDigit(r) }); end >= 0 {
		name = name[:end]
	}
	if strings.IndexFunc(name, separator) == 0 {
		return "" // a path, such as ./plugins
	}
	return strings.Join(strings.FieldsFunc(name, separator), "-")
}

type pyproject struct {
	Project struct {
		Dependencies         []string            `toml:"dependencies"`
		OptionalDependencies map[string][]string `toml:"optional-dependencies"`
	} `toml:"project"`
	Groups map[string][]any `toml:"dependency-groups"`
	Tool   struct {
		UV struct {
			Dev []string `toml:"dev-dependencies"`
		} `toml:"uv"`
		PDM struct {
			Dev map[string][]string `toml:"dev-dependencies"`
		} `toml:"pdm"`
		Poetry struct {
			poetryTable
			Dev   map[string]any         `toml:"dev-dependencies"`
			Group map[string]poetryTable `toml:"group"`
		} `toml:"poetry"`
	} `toml:"tool"`
}

type poetryTable struct {
	Dependencies map[string]any `toml:"dependencies"`
}

// readManifest decodes the manifest of target in dir, and leaves value as it is if dir has none.
func readManifest(dir, target string, decode func([]byte, any) error, value any) error {
	file := filepath.Join(dir, Manifests[target])
	data, err := readOptional(file)
	if err == nil && data != nil {
		err = decode(data, value)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

func pythonRequires(dir string, names ...string) (bool, error) {
	var py pyproject
	err := readManifest(dir, TargetPy, toml.Unmarshal, &py)
	reqs := slices.Concat(py.Project.Dependencies, py.Tool.UV.Dev)
	for _, name := range []string{"requirements.txt", "requirements.in"} {
		data, _ := os.ReadFile(filepath.Join(dir, name))
		reqs = append(reqs, strings.Split(string(data), "\n")...)
	}
	for _, entries := range py.Groups {
		for _, entry := range entries {
			req, _ := entry.(string) // or a table that includes another group
			reqs = append(reqs, req)
		}
	}
	for _, groups := range []map[string][]string{py.Project.OptionalDependencies, py.Tool.PDM.Dev} {
		for _, list := range groups {
			reqs = append(reqs, list...)
		}
	}
	reqs = slices.AppendSeq(reqs, maps.Keys(py.Tool.Poetry.Dependencies))
	reqs = slices.AppendSeq(reqs, maps.Keys(py.Tool.Poetry.Dev))
	for _, group := range py.Tool.Poetry.Group {
		reqs = slices.AppendSeq(reqs, maps.Keys(group.Dependencies))
	}
	return slices.ContainsFunc(reqs, func(req string) bool { return slices.Contains(names, requirementName(req)) }), err
}

// ProjectName is the app name that dir's pyproject.toml, go.mod or package.json gives it, such as orders-api for orders_api.
func ProjectName(dir string) string {
	identity, _ := manifestIdentity(dir, []string{TargetPy, TargetGo, TargetTS})
	return ServerKey(identity.Name)
}

func manifestIdentity(dir string, targets []string) (Identity, error) {
	for _, target := range targets {
		var identity Identity
		var err error
		switch target {
		case TargetPy:
			var py struct {
				Project Identity `toml:"project"`
			}
			err = readManifest(dir, target, toml.Unmarshal, &py)
			identity = py.Project
		case TargetGo:
			var data []byte
			data, err = readOptional(filepath.Join(dir, Manifests[target]))
			identity.Name = modfile.ModulePath(data)
		default:
			err = readManifest(dir, target, json.Unmarshal, &identity)
		}
		if err != nil || identity.Name != "" {
			identity.Version = cmp.Or(identity.Version, unversioned)
			return identity, err
		}
	}
	return Identity{}, nil
}

type SourceRules struct {
	root, top    string
	docker       *patternmatcher.PatternMatcher
	submodules   map[string]bool
	patterns     map[string][]gitignore.Pattern
	generated    []string
	dependencies []string
}

// topFS is a source without its folders. Where a project's dependencies install shows in the files beside them, so
// telling does not take a walk through the dependencies.
type topFS struct{ fs.FS }

func (f topFS) ReadDir(name string) ([]fs.DirEntry, error) {
	entries, err := fs.ReadDir(f.FS, name)
	return slices.DeleteFunc(entries, fs.DirEntry.IsDir), err
}

func CheckoutRoot(dir string) string {
	for ; filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
	}
	return ""
}

func ReadSourceRules(root string) (*SourceRules, error) {
	data, err := readOptional(filepath.Join(root, dockerignoreFile))
	if err != nil {
		return nil, err
	}
	patterns, err := ignorefile.ReadAll(bytes.NewReader(data))
	var docker *patternmatcher.PatternMatcher
	if err == nil {
		docker, err = patternmatcher.New(patterns)
	}
	if err != nil {
		return nil, err
	}
	s := &SourceRules{root: root, top: cmp.Or(CheckoutRoot(root), root), docker: docker, patterns: map[string][]gitignore.Pattern{}, dependencies: []string{".git"}}
	for target := range slots {
		if files, err := readSlot(root, target); err == nil && len(files) != 0 {
			s.generated = append(s.generated, slotDirectory(root, target))
		}
	}
	// A project without a recipe has nothing installed for it, and whoever runs it reports why.
	if steps, err := recipe.Project(topFS{os.DirFS(root)}, recipe.Development); err == nil {
		s.dependencies = append(s.dependencies, steps.Dependencies...)
	}
	data, err = readOptional(filepath.Join(s.top, ".gitmodules"))
	if err != nil {
		return nil, err
	}
	modules := config.New()
	if err := config.NewDecoder(bytes.NewReader(data)).Decode(modules); err != nil {
		return nil, err
	}
	s.submodules = map[string]bool{}
	for _, m := range modules.Section("submodule").Subsections {
		s.submodules[m.Option("path")] = true
	}
	return s, nil
}

func (s *SourceRules) Ignored(p string, dir bool) (ignored, below bool, err error) {
	rel, err := filepath.Rel(s.root, p)
	if !filepath.IsLocal(rel) {
		return true, true, err
	}
	if rel == "." || rel == dockerignoreFile {
		return false, false, nil
	}
	rel = filepath.ToSlash(rel)
	// The packages of a workspace have dependencies in their own folders too.
	for part := range strings.SplitSeq(rel, "/") {
		if slices.Contains(s.dependencies, part) || strings.HasPrefix(part, generatedTemp) {
			return true, true, nil
		}
	}
	if slices.ContainsFunc(s.generated, func(slot string) bool { return lexicallyInside(p, slot) }) {
		return true, true, nil
	}
	topRel, _ := filepath.Rel(s.top, p)
	topRel = filepath.ToSlash(topRel)
	if dir && !s.submodules[topRel] {
		if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil {
			return true, true, nil
		}
	}
	parts := strings.Split(topRel, "/")
	for i := range slices.Backward(parts) {
		folder := strings.Join(parts[:i], "/")
		patterns, ok := s.patterns[folder]
		if !ok {
			data, err := readOptional(filepath.Join(s.top, filepath.FromSlash(folder), ".gitignore"))
			if err != nil {
				return false, true, err
			}
			for line := range strings.Lines(string(data)) {
				if line = strings.TrimRight(line, "\r\n"); strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "#") {
					patterns = append(patterns, gitignore.ParsePattern(line, nil))
				}
			}
			s.patterns[folder] = patterns
		}
		for _, pat := range slices.Backward(patterns) {
			if match := pat.Match(parts[i:], dir); match != gitignore.NoMatch {
				return match == gitignore.Exclude, true, nil
			}
		}
	}
	ignored, err = s.docker.MatchesOrParentMatches(rel)
	return ignored, ignored && !s.docker.Exclusions(), err
}

func SnapshotSource(name, dir, destination string) (string, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("build context for %s: %w", name, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("build context for %s must be a real directory", name)
	}
	rules, err := resolvedRules(dir)
	if err != nil {
		return "", err
	}
	root := rules.root
	hash := sha256.New()
	err = filepath.WalkDir(root, func(p string, item fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		ignored, below, err := rules.Ignored(p, item.IsDir())
		if err != nil {
			return err
		}
		if ignored {
			if item.IsDir() && below {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		target, write := filepath.Join(destination, rel), destination != "" && rel != dockerignoreFile
		info, err := item.Info()
		if err != nil {
			return err
		}
		if item.IsDir() {
			if !write {
				return nil
			}
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		if write {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
		}
		_, _ = fmt.Fprintf(hash, "%s\x00%d\x00%d\x00", filepath.ToSlash(rel), info.Mode(), info.Size())
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(p)
			if err != nil {
				return err
			}
			if !clientutil.PathInside(resolved, root) {
				return fmt.Errorf("source symlink escapes application: %s", rel)
			}
			linked, err := os.Stat(resolved)
			if err != nil {
				return err
			}
			if excluded, _, err := rules.Ignored(resolved, linked.IsDir()); err != nil {
				return err
			} else if excluded {
				return fmt.Errorf("source symlink targets an excluded file: %s", rel)
			}
			link, _ := filepath.Rel(filepath.Dir(p), resolved)
			_, _ = io.WriteString(hash, link)
			if !write {
				return nil
			}
			return os.Symlink(link, target)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported source entry: %s", rel)
		}
		input, err := os.Open(p)
		if err != nil {
			return err
		}
		defer input.Close()
		if !write {
			_, err := io.Copy(hash, input)
			return err
		}
		output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(io.MultiWriter(output, hash), input)
		return errors.Join(copyErr, output.Close(), os.Chtimes(target, info.ModTime(), info.ModTime()))
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
