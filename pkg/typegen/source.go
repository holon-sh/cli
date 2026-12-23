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
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/protocol"
)

const (
	dockerignoreFile = ".dockerignore"
	GoRuntimeModule  = "github.com/holon-sh/sdk-go"
	PythonRuntime    = "holon-sh"
	TargetTS         = "ts"
	TargetUI         = "ui"
	TargetPy         = "py"
	TargetGo         = "go"
)

var (
	ErrNoRuntime             = errors.New("declares no runtime: depend on holon-sh or holon-ui in package.json, on holon-sh in pyproject.toml, or on " + GoRuntimeModule + " in go.mod")
	ErrNoServer              = errors.New("has no server to read outside holon dev and holon deploy, which read it from the installation: make it a path app in holon.yaml, name its source with -s, or give it a published version or url in server.json")
	NodePackages             = map[string]string{TargetTS: "holon-sh", TargetUI: "holon-ui"}
	Manifests                = map[string]string{TargetTS: "package.json", TargetUI: "package.json", TargetPy: "pyproject.toml", TargetGo: "go.mod"}
	entryFiles               = []string{"server.py", "src/server.py", "server.ts", "src/server.ts", "server.js", "src/server.js", "server.go"}
	entryLanguages           = map[string]string{".py": "python", ".ts": "typescript", ".js": "typescript", ".go": "go"}
	appName                  = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	registryPath             = regexp.MustCompile(`^/v0(?:\.1)?/servers/([^/]+)/versions/([^/]+)$`)
	serverNamePattern        = regexp.MustCompile(`^[a-zA-Z0-9.-]+/[a-zA-Z0-9._-]+$`)
	wildcardVersion          = regexp.MustCompile(`(^|\.)[xX](\.|$)`)
	notKey                   = regexp.MustCompile(`[^a-z0-9-]+`)
	serverMention            = regexp.MustCompile(`(?i)mcp|modelcontextprotocol|holon[-_]sh|\bholon\.app\b`)
	clientOnlyMention        = regexp.MustCompile(`(?i)(?:#|generated/)holon[-_](?:sh|ui)\b|\bholon[-_]sh/runtime\b`)
	pyLocalImport            = regexp.MustCompile(`(?m)^\s*(?:from\s+(\.+[A-Za-z0-9_.]*|[A-Za-z_][A-Za-z0-9_.]*)\s+import\b|import\s+([A-Za-z_][A-Za-z0-9_.]*))`)
	pythonRuntimeRequirement = regexp.MustCompile(`(?i)^\s*holon[-_.]+sh(?:$|[^A-Za-z0-9._-])`)
)

type Source struct {
	Alias  string
	Server Server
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
	Sources      []Source
}

type PackageJSON struct {
	Name, Version, Main                                                   string
	Scripts                                                               map[string]string
	Dependencies, DevDependencies, PeerDependencies, OptionalDependencies map[string]string
}

func (p PackageJSON) Launches() bool { return p.Main != "" || p.Scripts["start"] != "" }

func (p PackageJSON) Declares(pkg string) bool {
	return p.Dependencies[pkg] != "" || p.DevDependencies[pkg] != "" || p.PeerDependencies[pkg] != "" || p.OptionalDependencies[pkg] != ""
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

func ParseSource(arg string) (Source, error) {
	var source Source
	if alias, rest, ok := strings.Cut(arg, "="); ok && appName.MatchString(alias) {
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

func readOptional(p string) ([]byte, error) {
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return data, err
}

func Descriptor(dir string) (*mcpregistry.Descriptor, error) {
	p := filepath.Join(dir, "server.json")
	data, err := readOptional(p)
	if err != nil || data == nil {
		return nil, err
	}
	d, err := parseDescriptor(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return d, nil
}

func SourceEntry(root string) (string, error) {
	var entry string
	for _, name := range entryFiles {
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
			return "", fmt.Errorf("keep exactly one server entry (found %s and %s)", entry, name)
		}
		entry = name
	}
	return entry, nil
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
			return "", "", fmt.Errorf("%s has no server entry: expected one of %s", p, strings.Join(entryFiles, ", "))
		}
	} else {
		if !info.Mode().IsRegular() {
			return "", "", fmt.Errorf("server entry must be a regular file: %s", p)
		}
		root, entry = filepath.Dir(p), filepath.Base(p)
		if filepath.Base(root) == "src" {
			root, entry = filepath.Dir(root), "src/"+entry
		}
		if !slices.Contains(entryFiles, entry) {
			return "", "", fmt.Errorf("%s is not a server entry: expected one of %s", p, strings.Join(entryFiles, ", "))
		}
	}
	return root, filepath.ToSlash(entry), nil
}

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
		if ok, err := mentionsServer(root, entry); err != nil {
			return nil, err
		} else if !ok {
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

func hasServerMention(data []byte) bool {
	return serverMention.Match(clientOnlyMention.ReplaceAll(data, nil))
}

func mentionsServer(root, entry string) (bool, error) {
	excluded := func(p string) bool {
		if !lexicallyInside(p, root) {
			return true
		}
		for _, target := range []string{TargetTS, TargetUI, TargetPy} {
			if lexicallyInside(p, slotDirectory(root, target)) {
				return true
			}
		}
		rel, _ := filepath.Rel(root, p)
		for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
			if slices.Contains([]string{"node_modules", ".venv", "venv", ".git"}, part) {
				return true
			}
		}
		return false
	}
	start := filepath.Join(root, filepath.FromSlash(entry))
	language := entryLanguages[filepath.Ext(entry)]
	var tsPaths []tsPathRule
	if language == "typescript" {
		tsPaths = loadTSPathRules(root)
	}
	queue, seen := []string{start}, map[string]bool{}
	for len(queue) > 0 && len(seen) < 16 {
		file := queue[0]
		queue = queue[1:]
		if seen[file] {
			continue
		}
		seen[file] = true
		data, err := os.ReadFile(file)
		if err != nil {
			if file == start {
				return false, err
			}
			continue
		}
		if hasServerMention(data) {
			return true, nil
		}
		for _, next := range localImports(root, file, language, data, tsPaths) {
			if !seen[next] && !excluded(next) {
				queue = append(queue, next)
			}
		}
	}
	return false, nil
}

type tsPathRule struct {
	pattern, base string
	targets       []string
}

func stripJSONC(src []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(src))
	skipComment := func(i int) (int, bool) {
		if i+1 < len(src) && src[i] == '/' && src[i+1] == '/' {
			for i += 2; i < len(src) && src[i] != '\n'; i++ {
			}
			return i, true
		}
		if i+1 < len(src) && src[i] == '/' && src[i+1] == '*' {
			for i += 2; i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/'); i++ {
			}
			return min(i+2, len(src)), true
		}
		return i, false
	}
	for i := 0; i < len(src); {
		if src[i] == '"' {
			out.WriteByte(src[i])
			for i++; i < len(src); i++ {
				out.WriteByte(src[i])
				if src[i] == '\\' && i+1 < len(src) {
					i++
					out.WriteByte(src[i])
				} else if src[i] == '"' {
					i++
					break
				}
			}
			continue
		}
		if next, ok := skipComment(i); ok {
			i = next
			continue
		}
		if src[i] == ',' {
			j := i + 1
			for j < len(src) {
				if src[j] == ' ' || src[j] == '\t' || src[j] == '\r' || src[j] == '\n' {
					j++
				} else if next, ok := skipComment(j); ok {
					j = next
				} else {
					break
				}
			}
			if j < len(src) && (src[j] == '}' || src[j] == ']') {
				i++
				continue
			}
		}
		out.WriteByte(src[i])
		i++
	}
	return out.Bytes()
}

func loadTSPathRules(root string) []tsPathRule {
	if cfgPath := findUp(root, "tsconfig.json"); cfgPath != "" {
		return readTSPathRules(cfgPath, 0)
	}
	return nil
}

func readTSPathRules(cfgPath string, depth int) []tsPathRule {
	data, err := os.ReadFile(cfgPath)
	if err != nil || depth > 8 {
		return nil
	}
	var cfg struct {
		Extends         any `json:"extends"`
		CompilerOptions struct {
			BaseURL string          `json:"baseUrl"`
			Paths   json.RawMessage `json:"paths"`
		} `json:"compilerOptions"`
	}
	if json.Unmarshal(stripJSONC(data), &cfg) != nil {
		return nil
	}
	cfgDir := filepath.Dir(cfgPath)
	if len(cfg.CompilerOptions.Paths) > 0 {
		base := cfgDir
		if cfg.CompilerOptions.BaseURL != "" {
			base = filepath.Join(cfgDir, filepath.FromSlash(cfg.CompilerOptions.BaseURL))
		}
		if rules := parseOrderedTSPaths(cfg.CompilerOptions.Paths, base); len(rules) > 0 {
			return rules
		}
	}
	var parents []string
	switch ext := cfg.Extends.(type) {
	case string:
		parents = []string{ext}
	case []any:
		for _, v := range ext {
			if s, ok := v.(string); ok {
				parents = append(parents, s)
			}
		}
	}
	for i := len(parents) - 1; i >= 0; i-- {
		if !strings.HasPrefix(parents[i], ".") {
			continue
		}
		target := filepath.Join(cfgDir, filepath.FromSlash(parents[i]))
		if !strings.HasSuffix(target, ".json") && IsFile(target+".json") {
			target += ".json"
		} else if info, err := os.Stat(target); err == nil && info.IsDir() {
			target = filepath.Join(target, "tsconfig.json")
		}
		if rules := readTSPathRules(target, depth+1); len(rules) > 0 {
			return rules
		}
	}
	return nil
}

func matchAliasPattern(pattern, spec string) (string, bool) {
	before, after, hasWildcard := strings.Cut(pattern, "*")
	if !hasWildcard {
		return "", spec == pattern
	}
	if len(spec) < len(before)+len(after) || !strings.HasPrefix(spec, before) || !strings.HasSuffix(spec, after) {
		return "", false
	}
	return spec[len(before) : len(spec)-len(after)], true
}

func resolveConditionalImport(value any, match string) string {
	switch v := value.(type) {
	case string:
		return strings.ReplaceAll(v, "*", match)
	case []any:
		for _, item := range v {
			if target := resolveConditionalImport(item, match); target != "" {
				return target
			}
		}
	case map[string]any:
		for _, key := range []string{"import", "node", "default"} {
			if opt, ok := v[key]; ok {
				if target := resolveConditionalImport(opt, match); target != "" {
					return target
				}
			}
		}
	}
	return ""
}

func resolvePackageSubpathImport(root, file, spec string) string {
	if spec == "#holon-sh" || strings.HasPrefix(spec, "#holon-sh/") || spec == "#holon-ui" || strings.HasPrefix(spec, "#holon-ui/") {
		return ""
	}
	for d := filepath.Dir(file); ; d = filepath.Dir(d) {
		if pkgPath := filepath.Join(d, "package.json"); IsFile(pkgPath) {
			data, err := os.ReadFile(pkgPath)
			var manifest struct {
				Imports map[string]any `json:"imports"`
			}
			if err != nil || json.Unmarshal(data, &manifest) != nil {
				return ""
			}
			if val, ok := manifest.Imports[spec]; ok {
				if target := resolveConditionalImport(val, ""); strings.HasPrefix(target, ".") {
					return filepath.Join(d, filepath.FromSlash(target))
				}
				return ""
			}
			bestKey, bestMatch := "", ""
			for pattern := range manifest.Imports {
				if strings.Contains(pattern, "*") {
					if match, ok := matchAliasPattern(pattern, spec); ok && len(pattern) > len(bestKey) {
						bestKey, bestMatch = pattern, match
					}
				}
			}
			if bestKey != "" {
				if target := resolveConditionalImport(manifest.Imports[bestKey], bestMatch); strings.HasPrefix(target, ".") {
					return filepath.Join(d, filepath.FromSlash(target))
				}
			}
			return ""
		}
		if d == root || filepath.Dir(d) == d {
			return ""
		}
	}
}

func parseOrderedTSPaths(raw json.RawMessage, base string) []tsPathRule {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var rules []tsPathRule
	for dec.More() {
		keyTok, err := dec.Token()
		pattern, ok := keyTok.(string)
		var targets []string
		if err != nil || !ok || dec.Decode(&targets) != nil {
			return nil
		}
		rules = append(rules, tsPathRule{pattern: pattern, base: base, targets: targets})
	}
	return rules
}

type tsTokKind int

const (
	tsTokIdent tsTokKind = iota
	tsTokString
	tsTokPunct
	tsTokRegex
)

type tsTok struct {
	kind tsTokKind
	text string
}

var tsRegexPrefixKeywords = map[string]bool{
	"return": true, "throw": true, "case": true, "typeof": true, "void": true,
	"delete": true, "in": true, "instanceof": true, "new": true, "await": true,
	"yield": true, "of": true, "else": true, "do": true,
}

func tsAllowsRegexPrefix(toks []tsTok) bool {
	if len(toks) == 0 {
		return true
	}
	prev := toks[len(toks)-1]
	if prev.kind == tsTokIdent {
		return tsRegexPrefixKeywords[prev.text]
	}
	return prev.kind == tsTokPunct && prev.text != ")" && prev.text != "]" && prev.text != "}" && prev.text != "`"
}

func tokenizeTS(src []byte) []tsTok {
	var toks []tsTok
	n := len(src)
	isIdentStart := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_' || b == '$'
	}
	for i := 0; i < n; {
		b := src[i]
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			i++
			continue
		}
		if b == '/' && i+1 < n && src[i+1] == '/' {
			for i += 2; i < n && src[i] != '\n'; i++ {
			}
			continue
		}
		if b == '/' && i+1 < n && src[i+1] == '*' {
			if end := bytes.Index(src[i+2:], []byte("*/")); end >= 0 {
				i += 2 + end + 2
				continue
			}
		}
		if b == '/' && tsAllowsRegexPrefix(toks) {
			j, inClass, closed := i+1, false, false
			for j < n && src[j] != '\n' && src[j] != '\r' {
				if src[j] == '\\' && j+1 < n {
					j += 2
					continue
				}
				if src[j] == '[' {
					inClass = true
				} else if src[j] == ']' {
					inClass = false
				} else if src[j] == '/' && !inClass {
					j++
					for j < n && ((src[j] >= 'a' && src[j] <= 'z') || (src[j] >= 'A' && src[j] <= 'Z')) {
						j++
					}
					closed = true
					break
				}
				j++
			}
			if closed {
				toks = append(toks, tsTok{kind: tsTokRegex})
				i = j
				continue
			}
		}
		if b == '"' || b == '\'' {
			quote := b
			i++
			var buf strings.Builder
			for i < n && src[i] != quote && src[i] != '\n' && src[i] != '\r' {
				if src[i] == '\\' && i+1 < n {
					if src[i+1] == '\r' && i+2 < n && src[i+2] == '\n' {
						i += 3
						continue
					}
					if src[i+1] == '\n' || src[i+1] == '\r' {
						i += 2
						continue
					}
					buf.WriteByte(src[i+1])
					i += 2
					continue
				}
				buf.WriteByte(src[i])
				i++
			}
			if i < n && src[i] == quote {
				i++
			}
			toks = append(toks, tsTok{kind: tsTokString, text: buf.String()})
			continue
		}
		if b == '`' {
			for i++; i < n && src[i] != '`'; i++ {
				if src[i] == '\\' && i+1 < n {
					i++
				}
			}
			if i < n {
				i++
			}
			toks = append(toks, tsTok{kind: tsTokPunct, text: "`"})
			continue
		}
		if b >= '0' && b <= '9' {
			start := i
			for i++; i < n && (isIdentStart(src[i]) || (src[i] >= '0' && src[i] <= '9') || src[i] == '.'); i++ {
			}
			toks = append(toks, tsTok{kind: tsTokIdent, text: string(src[start:i])})
			continue
		}
		if isIdentStart(b) {
			start := i
			for i++; i < n && (isIdentStart(src[i]) || (src[i] >= '0' && src[i] <= '9')); i++ {
			}
			toks = append(toks, tsTok{kind: tsTokIdent, text: string(src[start:i])})
			continue
		}
		toks = append(toks, tsTok{kind: tsTokPunct, text: string(b)})
		i++
	}
	return toks
}

func tsNamedBindingsAllTypeOnly(inner []tsTok) bool {
	count := 0
	for len(inner) > 0 {
		end := slices.IndexFunc(inner, func(t tsTok) bool { return t.kind == tsTokPunct && t.text == "," })
		var clause []tsTok
		if end < 0 {
			clause, inner = inner, nil
		} else {
			clause, inner = inner[:end], inner[end+1:]
		}
		if len(clause) == 0 {
			continue
		}
		count++
		if len(clause) < 2 || clause[0].kind != tsTokIdent || clause[0].text != "type" || (clause[1].kind == tsTokIdent && clause[1].text == "as") {
			return false
		}
	}
	return count > 0
}

func tsRuntimeImportSpecifiers(src []byte) []string {
	toks := tokenizeTS(src)
	n := len(toks)
	var specs []string
	findBraceEnd := func(openIdx int) int {
		depth := 0
		for k := openIdx; k < n; k++ {
			if toks[k].kind == tsTokPunct && toks[k].text == "{" {
				depth++
			} else if toks[k].kind == tsTokPunct && toks[k].text == "}" {
				if depth--; depth == 0 {
					return k
				}
			}
		}
		return -1
	}
	readBracedFrom := func(braceIdx int) (int, bool) {
		closeIdx := findBraceEnd(braceIdx)
		if closeIdx < 0 || closeIdx+2 >= n || toks[closeIdx+1].kind != tsTokIdent || toks[closeIdx+1].text != "from" || toks[closeIdx+2].kind != tsTokString {
			return braceIdx, false
		}
		if !tsNamedBindingsAllTypeOnly(toks[braceIdx+1 : closeIdx]) {
			specs = append(specs, toks[closeIdx+2].text)
		}
		return closeIdx + 2, true
	}
	for i := 0; i < n; i++ {
		if toks[i].kind != tsTokIdent || (i > 0 && toks[i-1].kind == tsTokPunct && toks[i-1].text == ".") {
			continue
		}
		switch toks[i].text {
		case "require":
			if i+2 < n && toks[i+1].kind == tsTokPunct && toks[i+1].text == "(" && toks[i+2].kind == tsTokString {
				specs = append(specs, toks[i+2].text)
			}
		case "import":
			if i+1 >= n {
				continue
			}
			if toks[i+1].kind == tsTokPunct && toks[i+1].text == "(" {
				if !(i > 0 && toks[i-1].kind == tsTokIdent && toks[i-1].text == "typeof") && i+2 < n && toks[i+2].kind == tsTokString {
					specs = append(specs, toks[i+2].text)
				}
				continue
			}
			if toks[i+1].kind == tsTokString {
				specs = append(specs, toks[i+1].text)
				continue
			}
			j := i + 1
			if toks[j].kind == tsTokIdent && toks[j].text == "type" && j+1 < n && toks[j+1].text != "from" && toks[j+1].text != "," && toks[j+1].text != "=" {
				continue
			}
			if toks[j].kind == tsTokPunct && toks[j].text == "{" {
				if next, ok := readBracedFrom(j); ok {
					i = next
				}
				continue
			}
			for k := j; k < n; k++ {
				if toks[k].kind == tsTokPunct && toks[k].text == ";" {
					break
				}
				if toks[k].kind == tsTokPunct && toks[k].text == "{" {
					if closeIdx := findBraceEnd(k); closeIdx >= 0 {
						k = closeIdx
						continue
					}
					break
				}
				if toks[k].kind == tsTokIdent && toks[k].text == "from" && k+1 < n && toks[k+1].kind == tsTokString {
					specs = append(specs, toks[k+1].text)
					i = k + 1
					break
				}
			}
		case "export":
			j := i + 1
			if j >= n || (toks[j].kind == tsTokIdent && toks[j].text == "type") {
				continue
			}
			if toks[j].kind == tsTokPunct && toks[j].text == "*" {
				k := j + 1
				if k+1 < n && toks[k].kind == tsTokIdent && toks[k].text == "as" && toks[k+1].kind == tsTokIdent {
					k += 2
				}
				if k+1 < n && toks[k].kind == tsTokIdent && toks[k].text == "from" && toks[k+1].kind == tsTokString {
					specs = append(specs, toks[k+1].text)
					i = k + 1
				}
			} else if toks[j].kind == tsTokPunct && toks[j].text == "{" {
				if next, ok := readBracedFrom(j); ok {
					i = next
				}
			}
		}
	}
	return specs
}

func localImports(root, file, language string, data []byte, tsPaths []tsPathRule) []string {
	var found []string
	add := func(candidates ...string) bool {
		for _, c := range candidates {
			if IsFile(c) {
				found = append(found, c)
				return true
			}
		}
		return false
	}
	addTS := func(base string) bool {
		candidates := []string{base}
		for _, pair := range [][2]string{{".js", ".ts"}, {".mjs", ".mts"}, {".cjs", ".cts"}} {
			if stem, ok := strings.CutSuffix(base, pair[0]); ok {
				candidates = append(candidates, stem+pair[1])
			}
		}
		for _, ext := range []string{".ts", ".tsx", ".mts", ".js", ".mjs", "/index.ts", "/index.tsx", "/index.js", "/index.mjs"} {
			candidates = append(candidates, base+filepath.FromSlash(ext))
		}
		return add(candidates...)
	}
	dir := filepath.Dir(file)
	switch language {
	case "typescript":
		for _, spec := range tsRuntimeImportSpecifiers(data) {
			switch {
			case strings.HasPrefix(spec, "."):
				addTS(filepath.Join(dir, filepath.FromSlash(spec)))
			case strings.HasPrefix(spec, "#"):
				if target := resolvePackageSubpathImport(root, file, spec); target != "" {
					addTS(target)
				}
			default:
				matched := false
				for _, rule := range tsPaths {
					if match, ok := matchAliasPattern(rule.pattern, spec); ok {
						for _, target := range rule.targets {
							if addTS(filepath.Join(rule.base, filepath.FromSlash(strings.ReplaceAll(target, "*", match)))) {
								matched = true
								break
							}
						}
						if matched {
							break
						}
					}
				}
			}
		}
	case "python":
		for _, m := range pyLocalImport.FindAllSubmatch(data, -1) {
			mod := string(m[1])
			if mod == "" {
				mod = string(m[2])
			}
			if strings.HasPrefix(mod, ".") {
				dots := len(mod) - len(strings.TrimLeft(mod, "."))
				base := dir
				for range dots - 1 {
					base = filepath.Dir(base)
				}
				rest := mod[dots:]
				if rest == "" {
					add(filepath.Join(base, "__init__.py"))
					continue
				}
				rel := filepath.Join(strings.Split(rest, ".")...)
				add(filepath.Join(base, rel+".py"), filepath.Join(base, rel, "__init__.py"))
				continue
			}
			rel := filepath.Join(strings.Split(mod, ".")...)
			add(
				filepath.Join(dir, rel+".py"), filepath.Join(dir, rel, "__init__.py"),
				filepath.Join(root, rel+".py"), filepath.Join(root, rel, "__init__.py"),
			)
		}
	}
	return found
}

func Requires(dir string) (map[string]mcpregistry.Requirement, error) {
	d, err := Descriptor(dir)
	if err != nil || d == nil {
		return nil, err
	}
	return d.Requires, nil
}

func RequiredSource(alias string, r mcpregistry.Requirement, p Path) (Source, error) {
	source, err := Source{Alias: alias}, error(nil)
	if !appName.MatchString(alias) || len(alias) > 49 {
		return source, fmt.Errorf("alias %q must be a DNS label of at most 49 characters", alias)
	}
	switch {
	case p.Dir != "":
		source.Server = p
	case r.URL != "":
		source.Server, err = Endpoint(r.URL), mcpregistry.ValidateEndpoint(r.URL)
	case r.Name != "":
		source.Server, err = Registry(r.RegistryRef), validRegistryRef(r.RegistryRef)
	default:
		return source, fmt.Errorf("dependency %s %w", alias, ErrNoServer)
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
			pkg, ok := NodePackages[target]
			if !ok {
				continue
			}
			file := filepath.Join(c.Dir, "package.json")
			data, err := readOptional(file)
			if err == nil && data != nil {
				if data, err = AddPackageMember(data, "imports", "#"+pkg, "./"+slots[target].directory+"/"+typeScriptModule); err == nil && data != nil {
					fmt.Fprintf(o.Stderr, "%s: mapped #%s in package.json\n", filepath.Base(c.Dir), pkg)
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

func Install(ctx context.Context, dir string, options Options) ([][]string, error) {
	o := options.defaults()
	rules, err := resolvedRules(dir)
	var steps recipe.Recipe
	if err == nil {
		steps, err = recipe.Read(sourceFS{os.DirFS(rules.root), rules})
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	return steps.Build, commandenv.RunEach(ctx, dir, filepath.Base(dir), steps.Install, commandenv.Environ(o.Env), o.Stderr)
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

func DeclaredTargets(dir string) ([]string, error) {
	var targets []string
	var manifest PackageJSON
	data, err := readOptional(filepath.Join(dir, "package.json"))
	if err == nil && data != nil {
		err = json.Unmarshal(data, &manifest)
	}
	if err != nil {
		return nil, err
	}
	for _, target := range []string{TargetTS, TargetUI} {
		if manifest.Declares(NodePackages[target]) {
			targets = append(targets, target)
		}
	}
	if hasPython, err := hasPythonRuntime(dir); err != nil {
		return nil, err
	} else if hasPython {
		targets = append(targets, TargetPy)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil {
		if file, err := modfile.ParseLax("go.mod", data, nil); err == nil && slices.ContainsFunc(file.Require, func(r *modfile.Require) bool { return r.Mod.Path == GoRuntimeModule }) {
			targets = append(targets, TargetGo)
		}
	}
	return targets, nil
}

func hasPythonRuntime(dir string) (bool, error) {
	found := false
	check := func(reqs ...string) { found = found || slices.ContainsFunc(reqs, pythonRuntimeRequirement.MatchString) }
	for _, name := range []string{"requirements.txt", "requirements.in"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			for line := range strings.Lines(string(data)) {
				check(line)
			}
		}
	}
	pyproject := filepath.Join(dir, "pyproject.toml")
	data, err := readOptional(pyproject)
	if err != nil || data == nil {
		return found, err
	}
	type poetryTable struct {
		Dependencies map[string]any `toml:"dependencies"`
	}
	var project struct {
		Project struct {
			Dependencies         []string            `toml:"dependencies"`
			OptionalDependencies map[string][]string `toml:"optional-dependencies"`
		} `toml:"project"`
		Groups map[string][]any `toml:"dependency-groups"`
		Tool   struct {
			UV struct {
				Dev []string `toml:"dev-dependencies"`
			} `toml:"uv"`
			Poetry struct {
				poetryTable
				Dev   map[string]any         `toml:"dev-dependencies"`
				Group map[string]poetryTable `toml:"group"`
			} `toml:"poetry"`
			PDM struct {
				Dev map[string][]string `toml:"dev-dependencies"`
			} `toml:"pdm"`
		} `toml:"tool"`
	}
	if err := toml.Unmarshal(data, &project); err != nil {
		return false, fmt.Errorf("%s: %w", pyproject, err)
	}
	check(project.Project.Dependencies...)
	check(project.Tool.UV.Dev...)
	for _, entries := range project.Groups {
		for _, entry := range entries {
			if req, ok := entry.(string); ok {
				check(req)
			}
		}
	}
	for _, groups := range []map[string][]string{project.Project.OptionalDependencies, project.Tool.PDM.Dev} {
		for _, list := range groups {
			check(list...)
		}
	}
	for _, table := range []map[string]any{project.Tool.Poetry.Dependencies, project.Tool.Poetry.Dev} {
		for name := range table {
			check(name)
		}
	}
	for _, group := range project.Tool.Poetry.Group {
		for name := range group.Dependencies {
			check(name)
		}
	}
	return found, nil
}

func manifestIdentity(dir string, targets []string) (Identity, error) {
	for _, target := range targets {
		file := filepath.Join(dir, Manifests[target])
		data, err := readOptional(file)
		if err == nil && data == nil {
			continue
		}
		var identity Identity
		if err == nil {
			switch target {
			case TargetPy:
				var manifest struct{ Project Identity }
				err = toml.Unmarshal(data, &manifest)
				identity = manifest.Project
			case TargetGo:
				identity.Name = modfile.ModulePath(data)
			default:
				err = json.Unmarshal(data, &identity)
			}
		}
		if err != nil {
			return Identity{}, fmt.Errorf("%s: %w", file, err)
		}
		if identity.Name != "" {
			identity.Version = cmp.Or(identity.Version, unversioned)
			return identity, nil
		}
	}
	return Identity{}, nil
}

type SourceRules struct {
	root, top  string
	docker     *patternmatcher.PatternMatcher
	submodules map[string]bool
	patterns   map[string][]gitignore.Pattern
	generated  []string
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
	s := &SourceRules{root: root, top: cmp.Or(CheckoutRoot(root), root), docker: docker, patterns: map[string][]gitignore.Pattern{}}
	for target := range slots {
		if files, err := readSlot(root, target); err == nil && len(files) != 0 {
			s.generated = append(s.generated, slotDirectory(root, target))
		}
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
	for part := range strings.SplitSeq(rel, "/") {
		if part == ".git" || strings.HasPrefix(part, generatedTemp) {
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
	for i := len(parts) - 1; i >= 0; i-- {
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
			s.patterns[strings.Clone(folder)] = patterns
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
