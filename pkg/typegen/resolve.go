package typegen

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/internal/flong"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/tooling"
	"github.com/holon-sh/om"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
)

const (
	ContractFile = "holon-contract.json"
	unversioned  = "0.0.0"
)

//go:embed tsc.cjs
var tscScript string

type (
	Finding     = flong.Finding
	SignIn      func(ctx context.Context, resource string) (string, error)
	AppContract func(ctx context.Context, app string) (*Document, error)
)

type Options struct {
	Env            []string
	HTTPClient     *http.Client
	Stdout, Stderr io.Writer
	SignIn         SignIn
	AppContract    AppContract
	Run            func(ctx context.Context, language, toolingDir string, args []string, stdout io.Writer) error
}

func (o Options) defaults() Options {
	o.HTTPClient = cmp.Or(o.HTTPClient, &http.Client{Timeout: 30 * time.Second})
	o.Stdout, o.Stderr = cmp.Or(o.Stdout, io.Discard), cmp.Or(o.Stderr, io.Discard)
	return o
}

type Served struct {
	ServerInfo   json.RawMessage         `json:"serverInfo"`
	Capabilities *mcp.ServerCapabilities `json:"capabilities"`
	Lists        map[string]ServedList   `json:"lists"`
	Vendored     []string                `json:"vendored,omitempty"`
	Undeclared   []string                `json:"undeclared,omitempty"`
	Signatures   json.RawMessage         `json:"signatures,omitempty"`
}

type ServedList struct {
	Pages []json.RawMessage `json:"pages"`
	Error string            `json:"error,omitempty"`
}

func (s *Served) pages(method string) ([]json.RawMessage, error) {
	list := s.Lists[method]
	if list.Error != "" {
		return nil, errors.New(list.Error)
	}
	return list.Pages, nil
}

type RunnerError struct {
	Status int
	Stderr string
}

func (e *RunnerError) Error() string {
	return fmt.Sprintf("contract runner exited with status %d: %s", e.Status, strings.TrimSpace(e.Stderr))
}

type typeLanguage struct {
	flags           []string
	runner          string
	programs, probe []string
}

var (
	serverTimeout = 30 * time.Second
	typeLanguages = map[string]typeLanguage{
		"typescript": {[]string{"--experimental-vm-modules", "--no-warnings"}, "runner.mjs", []string{"node"}, []string{"-e", "process.exit(Number(process.versions.node.split('.')[0]) < 22 ? 1 : 0)"}},
		"python":     {nil, "extract.py", []string{"python3", "python3.15", "python3.14", "python3.13", "python3.12", "python3.11"}, []string{"-I", "-c", "import sys; sys.exit(sys.version_info < (3, 11))"}},
	}
	nodePermissionFlags sync.Map
)

func RunnerCommand(language, dir string, readRoots ...string) []string {
	return runnerCommand(language, dir, "--permission", readRoots...)
}

func runnerCommand(language, dir, permFlag string, readRoots ...string) []string {
	var args []string
	if language == "typescript" {
		args = append(args, permFlag, "--disallow-code-generation-from-strings")
		for _, root := range outermostRoots(append([]string{dir}, readRoots...)) {
			args = append(args, "--allow-fs-read="+root)
		}
	}
	return append(append(args, typeLanguages[language].flags...), filepath.Join(dir, typeLanguages[language].runner))
}

// outermostRoots drops the roots inside another root: Node.js denies reading a directory granted after one it contains.
func outermostRoots(roots []string) []string {
	var outermost []string
	for _, root := range roots {
		if root == "" || slices.ContainsFunc(outermost, func(kept string) bool { return lexicallyInside(root, kept) }) {
			continue
		}
		outermost = append(slices.DeleteFunc(outermost, func(kept string) bool { return lexicallyInside(kept, root) }), root)
	}
	return outermost
}

func nodePermissionFlag(ctx context.Context, program string) (string, error) {
	key, _ := exec.LookPath(program)
	key = cmp.Or(key, program)
	if cached, ok := nodePermissionFlags.Load(key); ok {
		return cached.(string), nil
	}
	for _, flag := range []string{"--permission", "--experimental-permission"} {
		cmd := exec.CommandContext(ctx, program, flag, "--disallow-code-generation-from-strings", "-e", "")
		cmd.Env = []string{"TZ=UTC"}
		if cmd.Run() == nil {
			nodePermissionFlags.Store(key, flag)
			return flag, nil
		}
	}
	return "", cmp.Or(ctx.Err(), fmt.Errorf("%s does not support Node.js --permission; install Node 22 or newer", program))
}

func evalPath(p string) string {
	real, _ := filepath.EvalSymlinks(p)
	return real
}

func projectScope(dir string) string {
	if root := CheckoutRoot(dir); root != "" {
		return root
	}
	home, _ := os.UserHomeDir()
	stops := []string{filepath.Clean(os.TempDir()), evalPath(os.TempDir()), home, evalPath(home)}
	scope := dir
	for d := filepath.Dir(dir); d != filepath.Dir(d) && !slices.Contains(stops, d); d = filepath.Dir(d) {
		if IsFile(filepath.Join(d, "tsconfig.json")) || IsFile(filepath.Join(d, "package.json")) {
			scope = d
		}
	}
	return scope
}

func sandboxReadRoots(toolingDir, origin string) []string {
	var roots []string
	seen, visited := map[string]bool{}, map[string]bool{}
	add := func(p string) {
		for _, path := range []string{p, evalPath(p)} {
			if path != "" && !seen[path] {
				seen[path] = true
				roots = append(roots, path)
			}
		}
	}
	addChain := func(p string) {
		for range 16 {
			add(p)
			target, err := os.Readlink(p)
			if err != nil {
				return
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(p), target)
			}
			p = filepath.Clean(target)
		}
	}
	var walkNodeModules func(start, scope string)
	checkPkg := func(p string, mode os.FileMode) {
		if mode&os.ModeSymlink == 0 {
			return
		}
		target := evalPath(p)
		if target == "" || !IsFile(filepath.Join(target, "package.json")) {
			return
		}
		addChain(p)
		for d := filepath.Dir(target); d != filepath.Dir(d); d = filepath.Dir(d) {
			if filepath.Base(d) == "node_modules" {
				add(d)
				break
			}
		}
		walkNodeModules(target, projectScope(target))
	}
	walkNodeModules = func(start, scope string) {
		for d := start; ; d = filepath.Dir(d) {
			nm := filepath.Join(d, "node_modules")
			if realNM := evalPath(nm); realNM != "" && filepath.Base(realNM) == "node_modules" && !visited[realNM] {
				visited[realNM] = true
				addChain(nm)
				entries, _ := os.ReadDir(realNM)
				for _, entry := range entries {
					p := filepath.Join(realNM, entry.Name())
					if strings.HasPrefix(entry.Name(), "@") {
						if info, err := os.Stat(p); err == nil && info.IsDir() {
							if entry.Type()&os.ModeSymlink != 0 {
								addChain(p)
							}
							scoped, _ := os.ReadDir(p)
							for _, sub := range scoped {
								checkPkg(filepath.Join(p, sub.Name()), sub.Type())
							}
						}
					} else {
						checkPkg(p, entry.Type())
					}
				}
			}
			if d == scope || filepath.Dir(d) == d {
				break
			}
		}
	}
	add(toolingDir)
	resolved := cmp.Or(evalPath(origin), origin)
	scope := projectScope(resolved)
	add(origin)
	add(scope)
	walkNodeModules(resolved, scope)
	return roots
}

type CheckSpec struct {
	Language  string
	Entry     string
	Extra     []string
	HasConfig bool
	DevNull   string
}

func HookFiles(dir, language string) []string {
	hooks, err := hookartifact.Discover(os.DirFS(dir))
	if err != nil {
		return nil
	}
	var files []string
	for _, h := range hooks {
		if language == "python" && h.Runtime == "python" || language == "typescript" && h.Runtime == "node" {
			files = append(files, h.Path)
		}
	}
	return files
}

func CheckArgs(spec CheckSpec) []string {
	if spec.Language == "python" {
		args := []string{"-P", "-m", "mypy", "--no-incremental", "--cache-dir", spec.DevNull, "--check-untyped-defs", "--explicit-package-bases", "--exclude", `/(\.venv|venv|node_modules)/`}
		if spec.Entry == "" && len(spec.Extra) == 0 {
			return append(args, ".")
		}
		if spec.Entry != "" {
			args = append(args, spec.Entry)
		}
		return append(args, spec.Extra...)
	}
	if spec.HasConfig && len(spec.Extra) > 0 {
		return slices.Concat([]string{"-e", tscScript, "--", "hooks"}, spec.Extra)
	}
	args := []string{"-e", tscScript, "--", "tsc", "--noEmit"}
	if !spec.HasConfig {
		args = append(args, "--strict", "--skipLibCheck", "--allowJs", "--target", "ES2023", "--module", "NodeNext", "--moduleResolution", "NodeNext", "--allowImportingTsExtensions", spec.Entry)
		args = append(args, spec.Extra...)
	}
	return args
}

func (l typeLanguage) localProgram(ctx context.Context) (string, error) {
	for _, program := range l.programs {
		cmd := exec.CommandContext(ctx, program, l.probe...)
		if program == "node" {
			cmd.Env = []string{"TZ=UTC"}
		}
		if cmd.Run() == nil {
			return program, nil
		}
	}
	return "", cmp.Or(ctx.Err(), fmt.Errorf("install a supported interpreter (%s)", strings.Join(l.programs, ", ")))
}

type missingPackage struct{ language, name, diagnostic string }

func (m *missingPackage) Error() string {
	name, hint := m.name, "install the application's dependencies"
	if m.language == "python" {
		if name == "holon" {
			name = PythonRuntime + " (Python module holon)"
		}
		hint += " (for example, run uv sync)"
	}
	return fmt.Sprintf("%s is not installed; %s", name, hint)
}

func withTooling(fn func(dir string) error) error {
	root, err := os.MkdirTemp("", "holon-types-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	if err := tooling.Unpack(root); err != nil {
		return err
	}
	return fn(root)
}

type preparedSource struct {
	origin, entry string
	clientRoot    string
	metadata      *Metadata
	server        *mcpregistry.Descriptor
	clients       map[string]string
	freshClients  bool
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

func parseContractFile(p string, data []byte) (*Document, error) {
	doc, err := ParseDocument(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if doc.Schema == nil {
		return nil, fmt.Errorf("%s has no contract", p)
	}
	return doc, nil
}

func readCommittedContract(dir string, identity Identity) (*Document, error) {
	p := filepath.Join(dir, ContractFile)
	data, err := readOptional(p)
	if err != nil || data == nil {
		return nil, err
	}
	doc, err := parseContractFile(p, data)
	if err != nil {
		return nil, err
	}
	if identity != (Identity{}) && doc.Identity != identity {
		return nil, fmt.Errorf("%s describes %s but server.json names %s", p, doc.Identity, identity)
	}
	return doc, nil
}

func isContractJSON(p string, data []byte) bool {
	if !strings.EqualFold(filepath.Ext(p), ".json") {
		return false
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(data, &top) == nil {
		if _, ok := top["openapi"]; ok {
			return false
		}
		if _, ok := top["swagger"]; ok {
			return false
		}
		if _, ok := top["identity"]; ok {
			return true
		}
	}
	return filepath.Base(p) == ContractFile
}

func extractSources(ctx context.Context, sources []*preparedSource, o Options, drift bool) error {
	return extractSourcesWithTooling(ctx, "", sources, o, drift)
}

func extractSourcesWithTooling(ctx context.Context, toolingDir string, sources []*preparedSource, o Options, drift bool) error {
	type job struct {
		src       *preparedSource
		committed *Document
		served    *Served
		err       error
	}
	var jobs []job
	needsTooling := false
	for _, s := range sources {
		if s.metadata.Schema != nil {
			continue
		}
		doc, err := readCommittedContract(s.origin, s.metadata.Identity)
		if err != nil {
			return err
		}
		if s.language() == "go" && o.Run == nil {
			supported, err := goSupportsExtract(ctx, s.origin, o.Env)
			if err != nil {
				if doc != nil {
					s.metadata = doc.Metadata
					continue
				}
				if missing, ok := errors.AsType[*missingPackage](err); ok {
					return fmt.Errorf("%s: %s is not installed; install the application's dependencies, or commit its contract (holon types generate --contract %s -o %s)\n%s", s.origin, missing.name, s.origin, filepath.Join(s.origin, ContractFile), missing.diagnostic)
				}
				return fmt.Errorf("%s: %w", s.origin, err)
			}
			if !supported {
				if doc != nil {
					s.metadata = doc.Metadata
				}
				continue
			}
		}
		if s.language() != "go" {
			needsTooling = true
		}
		jobs = append(jobs, job{src: s, committed: doc})
	}
	if len(jobs) == 0 {
		return nil
	}
	runAll := func(dir string) error {
		var group sync.WaitGroup
		for i := range jobs {
			group.Go(func() { jobs[i].served, jobs[i].err = runServer(ctx, dir, jobs[i].src, o) })
		}
		group.Wait()
		return nil
	}
	if needsTooling && toolingDir == "" {
		if err := withTooling(runAll); err != nil {
			return err
		}
	} else if err := runAll(toolingDir); err != nil {
		return err
	}
	for _, j := range jobs {
		s := j.src
		if missing, ok := errors.AsType[*missingPackage](j.err); ok {
			if j.committed == nil {
				return fmt.Errorf("%s: %s, or commit its contract (holon types generate --contract %s -o %s)\n%s", s.origin, missing, s.origin, filepath.Join(s.origin, ContractFile), missing.diagnostic)
			}
			s.metadata.Identity, s.metadata.Schema = j.committed.Identity, j.committed.Schema
			continue
		}
		if j.err != nil {
			return j.err
		}
		if err := s.extract(j.served); err != nil {
			return err
		}
		if drift && j.committed != nil && len(Changes(j.committed.Metadata, s.metadata))+len(Changes(s.metadata, j.committed.Metadata)) != 0 {
			contract := filepath.Join(s.origin, ContractFile)
			return fmt.Errorf("%s is stale: the server answers a different contract; regenerate it with holon types generate --contract %s -o %s", contract, s.origin, contract)
		}
	}
	return nil
}

func runServer(ctx context.Context, toolingDir string, s *preparedSource, o Options) (*Served, error) {
	language := s.language()
	var stdout bytes.Buffer
	var err error
	if language == "go" {
		if o.Run != nil {
			args := append([]string{s.origin, s.entry, encoded(clientExtensions), "{}"}, runtimecontract.CatalogMethods...)
			err = o.Run(ctx, language, toolingDir, args, &stdout)
		} else {
			err = runLocalGo(ctx, s.origin, s.clientRoot, s.entry, encoded(clientExtensions), s.clients, &stdout, o.Env)
		}
	} else {
		clients := s.clients
		if len(clients) == 0 {
			target, name, text := TargetPy, pythonModule, pythonEmpty
			if language == "typescript" {
				target = TargetTS
				files, _ := typeScriptSlot(target, Identity{"holon-contract", unversioned}, "", "", nil)
				name, text = typeScriptModule, string(files[typeScriptModule])
			}
			clients = map[string]string{path.Join(slots[target].directory, name): text}
		}
		args := append([]string{s.origin, s.entry, encoded(clientExtensions), encoded(clients)}, runtimecontract.CatalogMethods...)
		if o.Run != nil {
			err = o.Run(ctx, language, toolingDir, args, &stdout)
		} else {
			err = runLocalWithOptions(ctx, toolingDir, language, args, &stdout, o.Env, s.freshClients)
		}
	}
	if _, ok := errors.AsType[*missingPackage](err); ok {
		return nil, err
	}
	if failed, ok := errors.AsType[*RunnerError](err); ok && failed.Status == 3 && language != "go" {
		lines := strings.Split(strings.TrimRight(failed.Stderr, "\n"), "\n")
		return nil, &missingPackage{language: language, name: lines[len(lines)-1], diagnostic: strings.Join(lines[:len(lines)-1], "\n")}
	} else if ok && failed.Status == 2 {
		return nil, fmt.Errorf("%s: %s", s.origin, strings.TrimSpace(failed.Stderr))
	} else if err != nil {
		return nil, fmt.Errorf("%s: %w", s.origin, err)
	}
	result := &Served{}
	if err := json.Unmarshal(stdout.Bytes(), result); err != nil {
		return nil, fmt.Errorf("%s: the contract runner printed no answers: %w", s.origin, err)
	}
	return result, nil
}

func goDirContains(dir string, needles ...string) map[string]bool {
	found := make(map[string]bool, len(needles))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return found
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, needle := range needles {
			if !found[needle] && bytes.Contains(data, []byte(needle)) {
				found[needle] = true
			}
		}
	}
	return found
}

var goEnvAllowed = map[string]bool{
	"PATH": true, "HOME": true, "USERPROFILE": true, "TMPDIR": true, "TEMP": true, "TMP": true,
	"GOTMPDIR": true, "GOPATH": true, "GOMODCACHE": true, "GOCACHE": true, "GOPROXY": true, "GOWORK": true,
	"GOSUMDB": true, "GONOSUMDB": true, "GONOPROXY": true, "GOPRIVATE": true, "GOFLAGS": true,
	"GOENV": true, "GOEXPERIMENT": true, "GOTOOLCHAIN": true, "CGO_ENABLED": true,
	"CC": true, "CXX": true, "SDKROOT": true, "SYSTEMROOT": true,
}

func goToolEnv(env []string, extra ...string) []string {
	var out []string
	for _, entry := range commandenv.Environ(env) {
		key, _, ok := strings.Cut(entry, "=")
		if ok && goEnvAllowed[strings.ToUpper(key)] {
			out = append(out, entry)
		}
	}
	out = append(out, "TZ=UTC")
	return append(out, extra...)
}

func goSupportsExtract(ctx context.Context, dir string, env []string) (bool, error) {
	if findUp(dir, "go.mod") == "" {
		return false, nil
	}
	found := goDirContains(dir, "func main(", "HOLON_EXTRACT", `"`+GoRuntimeModule+`"`)
	if !found["func main("] {
		return false, nil
	}
	if found["HOLON_EXTRACT"] {
		return true, nil
	}
	if !found[`"`+GoRuntimeModule+`"`] {
		return false, nil
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return false, &missingPackage{name: "go", diagnostic: err.Error()}
	}
	limited, cancel := context.WithTimeout(ctx, serverTimeout)
	defer cancel()
	toolEnv := goToolEnv(env)
	pkgCmd := exec.CommandContext(limited, goBin, "list", "-f", "{{.Dir}}", GoRuntimeModule)
	pkgCmd.Dir, pkgCmd.Env = dir, toolEnv
	if pkgOut, pkgErr := pkgCmd.Output(); pkgErr == nil {
		if pkgDir := strings.TrimSpace(string(pkgOut)); pkgDir != "" {
			if info, statErr := os.Stat(pkgDir); statErr == nil && info.IsDir() {
				return goDirContains(pkgDir, "HOLON_EXTRACT")["HOLON_EXTRACT"], nil
			}
		}
	}
	cmd := exec.CommandContext(limited, goBin, "list", "-m", "-json", GoRuntimeModule)
	var listErr bytes.Buffer
	cmd.Dir, cmd.Env, cmd.Stderr = dir, toolEnv, &listErr
	out, err := cmd.Output()
	if err != nil {
		diag := strings.TrimSpace(listErr.String())
		if diag == "" {
			diag = err.Error()
		}
		return false, &missingPackage{name: GoRuntimeModule, diagnostic: diag}
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return false, nil
	}
	var mod struct {
		Dir     string
		Replace *struct{ Dir string }
	}
	if err := json.Unmarshal(out, &mod); err != nil {
		return false, &missingPackage{name: GoRuntimeModule, diagnostic: err.Error()}
	}
	sdkDir := mod.Dir
	if mod.Replace != nil && mod.Replace.Dir != "" {
		sdkDir = mod.Replace.Dir
	}
	if sdkDir == "" {
		dlCmd := exec.CommandContext(limited, goBin, "mod", "download", "-json", GoRuntimeModule)
		dlCmd.Dir, dlCmd.Env = dir, toolEnv
		var dlErr bytes.Buffer
		dlCmd.Stderr = &dlErr
		dlOut, runErr := dlCmd.Output()
		var dl struct{ Dir, Error string }
		_ = json.Unmarshal(dlOut, &dl)
		if runErr != nil || dl.Error != "" || dl.Dir == "" {
			diag := strings.TrimSpace(cmp.Or(dl.Error, dlErr.String()))
			if diag == "" && runErr != nil {
				diag = runErr.Error()
			}
			return false, &missingPackage{name: GoRuntimeModule, diagnostic: diag}
		}
		sdkDir = dl.Dir
	}
	return goDirContains(sdkDir, "HOLON_EXTRACT")["HOLON_EXTRACT"], nil
}

func isEmbedFSDecl(gen *ast.GenDecl) bool {
	for _, spec := range gen.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok || vs.Type == nil {
			continue
		}
		if sel, ok := vs.Type.(*ast.SelectorExpr); ok && sel.Sel.Name == "FS" {
			return true
		}
	}
	return false
}

func splitEmbedPatterns(s string) []string {
	var patterns []string
	for s = strings.TrimLeft(s, " \t"); s != ""; s = strings.TrimLeft(s, " \t") {
		if s[0] == '"' || s[0] == '`' {
			end := 1
			for end < len(s) {
				if s[0] == '"' && s[end] == '\\' && end+1 < len(s) {
					end += 2
					continue
				}
				if s[end] == s[0] {
					end++
					break
				}
				end++
			}
			if unquoted, err := strconv.Unquote(s[:end]); err == nil && unquoted != "" {
				patterns = append(patterns, unquoted)
			}
			s = s[end:]
			continue
		}
		word, rest, _ := strings.Cut(s, " ")
		if i := strings.IndexByte(word, '\t'); i >= 0 {
			word, rest = s[:i], s[i+1:]
		}
		patterns, s = append(patterns, word), rest
	}
	return patterns
}

func embedPatternSatisfied(dir, pattern string, allPrefix bool) bool {
	matches, err := filepath.Glob(filepath.Join(dir, filepath.FromSlash(pattern)))
	if err != nil {
		return false
	}
	for _, m := range matches {
		info, err := os.Stat(m)
		if err != nil {
			continue
		}
		if info.Mode().IsRegular() {
			return true
		}
		if info.IsDir() {
			hasFile := false
			_ = filepath.WalkDir(m, func(p string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return nil
				}
				if p != m && !allPrefix && (strings.HasPrefix(d.Name(), ".") || strings.HasPrefix(d.Name(), "_")) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				if d.Type().IsRegular() {
					hasFile = true
					return filepath.SkipAll
				}
				return nil
			})
			if hasFile {
				return true
			}
		}
	}
	return false
}

func embedPlaceholderPath(pattern string, isDirCapable bool) string {
	var b strings.Builder
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '*':
			b.WriteString("placeholder")
		case '?':
			b.WriteByte('x')
		case '[':
			if end := strings.IndexByte(pattern[i+1:], ']'); end >= 0 {
				b.WriteByte('a')
				i += end + 1
				continue
			}
			b.WriteByte(pattern[i])
		default:
			b.WriteByte(pattern[i])
		}
	}
	concrete := path.Clean(b.String())
	if isDirCapable && path.Ext(concrete) == "" {
		return path.Join(concrete, "placeholder.txt")
	}
	return concrete
}

func goEmbedPlaceholders(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	fset := token.NewFileSet()
	var missing []string
	seen := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments)
		if err != nil {
			continue
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			isFS := isEmbedFSDecl(gen)
			groups := make([]*ast.CommentGroup, 0, len(gen.Specs)+1)
			if gen.Doc != nil {
				groups = append(groups, gen.Doc)
			}
			for _, spec := range gen.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok && vs.Doc != nil {
					groups = append(groups, vs.Doc)
				}
			}
			for _, cg := range groups {
				for _, comment := range cg.List {
					rest, ok := strings.CutPrefix(comment.Text, "//go:embed ")
					if !ok {
						rest, ok = strings.CutPrefix(comment.Text, "//go:embed\t")
					}
					if !ok {
						continue
					}
					for _, rawPat := range splitEmbedPatterns(rest) {
						rawPat, allPrefix := strings.CutPrefix(rawPat, "all:")
						clean := path.Clean(rawPat)
						if clean == "." || !filepath.IsLocal(filepath.FromSlash(clean)) || embedPatternSatisfied(dir, clean, allPrefix) {
							continue
						}
						rel := embedPlaceholderPath(clean, isFS || allPrefix)
						if !seen[rel] {
							seen[rel] = true
							missing = append(missing, rel)
						}
					}
				}
			}
		}
	}
	return missing
}

func writeGoOverlay(tmpDir, realDir, realClientRoot string, clients map[string]string) (string, error) {
	embedMissing := goEmbedPlaceholders(realDir)
	if len(clients) == 0 && len(embedMissing) == 0 {
		return "", nil
	}
	replace := make(map[string]string, len(clients)+len(embedMissing))
	idx := 0
	for _, rel := range slices.Sorted(maps.Keys(clients)) {
		clean := filepath.FromSlash(path.Clean(rel))
		if !filepath.IsLocal(clean) {
			continue
		}
		tmpFile := filepath.Join(tmpDir, fmt.Sprintf("client-%d-%s", idx, filepath.Base(clean)))
		idx++
		if err := os.WriteFile(tmpFile, []byte(clients[rel]), 0o600); err != nil {
			return "", err
		}
		replace[filepath.Join(realClientRoot, clean)] = tmpFile
	}
	if len(embedMissing) > 0 {
		placeholder := filepath.Join(tmpDir, "embed-placeholder")
		if err := os.WriteFile(placeholder, []byte{}, 0o600); err != nil {
			return "", err
		}
		for _, rel := range embedMissing {
			replace[filepath.Join(realDir, filepath.FromSlash(rel))] = placeholder
		}
	}
	data, err := json.Marshal(struct {
		Replace map[string]string `json:"Replace"`
	}{Replace: replace})
	if err != nil {
		return "", err
	}
	overlayPath := filepath.Join(tmpDir, "overlay.json")
	return overlayPath, os.WriteFile(overlayPath, data, 0o600)
}

func runLocalGo(ctx context.Context, dir, clientRoot, entry, extensions string, clients map[string]string, stdout io.Writer, env []string) error {
	goBin, err := exec.LookPath("go")
	if err != nil {
		return &missingPackage{name: "go", diagnostic: err.Error()}
	}
	realDir := cmp.Or(evalPath(dir), dir)
	realClientRoot := realDir
	if clientRoot != "" {
		realClientRoot = cmp.Or(evalPath(clientRoot), clientRoot)
	} else if goMod := findUp(realDir, "go.mod"); goMod != "" {
		realClientRoot = filepath.Dir(goMod)
	}
	goTmpDir := ""
	for _, entry := range commandenv.Environ(env) {
		if v, ok := strings.CutPrefix(entry, "GOTMPDIR="); ok && v != "" {
			goTmpDir = v
		}
	}
	tmpDir, err := os.MkdirTemp(goTmpDir, "holon-go-extract-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	overlayPath, err := writeGoOverlay(tmpDir, realDir, realClientRoot, clients)
	if err != nil {
		return err
	}
	limited, cancel := context.WithTimeout(ctx, serverTimeout)
	defer cancel()
	binPath := filepath.Join(tmpDir, "extract")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}
	buildArgs := []string{"build", "-buildvcs=false"}
	if overlayPath != "" {
		buildArgs = append(buildArgs, "-overlay="+overlayPath)
	}
	buildArgs = append(buildArgs, "-o", binPath, ".")
	var stderr bytes.Buffer
	if err := commandenv.RunStreaming(limited, realDir, goBin, buildArgs, goToolEnv(env), io.Discard, &stderr); err != nil {
		if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("%s: no catalog within %s", entry, serverTimeout)
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return &RunnerError{Status: exit.ExitCode(), Stderr: stderr.String()}
		}
		return err
	}
	isoDir := filepath.Join(tmpDir, "run")
	if err := os.MkdirAll(isoDir, 0o700); err != nil {
		return err
	}
	execEnv := []string{
		"HOLON_EXTRACT=1",
		"HOLON_EXTRACT_EXTENSIONS=" + extensions,
		"TZ=UTC",
		"PATH=",
		"HOME=" + isoDir,
		"TMPDIR=" + isoDir,
	}
	stderr.Reset()
	err = commandenv.RunStreaming(limited, realDir, binPath, nil, execEnv, stdout, &stderr)
	if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return fmt.Errorf("%s: no catalog within %s", entry, serverTimeout)
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return &RunnerError{Status: exit.ExitCode(), Stderr: stderr.String()}
	}
	return err
}

func swapASCIIWordCase(s string) string {
	b := []byte(s)
	for i, c := range b {
		switch {
		case c >= 'a' && c <= 'z':
			b[i] = c - 'a' + 'A'
		case c >= 'A' && c <= 'Z':
			b[i] = c - 'A' + 'a'
		}
	}
	return string(b)
}

// tsSyncProbePaths returns the case-swapped path(s) of typescript/dist/api/options.js
// probed by TypeScript 7.1's inferUseCaseSensitiveFileNames() under Node --permission.
func tsSyncProbePaths(origin string) []string {
	opts := findUp(origin, filepath.Join("node_modules", "typescript", "dist", "api", "options.js"))
	if opts == "" {
		return nil
	}
	var paths []string
	for _, p := range []string{opts, evalPath(opts)} {
		if p != "" {
			if swapped := swapASCIIWordCase(p); !slices.Contains(paths, swapped) {
				paths = append(paths, swapped)
			}
		}
	}
	return paths
}

func hasHolonSignatures(origin string) bool {
	pkgPath := findUp(origin, filepath.Join("node_modules", "holon-sh", "package.json"))
	if pkgPath == "" {
		return false
	}
	data, err := os.ReadFile(pkgPath)
	if err != nil {
		return false
	}
	var manifest struct {
		Exports map[string]json.RawMessage `json:"exports"`
	}
	return json.Unmarshal(data, &manifest) == nil && len(manifest.Exports["./signatures"]) > 0
}

func deriveEnv(env []string, sigDir string) []string {
	out := []string{
		"TZ=UTC",
		"HOME=" + sigDir,
		"USERPROFILE=" + sigDir,
		"TMPDIR=" + sigDir,
		"TEMP=" + sigDir,
		"TMP=" + sigDir,
	}
	for _, entry := range commandenv.Environ(env) {
		key, _, ok := strings.Cut(entry, "=")
		if ok && (strings.EqualFold(key, "PATH") || strings.EqualFold(key, "SYSTEMROOT")) {
			out = append(out, entry)
		}
	}
	return out
}

func rejectSymlinkInPath(root, rel string) error {
	clean := path.Clean(rel)
	if !filepath.IsLocal(filepath.FromSlash(clean)) {
		return fmt.Errorf("%s: path escapes %s", rel, root)
	}
	cur := root
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		info, err := os.Lstat(cur)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s: refusing to stage temporary clients through symlink %s", root, cur)
		}
	}
	return nil
}

func stageTempTSClients(appRoot string, clients map[string]string, freshClients bool) (func(), error) {
	bySlot := map[string]map[string]string{}
	for rel, content := range clients {
		clean := path.Clean(rel)
		if !filepath.IsLocal(filepath.FromSlash(clean)) || !strings.HasPrefix(clean, "generated/") {
			continue
		}
		parts := strings.SplitN(clean, "/", 3)
		if len(parts) < 3 {
			continue
		}
		slot := path.Join(parts[0], parts[1])
		if bySlot[slot] == nil {
			bySlot[slot] = map[string]string{}
		}
		bySlot[slot][clean] = content
	}
	if len(bySlot) == 0 {
		return func() {}, nil
	}
	if err := rejectSymlinkInPath(appRoot, "generated"); err != nil {
		return nil, err
	}
	for _, slot := range slices.Sorted(maps.Keys(bySlot)) {
		if err := rejectSymlinkInPath(appRoot, slot); err != nil {
			return nil, err
		}
		for _, rel := range slices.Sorted(maps.Keys(bySlot[slot])) {
			if err := rejectSymlinkInPath(appRoot, rel); err != nil {
				return nil, err
			}
		}
	}
	var undo []func()
	var once sync.Once
	restore := func() {
		once.Do(func() {
			for i := len(undo) - 1; i >= 0; i-- {
				undo[i]()
			}
		})
	}
	generatedDir := filepath.Join(appRoot, "generated")
	_, genStatErr := os.Lstat(generatedDir)
	generatedExisted := genStatErr == nil
	if !freshClients {
		var createdFiles, createdDirs []string
		var ensureDir func(d string) error
		ensureDir = func(d string) error {
			if info, err := os.Lstat(d); err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("%s: refusing to stage temporary clients through symlink %s", appRoot, d)
				}
				return nil
			}
			if err := ensureDir(filepath.Dir(d)); err != nil {
				return err
			}
			if err := os.Mkdir(d, 0o755); err != nil {
				return err
			}
			createdDirs = append(createdDirs, d)
			return nil
		}
		for _, files := range bySlot {
			for _, rel := range slices.Sorted(maps.Keys(files)) {
				target := filepath.Join(appRoot, filepath.FromSlash(rel))
				if _, err := os.Lstat(target); err == nil {
					continue
				}
				if err := ensureDir(filepath.Dir(target)); err != nil {
					restore()
					return nil, err
				}
				if err := os.WriteFile(target, []byte(files[rel]), 0o644); err != nil {
					restore()
					return nil, err
				}
				createdFiles = append(createdFiles, target)
			}
		}
		undo = append(undo, func() {
			for _, f := range createdFiles {
				_ = os.Remove(f)
			}
			for i := len(createdDirs) - 1; i >= 0; i-- {
				_ = os.Remove(createdDirs[i])
			}
		})
		return restore, nil
	}
	for _, slot := range slices.Sorted(maps.Keys(bySlot)) {
		slotDir := filepath.Join(appRoot, filepath.FromSlash(slot))
		backupDir := ""
		if _, err := os.Lstat(slotDir); err == nil {
			tmpBackup, err := os.MkdirTemp(appRoot, generatedTemp)
			if err != nil {
				restore()
				return nil, err
			}
			_ = os.Remove(tmpBackup)
			if err := os.Rename(slotDir, tmpBackup); err != nil {
				restore()
				return nil, err
			}
			backupDir = tmpBackup
		}
		undo = append(undo, func() {
			_ = os.RemoveAll(slotDir)
			if backupDir != "" {
				_ = os.Rename(backupDir, slotDir)
			} else if !generatedExisted {
				_ = os.Remove(generatedDir)
			}
		})
		for _, rel := range slices.Sorted(maps.Keys(bySlot[slot])) {
			target := filepath.Join(appRoot, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				restore()
				return nil, err
			}
			if err := os.WriteFile(target, []byte(bySlot[slot][rel]), 0o644); err != nil {
				restore()
				return nil, err
			}
		}
	}
	return restore, nil
}

func runLocal(ctx context.Context, toolingDir, language string, args []string, stdout io.Writer, env []string) error {
	return runLocalWithOptions(ctx, toolingDir, language, args, stdout, env, false)
}

func runLocalWithOptions(ctx context.Context, toolingDir, language string, args []string, stdout io.Writer, env []string, freshClients bool) error {
	l := typeLanguages[language]
	run := func(program string) error {
		limited, cancel := context.WithTimeout(ctx, serverTimeout)
		defer cancel()
		var stderr bytes.Buffer
		dir, runArgs, runEnv, permFlag := filepath.Join(toolingDir, language), args, commandenv.Environ(env), "--permission"
		if language == "python" && freshClients {
			runArgs = append(slices.Clone(args), "--fresh-clients")
		}
		var readRoots, runnerFlags []string
		if language == "typescript" {
			var err error
			if permFlag, err = nodePermissionFlag(ctx, program); err != nil {
				return err
			}
			dir = cmp.Or(evalPath(dir), dir)
			runArgs = slices.Clone(args)
			runArgs[0] = cmp.Or(evalPath(args[0]), args[0])
			readRoots = sandboxReadRoots(dir, runArgs[0])
			runEnv = []string{"TZ=UTC"}
			if len(runArgs) >= 4 && runArgs[2] != "--imports" {
				clientsFile, err := os.CreateTemp(dir, "clients-*.json")
				if err != nil {
					return err
				}
				clientsPath := clientsFile.Name()
				defer os.Remove(clientsPath)
				if _, err := clientsFile.WriteString(runArgs[3]); err != nil {
					_ = clientsFile.Close()
					return err
				}
				if err := clientsFile.Close(); err != nil {
					return err
				}
				if hasHolonSignatures(runArgs[0]) {
					sigDir, err := os.MkdirTemp(dir, "sig-")
					if err != nil {
						return err
					}
					defer os.RemoveAll(sigDir)
					sigPath := filepath.Join(sigDir, "signatures.json")
					var clientsMap map[string]string
					_ = json.Unmarshal([]byte(runArgs[3]), &clientsMap)
					restoreClients, err := stageTempTSClients(runArgs[0], clientsMap, freshClients)
					if err != nil {
						return err
					}
					defer restoreClients()
					deriveArgs := []string{permFlag, "--disallow-code-generation-from-strings", "--allow-child-process", "--experimental-vm-modules", "--no-warnings"}
					for _, root := range slices.Concat(outermostRoots(slices.Concat([]string{dir}, readRoots, []string{sigDir})), tsSyncProbePaths(runArgs[0])) {
						if flag := "--allow-fs-read=" + root; root != "" && !slices.Contains(deriveArgs, flag) {
							deriveArgs = append(deriveArgs, flag)
						}
					}
					deriveArgs = append(deriveArgs, "--allow-fs-write="+sigDir, filepath.Join(dir, "derive.mjs"), runArgs[0], runArgs[1], "{}", sigPath)
					var deriveErr bytes.Buffer
					err = commandenv.RunStreaming(limited, "", program, deriveArgs, deriveEnv(env, sigDir), io.Discard, &deriveErr)
					restoreClients()
					if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
						return fmt.Errorf("%s: no catalog within %s", args[1], serverTimeout)
					}
					if exit, ok := errors.AsType[*exec.ExitError](err); ok {
						return &RunnerError{Status: exit.ExitCode(), Stderr: deriveErr.String()}
					}
					if err != nil {
						return err
					}
					if IsFile(sigPath) {
						readRoots = append(readRoots, sigDir)
						runnerFlags = append(runnerFlags, "--signatures="+sigPath)
					}
				}
				if freshClients {
					runnerFlags = append(runnerFlags, "--fresh-clients")
				}
				runnerFlags = append(runnerFlags, "--clients-file="+clientsPath)
				runArgs[3] = "{}"
			}
		}
		err := commandenv.RunStreaming(limited, "", program, slices.Concat(runnerCommand(language, dir, permFlag, readRoots...), runnerFlags, runArgs), runEnv, stdout, &stderr)
		if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("%s: no catalog within %s", args[1], serverTimeout)
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return &RunnerError{Status: exit.ExitCode(), Stderr: stderr.String()}
		}
		return err
	}
	if language == "python" {
		if own := pythonEnvironment(args[0]); own != "" && exec.CommandContext(ctx, own, l.probe...).Run() == nil {
			err := run(own)
			if failed, ok := errors.AsType[*RunnerError](err); !ok || failed.Status != 3 ||
				!strings.HasSuffix(failed.Stderr, "\nmcp\n") && !strings.HasSuffix(failed.Stderr, "\npydantic\n") {
				return err
			}
		}
	}
	program, err := l.localProgram(ctx)
	if err != nil {
		return err
	}
	return run(program)
}

func Check(ctx context.Context, c Consumer, options Options) error {
	o, dir := options.defaults(), c.Dir
	if serverDir := cmp.Or(c.Server.Dir, dir); serverDir != "" {
		if err := checkTypeScriptServerPackage(ctx, serverDir, o); err != nil {
			return err
		}
	}
	var languages []string
	for _, target := range c.Targets {
		language := string(slots[target].language)
		if _, ok := typeLanguages[language]; !ok {
			continue
		}
		if pkg, ok := NodePackages[target]; ok {
			if err := installedRuntime(dir, pkg); err != nil {
				return err
			}
		}
		files, err := readSlot(dir, target)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s has no generated clients; run holon types generate", slotDirectory(dir, target))
		}
		if len(files) == 0 && !standaloneTarget(c, target) {
			return fmt.Errorf("%s has no generated clients; run holon types generate", slotDirectory(dir, target))
		}
		languages = append(languages, language)
	}
	if len(languages) == 0 {
		return fmt.Errorf("%s: Go clients are generated; run go test ./... to check the project", dir)
	}
	hasConfig := findUp(dir, "tsconfig.json") != ""
	slices.Sort(languages)
	for _, language := range slices.Compact(languages) {
		if language == "typescript" && !hasConfig {
			return fmt.Errorf("%s: no tsconfig.json here or in a parent directory; checking a project needs one", dir)
		}
		l, program := typeLanguages[language], ""
		if language == "python" {
			program = pythonEnvironment(dir)
		}
		if program == "" {
			var err error
			if program, err = l.localProgram(ctx); err != nil {
				return err
			}
		}
		var extra []string
		if language == "typescript" {
			extra = HookFiles(dir, language)
		}
		if err := commandenv.RunStreaming(ctx, dir, program, CheckArgs(CheckSpec{Language: language, Extra: extra, HasConfig: hasConfig, DevNull: os.DevNull}), append(commandenv.Environ(o.Env), "PYTHONDONTWRITEBYTECODE=1"), o.Stdout, o.Stderr); err != nil {
			return fmt.Errorf("%s does not type-check against its typed contracts: %w", filepath.Base(dir), err)
		}
	}
	fmt.Fprintf(o.Stdout, "%s: typed contracts check passed.\n", filepath.Base(dir))
	return nil
}

func pythonEnvironment(dir string) string {
	if python := findUp(dir, filepath.Join(".venv", "bin", "python"), filepath.Join("venv", "bin", "python")); python != "" {
		return python
	}
	if active := os.Getenv("VIRTUAL_ENV"); active != "" {
		if python := filepath.Join(active, "bin", "python"); IsFile(python) {
			return python
		}
	}
	return ""
}

var pyClientImport = regexp.MustCompile(`(?m)^\s*(?:from\s+holon\.apps\b|import\s+holon\.apps\b|from\s+holon\s+import\b[^\n#]*\bapps\b)`)

func standaloneTarget(c Consumer, target string) bool {
	if len(c.Sources) > 0 {
		return false
	}
	roots := []string{c.Dir}
	if c.Server.Dir != "" && c.Server.Dir != c.Dir {
		roots = append(roots, c.Server.Dir)
	}
	for _, r := range roots {
		reqs, err := Requires(r)
		if err != nil || len(reqs) > 0 {
			return false
		}
	}
	return !targetImportsClients(c.Dir, target)
}

func isJSIdentByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$'
}

// tsModuleSpecifiers scans JS/TS source outside comments and non-import strings,
// returning module specifiers from import/export ... from "...", side-effect import "...",
// dynamic import("..."), and require("...").
func tsModuleSpecifiers(src []byte) []string {
	var specs []string
	var prevWord, prevBeforeParen string
	afterParen, atStmtStart := false, true
	readString := func(i int) (string, int) {
		quote := src[i]
		var b strings.Builder
		i++
		for i < len(src) && src[i] != quote {
			if src[i] == '\\' && i+1 < len(src) {
				i++
				b.WriteByte(src[i])
			} else if src[i] == '\n' {
				break
			} else {
				b.WriteByte(src[i])
			}
			i++
		}
		if i < len(src) && src[i] == quote {
			i++
		}
		return b.String(), i
	}
	for i := 0; i < len(src); {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' {
			i++
			continue
		}
		if c == '\n' {
			atStmtStart = true
			i++
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			for i += 2; i < len(src) && src[i] != '\n'; i++ {
			}
			continue
		}
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			for i += 2; i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/'); i++ {
			}
			i += 2
			continue
		}
		if c == '`' {
			i++
			for i < len(src) && src[i] != '`' {
				if src[i] == '\\' && i+1 < len(src) {
					i += 2
					continue
				}
				i++
			}
			if i < len(src) {
				i++
			}
			prevWord, prevBeforeParen, afterParen, atStmtStart = "", "", false, false
			continue
		}
		if c == '\'' || c == '"' {
			lit, next := readString(i)
			if prevWord == "from" || (afterParen && (prevBeforeParen == "import" || prevBeforeParen == "require")) || (prevWord == "import" && atStmtStart) {
				specs = append(specs, lit)
			}
			prevWord, prevBeforeParen, afterParen, atStmtStart = "", "", false, false
			i = next
			continue
		}
		if isJSIdentByte(c) {
			start := i
			for i < len(src) && isJSIdentByte(src[i]) {
				i++
			}
			word := string(src[start:i])
			if word != "import" {
				atStmtStart = false
			}
			prevWord, prevBeforeParen, afterParen = word, "", false
			continue
		}
		switch c {
		case '(':
			prevBeforeParen, afterParen, prevWord, atStmtStart = prevWord, true, "", false
		case ';', '{', '}':
			prevWord, prevBeforeParen, afterParen, atStmtStart = "", "", false, true
		default:
			prevWord, prevBeforeParen, afterParen, atStmtStart = "", "", false, false
		}
		i++
	}
	return specs
}

func matchesTSClientSpecifier(spec, alias, generated string) bool {
	if spec == alias || strings.HasPrefix(spec, alias+"/") {
		return true
	}
	clean := path.Clean(spec)
	return clean == generated || strings.HasPrefix(clean, generated+"/") || strings.Contains(clean, "/"+generated+"/") || strings.HasSuffix(clean, "/"+generated)
}

func stripPythonStringsAndComments(src []byte) []byte {
	var out bytes.Buffer
	out.Grow(len(src))
	for i := 0; i < len(src); {
		if src[i] == '#' {
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}
		if (src[i] == '"' || src[i] == '\'') && i+2 < len(src) && src[i+1] == src[i] && src[i+2] == src[i] {
			q := src[i]
			i += 3
			for i < len(src) {
				if src[i] == '\\' && i+1 < len(src) {
					i += 2
					continue
				}
				if src[i] == '\n' {
					out.WriteByte('\n')
				}
				if i+2 < len(src) && src[i] == q && src[i+1] == q && src[i+2] == q {
					i += 3
					break
				}
				i++
			}
			continue
		}
		out.WriteByte(src[i])
		i++
	}
	return out.Bytes()
}

func targetImportsClients(dir, target string) bool {
	var exts []string
	var matches func([]byte) bool
	switch target {
	case TargetTS:
		exts = []string{".ts", ".tsx", ".mts", ".cts", ".js", ".mjs", ".cjs"}
		matches = func(data []byte) bool {
			return slices.ContainsFunc(tsModuleSpecifiers(data), func(spec string) bool {
				return matchesTSClientSpecifier(spec, "#holon-sh", "generated/holon-sh")
			})
		}
	case TargetUI:
		exts = []string{".ts", ".tsx", ".mts", ".cts", ".js", ".mjs", ".cjs"}
		matches = func(data []byte) bool {
			return slices.ContainsFunc(tsModuleSpecifiers(data), func(spec string) bool {
				return matchesTSClientSpecifier(spec, "#holon-ui", "generated/holon-ui")
			})
		}
	case TargetPy:
		exts = []string{".py"}
		matches = func(data []byte) bool {
			return pyClientImport.Match(stripPythonStringsAndComments(data))
		}
	default:
		return true
	}
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return nil
		}
		if d.IsDir() {
			if p != dir && slices.Contains([]string{"node_modules", ".venv", "venv", ".git", "dist", "generated", "__pycache__"}, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !slices.Contains(exts, filepath.Ext(p)) {
			return nil
		}
		if data, err := os.ReadFile(p); err == nil && matches(data) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

type fnMetadata struct {
	effect  string
	output  string
	confirm bool
	hasConf bool
}

func parseFnMetadata(meta mcp.Meta) (fnMetadata, bool) {
	raw, ok := meta["sh.holon/fn"].(map[string]any)
	if !ok {
		return fnMetadata{}, false
	}
	var m fnMetadata
	m.effect, _ = raw["effect"].(string)
	m.output, _ = raw["output"].(string)
	m.confirm, m.hasConf = raw["confirm"].(bool)
	return m, m.effect != "" || m.output != "" || m.hasConf
}

type ListedTools map[string]bool

func (l ListedTools) Decode(page []json.RawMessage) ([]*mcp.Tool, error) {
	decoded, _, err := l.check(page)
	return decoded, err
}

func (l ListedTools) check(page []json.RawMessage) ([]*mcp.Tool, []Finding, error) {
	decoded, refused := make([]*mcp.Tool, 0, len(page)), error(nil)
	textOrVoid := map[string]bool{}
	var summaries []Finding
	for _, raw := range page {
		var tool struct {
			mcp.Tool
			InputSchema  json.RawMessage `json:"inputSchema"`
			OutputSchema json.RawMessage `json:"outputSchema"`
		}
		if refused = json.Unmarshal(raw, &tool); refused != nil {
			break
		}
		decoded = append(decoded, &tool.Tool)
		if l[tool.Name] {
			refused = fmt.Errorf("tool %s is listed twice", tool.Name)
			break
		}
		l[tool.Name] = true
		tool.Tool.InputSchema = tool.InputSchema
		if tool.OutputSchema != nil {
			tool.Tool.OutputSchema = tool.OutputSchema
		}
		if meta, ok := parseFnMetadata(tool.Tool.Meta); ok {
			if meta.output == "text" || meta.output == "void" {
				textOrVoid[tool.Name] = true
			}
			switch {
			case meta.effect == "destructive" && meta.hasConf && meta.confirm:
				summaries = append(summaries, Finding{Rule: "fn-capability", Tool: tool.Name, Message: fmt.Sprintf("%s: destructive [confirmed]", tool.Name)})
			case meta.effect == "destructive":
				summaries = append(summaries, Finding{Rule: "fn-capability", Tool: tool.Name, Message: fmt.Sprintf("%s: destructive [confirm: false]", tool.Name)})
			case meta.effect == "write" && meta.hasConf && meta.confirm:
				summaries = append(summaries, Finding{Rule: "fn-capability", Tool: tool.Name, Message: fmt.Sprintf("%s: write [confirmed]", tool.Name)})
			}
		}
	}
	findings, err := flong.Check(page[:len(decoded)])
	if err := cmp.Or(err, refused); err != nil {
		return nil, nil, err
	}
	if len(textOrVoid) > 0 {
		findings = slices.DeleteFunc(findings, func(f Finding) bool {
			return f.Rule == "output-schema" && textOrVoid[f.Tool]
		})
	}
	findings = append(findings, summaries...)
	return decoded, findings, nil
}

func (s *Served) Check(descriptor *mcpregistry.Descriptor, rules map[string]protocol.AccessRule) ([]Finding, error) {
	listed, findings := ListedTools{}, []Finding{}
	if descriptor != nil && descriptor.Name != "" {
		var info struct{ Name string }
		if json.Unmarshal(s.ServerInfo, &info) == nil && info.Name != "" && info.Name != descriptor.Name {
			findings = append(findings, Finding{Message: fmt.Sprintf("server.json names %s, but the server names itself %s", descriptor.Name, info.Name)})
		}
	}
	if s.Capabilities == nil || s.Capabilities.Tools != nil {
		pages, err := s.pages("tools/list")
		if err != nil {
			return nil, err
		}
		for _, data := range pages {
			var page struct{ Tools []json.RawMessage }
			if err := json.Unmarshal(data, &page); err != nil {
				return nil, fmt.Errorf("tools/list: %w", err)
			}
			_, found, err := listed.check(page.Tools)
			if err != nil {
				return nil, err
			}
			findings = append(findings, found...)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		if !listed[name] {
			return nil, fmt.Errorf("access.tools[%s] names a tool the app does not list", name)
		}
	}
	return findings, nil
}

func Findings(ctx context.Context, server Path, options Options) ([]Finding, error) {
	o := options.defaults()
	origin, entry, err := serverEntry(server.Dir)
	source := &preparedSource{origin: origin, entry: entry}
	if err != nil {
		return nil, err
	}
	if source.language() == "go" && o.Run == nil {
		supported, err := goSupportsExtract(ctx, origin, o.Env)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", origin, err)
		}
		if !supported {
			return nil, nil
		}
	}
	descriptor, err := Descriptor(origin)
	if err != nil {
		return nil, err
	}
	var served *Served
	if source.language() == "go" {
		served, err = runServer(ctx, "", source, o)
	} else {
		err = withTooling(func(dir string) error {
			served, err = runServer(ctx, dir, source, o)
			return err
		})
	}
	if err != nil {
		return nil, err
	}
	findings, err := served.Check(descriptor, nil)
	if err != nil {
		return nil, err
	}
	if descriptor != nil && descriptor.Binding {
		contract, err := listCatalog(&mcp.ServerCapabilities{Tools: cmp.Or(served.Capabilities, &mcp.ServerCapabilities{}).Tools}, served.pages)
		if err == nil {
			err = ValidateBinding(contract)
		}
		if err != nil {
			return nil, err
		}
	}
	if source.language() == "typescript" {
		if err := served.CheckNodePackages(origin); err != nil {
			return nil, err
		}
	}
	return findings, nil
}

func (s *Served) CheckNodePackages(label string) error {
	if len(s.Vendored) > 0 {
		return fmt.Errorf("%s: %s is not installed; add it to package.json and install dependencies", label, strings.Join(s.Vendored, ", "))
	}
	if len(s.Undeclared) > 0 {
		return fmt.Errorf("%s: undeclared dependency %s", label, strings.Join(s.Undeclared, ", "))
	}
	return nil
}

func checkTypeScriptServerPackage(ctx context.Context, serverDir string, o Options) error {
	origin, entry, err := serverEntry(serverDir)
	if err != nil || entryLanguages[filepath.Ext(entry)] != "typescript" {
		return nil
	}
	var stdout bytes.Buffer
	if err := withTooling(func(dir string) error {
		return runLocal(ctx, dir, "typescript", []string{origin, entry, "--imports"}, &stdout, o.Env)
	}); err != nil {
		return err
	}
	var served Served
	if err := json.Unmarshal(stdout.Bytes(), &served); err != nil {
		return err
	}
	return served.CheckNodePackages(origin)
}

func ResolveDocument(ctx context.Context, source Source, options Options) (*Document, error) {
	o := options.defaults()
	switch server := source.Server.(type) {
	case Path:
		prepared, err := prepareSource(ctx, server, o.Env, true)
		if err != nil {
			return nil, err
		}
		if err := extractSources(ctx, []*preparedSource{prepared}, o, false); err != nil {
			return nil, err
		}
		if prepared.language() == "go" && prepared.metadata.Schema == nil {
			return nil, fmt.Errorf("%s: Go server contracts require HOLON_EXTRACT=1 support in %s or a committed %s", server, GoRuntimeModule, ContractFile)
		}
		return NewDocument(prepared.metadata)
	case Registry:
		return resolveRegistry(ctx, server, o)
	case Endpoint:
		return liveContract(ctx, string(server), nil, endpointClient(source.Alias, server, o))
	case OpenAPI:
		return compileOpenAPI(ctx, server)
	case Installed:
		if o.AppContract == nil {
			return nil, fmt.Errorf("dependency %s %w", server, ErrNoServer)
		}
		return o.AppContract(ctx, string(server))
	}
	return source.Server.(*Document), nil
}

func Connect(ctx context.Context, source Source, options Options) (*mcp.ClientSession, error) {
	o := options.defaults()
	location, client := "", o.HTTPClient
	switch server := source.Server.(type) {
	case Endpoint:
		location, client = string(server), endpointClient(source.Alias, server, o)
	case Registry:
		d, err := mcpregistry.Fetch(ctx, o.HTTPClient, protocol.RegistryRef(server))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", server, err)
		}
		if location = d.StreamableRemote(); location == "" {
			return nil, fmt.Errorf("%s publishes no streamable-http remote to connect to", server)
		}
		fmt.Fprintf(o.Stderr, "%s: connecting to its remote %s\n", server, location)
	}
	session := *client
	session.Timeout = 0
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	return dial(ctx, location, &session)
}

func dial(ctx context.Context, location string, client *http.Client) (*mcp.ClientSession, error) {
	if err := mcpregistry.ValidateEndpoint(location); err != nil {
		return nil, err
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "holon", Version: "0.0.1"}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{Extensions: clientExtensions}})
	if err := mcp.AddSendingCustomMethod[*listEventsParams, *listEventsResult](c, "events/list"); err != nil {
		return nil, err
	}
	session, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: location, HTTPClient: client, DisableStandaloneSSE: true}, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", location, err)
	}
	return session, nil
}

func compileOpenAPI(ctx context.Context, p OpenAPI) (*Document, error) {
	data, err := os.ReadFile(string(p))
	if err != nil {
		return nil, err
	}
	if isContractJSON(string(p), data) {
		return parseContractFile(string(p), data)
	}
	compiled, err := om.Compile(ctx, om.OpenAPI{Data: data})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	server, options, err := compiled.Document.Implementation()
	if err != nil {
		return nil, err
	}
	contract, err := listCatalog(options.Capabilities, func(string) ([]json.RawMessage, error) {
		return paged(func(cursor string) (any, error) { return compiled.Document.Tools(cursor) })
	})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return NewDocument(&Metadata{Identity: Identity{Name: server.Name, Version: cmp.Or(server.Version, unversioned)}, Schema: contract})
}

func endpointClient(alias string, location Endpoint, o Options) *http.Client {
	endpoint, _ := url.Parse(string(location))
	transport := &endpointTransport{RoundTripper: cmp.Or(o.HTTPClient.Transport, http.DefaultTransport), origin: endpoint.Scheme + "://" + endpoint.Host, resource: string(location), signIn: o.SignIn}
	if alias != "" {
		transport.variable = strings.TrimSuffix(protocol.DependencyEnvName(alias), "_URL") + "_TOKEN"
		transport.token = cmp.Or(commandenv.Value(o.Env, transport.variable), os.Getenv(transport.variable))
	}
	client := *o.HTTPClient
	client.Transport = transport
	return &client
}

type endpointTransport struct {
	http.RoundTripper
	origin, resource, variable string
	signIn                     SignIn
	mu                         sync.Mutex
	token                      string
	refusal                    error
}

func (t *endpointTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	t.mu.Lock()
	token, refusal := t.token, t.refusal
	t.mu.Unlock()
	if refusal != nil {
		return nil, refusal
	}
	refuse := func(err error) error { t.mu.Lock(); defer t.mu.Unlock(); t.refusal = err; return err }
	send := func(req *http.Request, tok string) (*http.Response, bool, error) {
		resp, err := t.RoundTripper.RoundTrip(clientutil.Bearer(req, t.origin, tok))
		denied := err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden)
		if denied {
			_ = resp.Body.Close()
		}
		return resp, denied, err
	}
	response, denied, err := send(request, token)
	if !denied {
		return response, err
	}
	from := t.variable
	if token == "" && t.signIn != nil {
		if token, err = t.signIn(request.Context(), t.resource); err != nil {
			return nil, refuse(err)
		}
		if token != "" {
			from = "signing in"
			t.mu.Lock()
			t.token = token
			t.mu.Unlock()
			retry := request.Clone(request.Context())
			if request.GetBody != nil {
				if retry.Body, err = request.GetBody(); err != nil {
					return nil, err
				}
			}
			if response, denied, err = send(retry, token); !denied {
				return response, err
			}
		}
	}
	hint := "if it needs a token, write ALIAS=URL and set ALIAS_MCP_TOKEN"
	switch {
	case token != "":
		hint = "the token came from " + from
	case t.variable != "":
		hint = "if it needs a token, set " + t.variable
	}
	return nil, refuse(fmt.Errorf("server refused the request with HTTP %d; %s", response.StatusCode, hint))
}

func resolveRegistry(ctx context.Context, ref Registry, o Options) (doc *Document, err error) {
	label := ref.String()
	defer func() {
		if err != nil {
			err = fmt.Errorf("%s: %w", label, err)
		}
	}()
	d, err := mcpregistry.Fetch(ctx, o.HTTPClient, protocol.RegistryRef(ref))
	if err != nil {
		return nil, err
	}
	identity := Identity{Name: d.Name, Version: d.Version}
	if i := slices.IndexFunc(d.Packages, func(p mcpregistry.Package) bool { return p.RegistryType == "oci" }); i >= 0 {
		id := d.Packages[i].Identifier
		repo, err := ImageRepository(id, o.Env, o.HTTPClient)
		var metadata *Document
		if err == nil {
			desc, rErr := repo.Resolve(ctx, id)
			if rErr != nil {
				err = fmt.Errorf("resolve dependency contract for %s: %w", id, rErr)
			} else {
				metadata, err = ReadDocument(ctx, repo, desc)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("package %s: %w", id, err)
		}
		if metadata != nil {
			if metadata.Identity != identity {
				return nil, fmt.Errorf("its contract document belongs to %s", metadata.Identity)
			}
			return metadata, nil
		}
	}
	if location := d.StreamableRemote(); location != "" {
		return liveContract(ctx, location, &identity, o.HTTPClient)
	}
	return nil, errors.New("publishes neither an OCI package with a contract nor a streamable-http remote")
}

func ImageRepository(image string, env []string, client *http.Client) (*remote.Repository, error) {
	named, err := ociimage.Parse(image)
	if err != nil {
		return nil, err
	}
	repo, err := remote.NewRepository(named.Name())
	if err != nil {
		return nil, err
	}
	cred, err := DockerCredential(env)
	if err != nil {
		return nil, err
	}
	repo.Client = &auth.Client{Client: client, Cache: auth.NewCache(), Credential: cred}
	return repo, nil
}

func DockerCredential(env []string) (auth.CredentialFunc, error) {
	env = commandenv.Environ(env)
	configDir := commandenv.Value(env, "DOCKER_CONFIG")
	if configDir == "" {
		home := commandenv.Value(env, "HOME")
		if home == "" {
			var err error
			if home, err = os.UserHomeDir(); err != nil {
				return nil, err
			}
		}
		configDir = filepath.Join(home, ".docker")
	}
	store, err := credentials.NewStore(filepath.Join(configDir, "config.json"), credentials.StoreOptions{})
	if err != nil {
		return nil, fmt.Errorf("read source registry credentials: %w", err)
	}
	return credentials.Credential(store), nil
}

func ReadDocument(ctx context.Context, repository *remote.Repository, descriptor ocispec.Descriptor) (*Document, error) {
	if !ociimage.IsIndexType(descriptor.MediaType) {
		return nil, nil
	}
	var index ocispec.Index
	if err := ociimage.FetchJSON(ctx, repository, descriptor, &index); err != nil {
		return nil, err
	}
	if ref := index.Annotations[ociimage.DigestAnnotation]; ref != "" {
		return FetchDocument(ctx, repository.Blobs(), ref)
	}
	return nil, nil
}

func liveContract(ctx context.Context, location string, identity *Identity, client *http.Client) (*Document, error) {
	own, cancel := context.WithCancel(ctx)
	defer cancel()
	session, err := dial(own, location, client)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	init := session.InitializeResult()
	contract, err := listCatalog(init.Capabilities, func(method string) ([]json.RawMessage, error) {
		return paged(func(cursor string) (any, error) {
			switch method {
			case "tools/list":
				return session.ListTools(own, &mcp.ListToolsParams{Cursor: cursor})
			case "resources/list":
				return session.ListResources(own, &mcp.ListResourcesParams{Cursor: cursor})
			}
			return mcp.CallCustomMethod[*listEventsParams, *listEventsResult](own, session, method, &listEventsParams{Cursor: cursor})
		})
	})
	if err != nil {
		return nil, err
	}
	id := Identity{}
	if identity != nil {
		id = *identity
	} else if info := cmp.Or(init.ServerInfo, &mcp.Implementation{}); info.Name != "" {
		id = Identity{Name: info.Name, Version: cmp.Or(info.Version, unversioned)}
	} else {
		return nil, fmt.Errorf("%s: the server does not report its name; give the client an alias", location)
	}
	doc, err := NewDocument(&Metadata{Identity: id, Schema: contract})
	if err != nil && identity == nil {
		return nil, fmt.Errorf("%s: %w; give the client an alias", location, err)
	}
	return doc, err
}

type preparedConsumer struct {
	Consumer
	server   *preparedSource
	packages map[string]map[string][]byte
	document *Document
}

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

func (p *Prepared) Documents() map[string]*Document { return maps.Clone(p.documents) }

func (p *Prepared) Metadata() map[string]*Metadata {
	result := map[string]*Metadata{}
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

func (p *Prepared) CheckEntry(consumer string) (entry, language string, ok bool) {
	c := p.consumer(consumer)
	if c == nil || c.server == nil || c.server.metadata.Schema == nil {
		return "", "", false
	}
	entry, _ = filepath.Rel(c.Dir, filepath.Join(c.server.origin, c.server.entry))
	return filepath.ToSlash(entry), c.server.language(), true
}

func prepareSource(ctx context.Context, p Path, env []string, snapshot bool) (*preparedSource, error) {
	origin, entry, err := serverEntry(p.Dir)
	if err != nil {
		info, statErr := os.Stat(p.Dir)
		if statErr != nil || !info.IsDir() || !IsFile(filepath.Join(p.Dir, ContractFile)) {
			return nil, err
		}
		if found, entryErr := SourceEntry(p.Dir); entryErr != nil || found != "" {
			return nil, err
		}
		origin = p.Dir
	}
	s := &preparedSource{origin: origin, entry: entry, metadata: &Metadata{}}
	descriptor, err := Descriptor(origin)
	switch {
	case err != nil:
		return nil, err
	case descriptor != nil:
		s.metadata.Identity, s.server = Identity{Name: descriptor.Name, Version: descriptor.Version}, descriptor
	case s.language() == "go" && p.Served == nil:
		supported, extractErr := goSupportsExtract(ctx, origin, env)
		if extractErr != nil && !IsFile(filepath.Join(origin, ContractFile)) {
			return nil, fmt.Errorf("%s: %w", origin, extractErr)
		}
		if extractErr == nil && !supported {
			return nil, fmt.Errorf("%s: a Go server source needs a server.json beside its entry", origin)
		}
	}
	switch {
	case entry == "":
		doc, docErr := readCommittedContract(origin, s.metadata.Identity)
		if docErr != nil {
			return nil, docErr
		}
		s.metadata = doc.Metadata
	case p.Served != nil:
		err = s.extract(p.Served)
	}
	if err == nil && snapshot {
		_, err = SnapshotSource(origin, origin, "")
	}
	return s, err
}

func Prepare(ctx context.Context, consumers []Consumer, options Options) (*Prepared, error) {
	return prepare(ctx, consumers, options, false)
}

type fetch struct {
	document *Document
	err      error
}

// preparer holds what preparation shares between consumers: each path source extracted once, each
// registry and endpoint source fetched once, and the consumers whose documents are being made.
type preparer struct {
	*Prepared
	paths      map[string]*preparedSource
	fetched    map[string]*fetch
	visiting   map[*preparedConsumer]bool
	toolingDir string
	options    Options
}

func prepare(ctx context.Context, consumers []Consumer, options Options, snapshot bool) (*Prepared, error) {
	o := options.defaults()
	p := &preparer{
		Prepared: &Prepared{consumers: make([]*preparedConsumer, 0, len(consumers)), documents: map[string]*Document{}},
		paths:    map[string]*preparedSource{}, fetched: map[string]*fetch{}, visiting: map[*preparedConsumer]bool{},
		options:  o,
	}
	ctx, cancel := context.WithCancel(ctx)
	var group sync.WaitGroup
	defer group.Wait()
	defer cancel()
	var paths []*preparedSource
	consumerServers := map[*preparedSource]bool{}
	needsTooling := false
	for _, c := range consumers {
		for _, source := range append([]Source{{Server: c.Server}}, c.Sources...) {
			switch server := source.Server.(type) {
			case Path:
				if _, done := p.paths[server.Dir]; server.Dir == "" || done {
					continue
				}
				s, err := prepareSource(ctx, server, o.Env, snapshot)
				if err != nil {
					return nil, err
				}
				if s.metadata.Schema == nil && s.language() != "go" {
					needsTooling = true
				}
				p.paths[server.Dir], paths = s, append(paths, s)
			case Registry, Endpoint, Installed:
				if _, started := p.fetched[source.key()]; !started {
					result := &fetch{}
					p.fetched[source.key()] = result
					group.Go(func() { result.document, result.err = ResolveDocument(ctx, source, o) })
				}
			}
		}
		ownServer := p.paths[c.Server.Dir]
		if ownServer != nil {
			if ownServer.language() == "go" {
				ownServer.clientRoot = c.Dir
			}
			consumerServers[ownServer] = true
		}
		p.consumers = append(p.consumers, &preparedConsumer{Consumer: c, server: ownServer, packages: map[string]map[string][]byte{}})
	}
	var externalPaths []*preparedSource
	for _, s := range paths {
		if !consumerServers[s] {
			externalPaths = append(externalPaths, s)
		}
	}
	run := func(dir string) error {
		p.toolingDir = dir
		if err := extractSourcesWithTooling(ctx, dir, externalPaths, o, true); err != nil {
			return err
		}
		group.Wait()
		for _, c := range p.consumers {
			if err := p.prepareConsumer(ctx, c); err != nil {
				return err
			}
		}
		return nil
	}
	if needsTooling {
		if err := withTooling(run); err != nil {
			return nil, err
		}
	} else if err := run(""); err != nil {
		return nil, err
	}
	return p.Prepared, nil
}

func (p *preparer) resolve(ctx context.Context, source Source) (*Document, error) {
	switch server := source.Server.(type) {
	case Path:
		dep := p.paths[server.Dir]
		if i := slices.IndexFunc(p.consumers, func(c *preparedConsumer) bool { return c.server != nil && c.server.origin == dep.origin }); i >= 0 {
			err := p.prepareConsumer(ctx, p.consumers[i])
			return p.consumers[i].document, err
		}
		return NewDocument(dep.metadata)
	case Registry, Endpoint, Installed:
		fetched := p.fetched[source.key()]
		if fetched.err != nil {
			return nil, fmt.Errorf("%s: %w", source.Server, fetched.err)
		}
		return fetched.document, nil
	}
	return ResolveDocument(ctx, source, Options{})
}

func (p *preparer) dependencyClients(c *preparedConsumer, ownIdentity Identity, requires map[string]string) (mapped map[string]string, err error) {
	language := c.server.language()
	var target string
	var raw map[string][]byte
	switch language {
	case "typescript":
		target = TargetTS
		contracts := make(map[string]*Contract, len(requires)+1)
		for alias, ref := range requires {
			contracts[alias] = p.documents[ref].Schema
		}
		ownAlias := cmp.Or(c.Alias, c.Name)
		if !appName.MatchString(ownAlias) || requires[ownAlias] != "" {
			ownAlias = ""
		}
		if ownAlias != "" {
			contracts[ownAlias] = &Contract{}
		}
		raw, err = typeScriptSlot(TargetTS, ownIdentity, c.Name, ownAlias, contracts)
	case "python":
		target = TargetPy
		contracts := make(map[string]*Contract, len(requires)+1)
		for alias, ref := range requires {
			contracts[alias] = p.documents[ref].Schema
		}
		ownAlias := cmp.Or(c.Alias, c.Name)
		if !appName.MatchString(ownAlias) || requires[ownAlias] != "" {
			ownAlias = ""
		}
		if ownAlias != "" {
			contracts[ownAlias] = &Contract{}
		}
		raw, err = pythonSlot(ownIdentity, ownAlias, true, contracts)
	case "go":
		target = TargetGo
		raw, err = c.clients(TargetGo, &Metadata{Identity: ownIdentity, Requires: requires}, p.documents)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mapped = make(map[string]string, len(raw))
	for rel, content := range raw {
		mapped[path.Join(slots[target].directory, rel)] = string(content)
	}
	return mapped, nil
}

func (p *preparer) prepareConsumer(ctx context.Context, c *preparedConsumer) error {
	if c.document != nil {
		return nil
	}
	if p.visiting[c] {
		return fmt.Errorf("contract dependency cycle at %s", c.Name)
	}
	p.visiting[c] = true
	if c.server != nil && !lexicallyInside(c.server.origin, c.Dir) {
		return fmt.Errorf("%s: own server %s is outside %s", c.Name, c.server.origin, c.Dir)
	}
	own := &Metadata{Requires: map[string]string{}}
	aliases := map[string]Server{}
	for _, source := range c.Sources {
		meta, err := p.resolve(ctx, source)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		if meta.Schema == nil {
			return fmt.Errorf("%s: %s has no contract", c.Name, source.Server)
		}
		alias := cmp.Or(source.Alias, ServerKey(meta.Identity.Name))
		if !appName.MatchString(alias) {
			return fmt.Errorf("%s: cannot derive a client name from %q; write ALIAS=%s", c.Name, meta.Identity.Name, source.Server)
		}
		if prior, taken := aliases[alias]; taken {
			return fmt.Errorf("%s: %s and %s both become apps.%s; write ALIAS= for one of them", c.Name, prior, source.Server, alias)
		}
		aliases[alias], own.Requires[alias], p.documents[meta.Digest] = source.Server, meta.Digest, meta
	}
	if c.server != nil && c.server.metadata.Schema == nil {
		if len(own.Requires) > 0 {
			depIdentity := cmp.Or(c.server.metadata.Identity, Identity{Name: c.Name, Version: unversioned})
			mapped, err := p.dependencyClients(c, depIdentity, own.Requires)
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			}
			if len(mapped) > 0 {
				c.server.clientRoot = c.Dir
				c.server.clients, c.server.freshClients = mapped, true
			}
		}
		if err := extractSourcesWithTooling(ctx, p.toolingDir, []*preparedSource{c.server}, p.options, true); err != nil {
			return err
		}
	}
	identity := Identity{Name: c.Name, Version: unversioned}
	var schema *Contract
	if c.server != nil {
		identity, schema = c.server.metadata.Identity, c.server.metadata.Schema
	} else if d, err := Descriptor(c.Dir); err != nil {
		return err
	} else if d != nil {
		identity = Identity{Name: d.Name, Version: d.Version}
	} else if m, err := manifestIdentity(c.Dir, c.Targets); err != nil {
		return err
	} else if m.Name != "" {
		identity = m
	}
	own.Identity, own.Schema = identity, schema
	document, err := NewDocument(own)
	if err != nil {
		return err
	}
	for _, target := range c.Targets {
		if c.packages[target], err = c.clients(target, own, p.documents); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	p.documents[document.Digest], c.document = document, document
	return nil
}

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
				if err == nil && node {
					err = installedRuntime(c.Dir, pkg)
				}
				if err != nil {
					return fmt.Errorf("%s: %w", c.Name, err)
				}
			}
		}
	}
	prepared, err := prepare(ctx, consumers, options, true)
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

func AcquireLocks(consumers []Consumer) (func(), error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(cache, "holon", "type-locks")
	if err = os.MkdirAll(dir, 0o700); err != nil {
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
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		lock := flock.New(filepath.Join(dir, digest.FromString(p).Encoded()+".lock"))
		ok, err := lock.TryLock()
		if err == nil && !ok {
			err = fmt.Errorf("%s is already managed by another holon command; stop it before changing dependency bindings", p)
		}
		if err != nil {
			release()
			return nil, err
		}
		locks = append(locks, lock)
	}
	return release, nil
}
