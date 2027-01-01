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
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gofrs/flock"
	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/internal/flong"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/ociimage"
	"github.com/holon-sh/cli/pkg/tooling"
	"github.com/holon-sh/cli/tooling/python"
	"github.com/holon-sh/om"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/mod/modfile"
	"golang.org/x/sync/errgroup"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/retry"
)

const (
	ContractFile = "holon-contract.json"
	unversioned  = "0.0.0"
	readingHint  = "holon starts the app to read what it declares, without its environment and secrets. Connect to other services when a function runs, not before. If the project only calls apps, give its entry another name than app or server."
)

var (
	//go:embed tsc.cjs
	tscScript string
	//go:embed functions.cjs
	functionsScript string
)

type (
	Finding     = flong.Finding
	SignIn      func(ctx context.Context, resource string) (string, error)
	AppContract func(ctx context.Context, app string) (*Document, error)
	Elicit      func(context.Context, *mcp.ElicitRequest) (*mcp.ElicitResult, error)
	// Workspace returns the other apps in the project of the app in dir, and the lookup of the apps on its installation, which
	// lasts until done is called.
	Workspace func(dir string) (siblings map[string]Path, installed AppContract, done func())
)

// ErrServesNothing says that a server entry starts and serves no MCP. Its project only calls apps.
var ErrServesNothing = errors.New("serves no MCP")

type Options struct {
	HTTPClient     *http.Client
	Stdout, Stderr io.Writer
	SignIn         SignIn
	AppContract    AppContract
	Workspace      Workspace
	Sources        []Source // of the clients that [Read] builds a Go server with, over those that Workspace has
	Elicit         Elicit
	WriteDir       bool
	Run            Run      // starts the apps, in place of this machine
	building       []string // the Go servers that wait for the clients of this one
}

// Run reads the app at source as [Read] does. If it is a Go app, clients are the contracts of the apps whose clients it imports.
type Run func(ctx context.Context, source string, clients []Source, methods []string) (*Served, error)

func (o Options) defaults() Options {
	o.HTTPClient = cmp.Or(o.HTTPClient, &http.Client{Timeout: 30 * time.Second})
	o.Stdout, o.Stderr = cmp.Or(o.Stdout, io.Discard), cmp.Or(o.Stderr, io.Discard)
	if o.Workspace == nil {
		o.Workspace = func(string) (map[string]Path, AppContract, func()) { return nil, o.AppContract, func() {} }
	}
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

type runnerError struct {
	Status int
	Stderr string
}

func (e *runnerError) Error() string {
	return fmt.Sprintf("contract runner exited with status %d: %s", e.Status, strings.TrimSpace(e.Stderr))
}

type typeLanguage struct {
	runner          string
	programs, probe []string
}

var (
	serverTimeout = 30 * time.Second
	typeLanguages = map[string]typeLanguage{
		"typescript": {"runner.mjs", []string{"node"}, []string{"-e", "if (Number(process.versions.node.split('.')[0]) < 22) process.exit(1); process.stdout.write(['--permission', '--experimental-permission'].find(flag => process.allowedNodeEnvironmentFlags.has(flag)) ?? '')"}},
		"python":     {"extract.py", []string{"python3", "python3.15", "python3.14", "python3.13", "python3.12", "python3.11"}, []string{"-I", "-c", "import sys; sys.exit(sys.version_info < (3, 11))"}},
	}
)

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

func sandboxReadRoots(origin string) []string {
	scope := projectScope(origin)
	roots, visited := []string{scope}, map[string]bool{}
	addChain := func(p string) {
		for range 16 {
			roots = append(roots, p, evalPath(p))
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
				roots = append(roots, d)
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
					if strings.HasPrefix(entry.Name(), "@") && entry.IsDir() {
						scoped, _ := os.ReadDir(p)
						for _, sub := range scoped {
							checkPkg(filepath.Join(p, sub.Name()), sub.Type())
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
	walkNodeModules(origin, scope)
	return roots
}

type CheckSpec struct {
	Language         string
	Entry            string
	Extra            []string
	HasConfig        bool
	PythonExecutable string
	PythonVersion    string
}

func HookFiles(dir, language string) []string {
	hooks, err := hookartifact.Discover(os.DirFS(dir))
	if err != nil {
		return nil
	}
	var files []string
	runtime := map[string]string{"python": "python", "typescript": "node"}[language]
	for _, h := range hooks {
		if h.Runtime == runtime {
			files = append(files, h.Path)
		}
	}
	return files
}

// checkArgs returns the arguments of the type checker, which may write to the directory cache.
func checkArgs(spec CheckSpec, cache string) []string {
	if spec.Language == "go" {
		return []string{"vet", "-trimpath", "./..."}
	}
	if spec.Language == "python" {
		args := []string{"-P", "-m", "mypy"}
		if spec.PythonVersion != "" {
			args = append(args, "--python-version", spec.PythonVersion)
		}
		if spec.PythonExecutable != "" {
			args = append(args, "--python-executable", spec.PythonExecutable)
		}
		args = append(args, "--no-incremental", "--export-ref-info", "--no-sqlite-cache", "--cache-dir", cache, "--check-untyped-defs", "--strict-equality", "--explicit-package-bases", "--exclude", `/(\.venv|venv|node_modules)/`, cmp.Or(spec.Entry, "."))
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

// RunCheck checks the app in dir with program, which runs the type checker of its language: first its types, and then that
// no function calls what does more than it declares.
func RunCheck(ctx context.Context, dir, program string, spec CheckSpec, env []string, stdout, stderr io.Writer) error {
	cache, err := os.MkdirTemp("", "holon-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cache)
	if err := commandenv.RunStreaming(ctx, dir, program, checkArgs(spec, cache), env, stdout, stderr); err != nil {
		return err
	}
	if spec.Language == "go" {
		module, err := loadGoModule(ctx, dir, program, env, stderr)
		if err != nil {
			return err
		}
		return errors.Join(module.checkArguments(stdout), checkEffects(module.functions(), stdout))
	}
	reader := []string{"-e", functionsScript}
	if spec.Language == "python" {
		// The type checker may run on an older Python, which can't parse the app.
		program, reader = cmp.Or(spec.PythonExecutable, program), []string{"-P", "-c", python.Functions, cache}
	}
	var printed bytes.Buffer
	if err := commandenv.RunStreaming(ctx, dir, program, reader, env, &printed, stderr); err != nil {
		return err
	}
	var functions []*function
	if err := json.Unmarshal(printed.Bytes(), &functions); err != nil {
		return err
	}
	return checkEffects(functions, stdout)
}

type interpreter struct{ program, permFlag string }

func (l typeLanguage) localProgram(ctx context.Context) (interpreter, error) {
	for _, program := range l.programs {
		cmd := exec.CommandContext(ctx, program, l.probe...)
		if program == "node" {
			cmd.Env = []string{"TZ=UTC"}
		}
		if out, err := cmd.Output(); err == nil {
			return interpreter{program, string(out)}, nil
		}
	}
	return interpreter{}, cmp.Or(ctx.Err(), fmt.Errorf("install a supported interpreter (%s)", strings.Join(l.programs, ", ")))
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

func unpackedTooling() (dir func() (string, error), remove func()) {
	var root string
	return sync.OnceValues(func() (_ string, err error) {
		if root, err = os.MkdirTemp("", "holon-types-"); err == nil {
			err = tooling.Unpack(root)
		}
		return root, err
	}), func() { _ = os.RemoveAll(root) }
}

type preparedSource struct {
	source, origin, entry string
	metadata              *Metadata
	server                *mcpregistry.Descriptor
	signatures            json.RawMessage
	read                  func() error // reads its functions, once
}

func (s *preparedSource) file() string     { return filepath.Join(s.origin, s.entry) }
func (s *preparedSource) target() string   { return entryTargets[filepath.Ext(s.entry)] }
func (s *preparedSource) language() string { return string(slots[s.target()].language) }

func (s *preparedSource) extract(result *Served) error {
	contract, err := listCatalog(result.Capabilities, result.pages)
	if err == nil {
		s.server, err = result.Descriptor(s.origin)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", s.origin, err)
	}
	s.metadata.Identity, s.metadata.Schema = Identity{Name: s.server.Name, Version: s.server.Version}, contract
	s.signatures = result.Signatures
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

func readCommittedContract(dir string) (*Document, error) {
	p := filepath.Join(dir, ContractFile)
	data, err := readOptional(p)
	if err != nil || data == nil {
		return nil, err
	}
	return parseContractFile(p, data)
}

func isContractJSON(p string, data []byte) bool {
	if !strings.EqualFold(filepath.Ext(p), ".json") {
		return false
	}
	var top map[string]json.RawMessage
	_ = json.Unmarshal(data, &top)
	return top["openapi"] == nil && top["swagger"] == nil && (top["identity"] != nil || filepath.Base(p) == ContractFile)
}

func extractSource(ctx context.Context, toolingDir func() (string, error), s *preparedSource, o Options, drift bool) error {
	if s.metadata.Schema != nil {
		return nil
	}
	committed, invalid := readCommittedContract(s.origin)
	if drift && invalid != nil {
		return invalid
	}
	served, err := runServer(ctx, toolingDir, s, o, runtimecontract.CatalogMethods...)
	if missing, ok := errors.AsType[*missingPackage](err); ok {
		if invalid != nil {
			return invalid
		}
		if committed == nil {
			return fmt.Errorf("%s: %s, or commit its contract (holon types generate --contract %s -o %s)\n%s", s.origin, missing, s.origin, filepath.Join(s.origin, ContractFile), missing.diagnostic)
		}
		s.metadata.Identity, s.metadata.Schema = committed.Identity, committed.Schema
		return nil
	}
	if err == nil {
		if o.WriteDir {
			err = served.CheckNodePackages(s.origin)
		}
		if err == nil {
			err = s.extract(served)
		}
	}
	if err == nil && drift && committed != nil && (committed.Identity != s.metadata.Identity || len(Changes(committed.Metadata, s.metadata))+len(Changes(s.metadata, committed.Metadata)) != 0) {
		contract := filepath.Join(s.origin, ContractFile)
		err = fmt.Errorf("%s is stale: the server answers a different contract; regenerate it with holon types generate --contract %s -o %s", contract, s.origin, contract)
	}
	return err
}

// unread returns the clients that s imports until its own are generated, by their path. They have no functions or values.
func (s *preparedSource) unread() map[string]string {
	bindings := map[string][]string{}
	if s.server != nil {
		for _, alias := range s.server.Bindings {
			bindings[alias] = nil
		}
	}
	files := map[string][]byte{pythonModule: []byte(pythonEmpty)}
	if s.target() == TargetTS {
		files, _ = typeScriptSlot(TargetTS, Identity{"holon-contract", unversioned}, "", "", nil, bindings)
	} else {
		slotFiles{target: TargetPy, files: files}.pythonBindings(bindings)
	}
	clients := map[string]string{}
	for name, text := range files {
		if file := path.Base(name); file == pythonModule || file == typeScriptModule {
			clients[path.Join(slots[s.target()].directory, name)] = string(text)
		}
	}
	return clients
}

// runServer starts s and lists what methods do. Without methods it reads only what s declares: unless it is a Go server, s
// then runs with stand-ins for its clients, because which ones it needs is part of what it declares.
func runServer(ctx context.Context, toolingDir func() (string, error), s *preparedSource, o Options, methods ...string) (*Served, error) {
	switch {
	case o.Run != nil:
		var c Consumer
		if s.language() == "go" {
			var err error
			if c, err = goConsumer(ctx, s, o); err != nil {
				return nil, err
			}
		}
		return o.Run(ctx, s.source, c.Sources, methods)
	case s.language() == "go":
		return runGo(ctx, s, o, methods)
	case len(methods) > 0 && s.server == nil:
		declared, err := runServer(ctx, toolingDir, s, o)
		if err != nil {
			return nil, err
		}
		if s.server, err = declared.Descriptor(s.origin); err != nil {
			return nil, fmt.Errorf("%s: %w", s.origin, err)
		}
	}
	dir, err := toolingDir()
	if err != nil {
		return nil, err
	}
	language := s.language()
	args := append([]string{s.origin, s.entry, encoded(clientCapabilities.Extensions), encoded(s.unread())}, methods...)
	var stdout bytes.Buffer
	err = runLocal(ctx, dir, language, args, &stdout, language == "typescript" && len(methods) > 0 && installedRuntime(s.origin, NodePackages[TargetTS]) == nil)
	failed, _ := errors.AsType[*runnerError](err)
	switch cmp.Or(failed, &runnerError{}).Status {
	case 3:
		lines := strings.Split(strings.TrimRight(failed.Stderr, "\n"), "\n")
		return nil, &missingPackage{language: language, name: lines[len(lines)-1], diagnostic: strings.Join(lines[:len(lines)-1], "\n")}
	case 4:
		return nil, fmt.Errorf("%s %w (%s)", s.origin, ErrServesNothing, strings.TrimSpace(failed.Stderr))
	case 2:
		return nil, fmt.Errorf("%s: %s\n%s", s.origin, strings.TrimSpace(failed.Stderr), readingHint)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", s.origin, err)
	}
	result := &Served{}
	if err := json.Unmarshal(stdout.Bytes(), result); err != nil {
		return nil, fmt.Errorf("%s: the contract runner printed no answers: %w", s.origin, err)
	}
	return result, nil
}

// hermetic runs local builds without the workspace and the flags of the user, which a remote build does not have. GOFLAGS has
// a value because an empty one leaves those that go env -w saved.
var hermetic = []string{"PYTHONDONTWRITEBYTECODE=1", "GOWORK=off", "GOFLAGS=-buildvcs=false", "PWD="}

func runGo(ctx context.Context, s *preparedSource, o Options, methods []string) (*Served, error) {
	program, err := exec.LookPath("go")
	if err != nil {
		return nil, &missingPackage{language: "go", name: "go", diagnostic: err.Error()}
	}
	dir, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "holon-types-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	server, main := filepath.Join(dir, "server"), filepath.Dir(s.file())
	var stderr bytes.Buffer
	build := func(overlay string) error {
		if err := checkGoMod(ctx, program, s.origin, s.entry, overlay); err != nil {
			return err
		}
		stderr.Reset()
		if err := commandenv.RunStreaming(ctx, main, program, []string{"build", "-buildmode=exe", "-overlay=" + overlay, "-o", server, "."}, append(os.Environ(), hermetic...), io.Discard, &stderr); err != nil {
			return fmt.Errorf("%s: %w\n%s", s.origin, err, &stderr)
		}
		return nil
	}
	if err = build(""); err != nil {
		c, clientsErr := goConsumer(ctx, s, o)
		if clientsErr != nil || len(c.Sources) == 0 {
			return nil, errors.Join(err, clientsErr)
		}
		overlay, overlayErr := clientOverlay(ctx, c, o, dir)
		if overlayErr != nil {
			return nil, errors.Join(err, overlayErr)
		}
		if err = build(overlay); err != nil {
			return nil, err
		}
	}
	stderr.Reset()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	address := listener.Addr().(*net.TCPAddr)
	if err := listener.Close(); err != nil {
		return nil, err
	}
	limited, cancel := context.WithTimeout(ctx, serverTimeout)
	defer cancel()
	exited := make(chan error, 1)
	go func() {
		exited <- commandenv.RunStreaming(limited, s.origin, server, nil, []string{"HOST=127.0.0.1", fmt.Sprintf("PORT=%d", address.Port), "TZ=UTC", "HOME=" + dir}, io.Discard, &stderr)
		cancel()
	}()
	served, err := listServer(limited, address.String(), methods)
	if err != nil && servesNothing(limited, address.String()) {
		err = ErrServesNothing
	}
	ended := limited.Err()
	cancel()
	exit := <-exited
	switch {
	case err == nil:
		return served, nil
	case errors.Is(err, ErrServesNothing):
		return nil, fmt.Errorf("%s %w (nothing answers at /mcp)", s.origin, err)
	case errors.Is(ended, context.DeadlineExceeded) && ctx.Err() == nil:
		err = fmt.Errorf("no catalog within %s", serverTimeout)
	case ended != nil:
		err = cmp.Or(exit, errors.New("the server exited before it listed its catalog"))
	}
	return nil, fmt.Errorf("%s: %w\n%s\n%s", s.origin, err, strings.TrimSpace(stderr.String()), readingHint)
}

// goConsumer returns s, a Go app, with the contracts of the apps whose clients it imports. A fresh clone does not have the
// clients, and s does not compile without them. The app that each one calls is the one that s requires or binds, in its
// server.json or else in its code.
func goConsumer(ctx context.Context, s *preparedSource, o Options) (Consumer, error) {
	packages, sources := ownPackages(findUp(evalPath(s.origin), "go.mod"), filepath.Dir(s.file()))
	written, err := serverJSON(s.origin)
	c := Consumer{Name: s.origin, Dir: s.origin, Targets: []string{TargetGo}, Descriptor: cmp.Or(written, writtenConfig(sources))}
	if err != nil || len(packages) == 0 {
		return c, err
	}
	if slices.Contains(o.building, s.file()) {
		return c, fmt.Errorf("contract dependency cycle at %s", s.file())
	}
	o.building = append(slices.Clone(o.building), s.file())
	siblings, installed, done := o.Workspace(s.origin)
	defer done()
	required, err := RequiredSources(c.Descriptor, siblings)
	if err != nil {
		return c, err
	}
	named := map[string]Source{}
	for _, source := range append(required, o.Sources...) {
		named[strings.ReplaceAll(source.Alias, "-", "")] = source
	}
	o.AppContract, o.Sources = installed, nil
	for _, name := range packages {
		source, known := named[name]
		if !known {
			return c, fmt.Errorf("%s is not in Requires or Bindings of the app's AppConfig, or of its server.json if it has one, where holon reads it before the app compiles; write it there with literals, or with constants of the same package", name)
		}
		c.Sources = append(c.Sources, source)
	}
	group, ctx := errgroup.WithContext(ctx)
	for i, source := range c.Sources {
		group.Go(func() error {
			document, err := ResolveDocument(ctx, source, o)
			if err != nil {
				return fmt.Errorf("%s: %w", source.Alias, err)
			}
			c.Sources[i].Server = document
			return nil
		})
	}
	return c, group.Wait()
}

// clientOverlay writes the clients of c to dir, and returns the file that adds them to a build of it.
func clientOverlay(ctx context.Context, c Consumer, o Options, dir string) (string, error) {
	prepared, err := Prepare(ctx, []Consumer{c}, o)
	if err != nil {
		return "", err
	}
	module, replace := filepath.Dir(findUp(evalPath(c.Dir), "go.mod")), map[string]string{}
	for name := range prepared.consumer(c.Name).packages[TargetGo] {
		replace[filepath.Join(slotDirectory(module, TargetGo), name)] = filepath.Join(slotDirectory(dir, TargetGo), name)
	}
	overlay := filepath.Join(dir, "overlay.json")
	err = os.WriteFile(overlay, []byte(encoded(map[string]any{"Replace": replace})), 0o644)
	return overlay, errors.Join(err, prepared.WriteClients(c.Name, dir))
}

// ownPackages follows the imports of the program in dir to the packages of module, a go.mod file: the generated clients by
// name, and the files of each other one, for any platform since Holon builds the program on another than this machine's. What it
// can't read, the build of the program reports.
func ownPackages(module, dir string) (clients []string, sources [][]string) {
	data, _ := os.ReadFile(module)
	own, dirs, anywhere := modfile.ModulePath(data)+"/", []string{dir}, build.Default
	anywhere.UseAllFiles = true
	for i := 0; i < len(dirs); i++ {
		read, _ := anywhere.ImportDir(dirs[i], 0)
		var files []string
		for _, name := range read.GoFiles {
			files = append(files, filepath.Join(dirs[i], name))
		}
		sources = append(sources, files)
		for _, imported := range read.Imports {
			name, inside := strings.CutPrefix(imported, own)
			found, next := &dirs, filepath.Join(filepath.Dir(module), filepath.FromSlash(name))
			if client, generated := strings.CutPrefix(name, slots[TargetGo].directory+"/"); generated {
				found, next = &clients, client
			}
			if inside && !slices.Contains(*found, next) {
				*found = append(*found, next)
			}
		}
	}
	return clients, sources
}

// writtenConfig returns the Requires and Bindings of the AppConfig in the packages of a Go app, where a value that is
// neither a literal nor a constant of its package is its own source text, which names no app and no server.
func writtenConfig(packages [][]string) *mcpregistry.Descriptor {
	var written struct {
		Requires map[string]mcpregistry.Requirement
		Bindings []string
	}
	for _, names := range packages {
		positions, files := token.NewFileSet(), []*ast.File{}
		for _, name := range names {
			file, _ := parser.ParseFile(positions, name, nil, parser.SkipObjectResolution)
			files = append(files, file)
		}
		constants := types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
		_, _ = (&types.Config{Error: func(error) {}}).Check("", positions, files, &constants)
		var value func(ast.Expr) any
		value = func(e ast.Expr) any {
			literal, ok := e.(*ast.CompositeLit)
			if !ok {
				return cmp.Or(constant.Val(constants.Types[e].Value), any(types.ExprString(e)))
			}
			members, elements := map[string]any{}, []any(nil)
			for _, element := range literal.Elts {
				if member, ok := element.(*ast.KeyValueExpr); ok {
					members[fmt.Sprint(value(member.Key))] = value(member.Value)
				} else {
					elements = append(elements, value(element))
				}
			}
			if len(members) > 0 {
				return members
			}
			return elements
		}
		for _, file := range files {
			for node := range ast.Preorder(file) {
				if config, ok := node.(*ast.CompositeLit); ok && strings.HasSuffix(types.ExprString(config.Type), "AppConfig") {
					_ = json.Unmarshal([]byte(encoded(value(config))), &written)
				}
			}
		}
	}
	return &mcpregistry.Descriptor{HolonMetadata: mcpregistry.HolonMetadata{Requires: written.Requires, Bindings: written.Bindings}}
}

// servesNothing reports whether the server at address answers an empty POST to /mcp as no MCP server does, which refuses it
// as a bad request.
func servesNothing(ctx context.Context, address string) bool {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+address+"/mcp", nil)
	if err != nil {
		return false
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	return response.StatusCode < http.StatusBadRequest || response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusMethodNotAllowed
}

func listServer(ctx context.Context, address string, methods []string) (*Served, error) {
	for {
		connection, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
		if err == nil {
			_ = connection.Close()
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	return listEndpoint(ctx, "http://"+address+"/mcp", methods)
}

func listEndpoint(ctx context.Context, location string, methods []string) (*Served, error) {
	session, err := dial(ctx, location, http.DefaultClient, clientCapabilities, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	init := session.InitializeResult()
	result := &Served{ServerInfo: json.RawMessage(encoded(init.ServerInfo)), Capabilities: init.Capabilities, Lists: map[string]ServedList{}}
	for _, method := range methods {
		pages, err := sessionPages(ctx, session, method)
		list := ServedList{Pages: pages}
		if err != nil {
			list.Error = err.Error()
		}
		result.Lists[method] = list
	}
	return result, nil
}

func sessionPages(ctx context.Context, session *mcp.ClientSession, method string) ([]json.RawMessage, error) {
	var pages []json.RawMessage
	for cursor := ""; ; {
		var result mcp.Result
		var err error
		switch method {
		case "tools/list":
			result, err = session.ListTools(ctx, &mcp.ListToolsParams{Cursor: cursor})
		case "resources/list":
			result, err = session.ListResources(ctx, &mcp.ListResourcesParams{Cursor: cursor})
		default:
			result, err = mcp.CallCustomMethod[*listEventsParams, *listEventsResult](ctx, session, method, &listEventsParams{Cursor: cursor})
		}
		if err != nil {
			return nil, err
		}
		page, _ := json.Marshal(result)
		var next struct{ NextCursor string }
		_ = json.Unmarshal(page, &next)
		if pages = append(pages, page); next.NextCursor == "" {
			return pages, nil
		}
		cursor = next.NextCursor
	}
}

func runLocal(ctx context.Context, toolingDir, language string, args []string, stdout io.Writer, signed bool) error {
	l := typeLanguages[language]
	run := func(with interpreter) error {
		limited, cancel := context.WithTimeout(ctx, serverTimeout)
		defer cancel()
		var stderr bytes.Buffer
		dir, runEnv := filepath.Join(toolingDir, language), os.Environ()
		var command []string
		origin := args[0]
		if language == "typescript" {
			if with.permFlag == "" {
				return fmt.Errorf("%s does not support Node.js --permission; install Node 22 or newer", with.program)
			}
			dir, origin = cmp.Or(evalPath(dir), dir), cmp.Or(evalPath(origin), origin)
			if signed {
				command = append(command, filepath.Join(dir, "extract.mjs"))
			}
			command = append(command, with.permFlag, "--disallow-code-generation-from-strings", "--experimental-vm-modules", "--no-warnings")
			for _, root := range outermostRoots(append(sandboxReadRoots(origin), dir)) {
				command = append(command, "--allow-fs-read="+root)
			}
			runEnv = []string{"TZ=UTC"}
		}
		command = append(append(command, filepath.Join(dir, l.runner), origin), args[1:]...)
		err := commandenv.RunStreaming(limited, "", with.program, command, runEnv, stdout, &stderr)
		if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("%s: no catalog within %s", args[1], serverTimeout)
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return &runnerError{Status: exit.ExitCode(), Stderr: stderr.String()}
		}
		return err
	}
	if language == "python" {
		if own := pythonEnvironment(args[0]); own != "" && exec.CommandContext(ctx, own, l.probe...).Run() == nil {
			err := run(interpreter{program: own})
			if failed, ok := errors.AsType[*runnerError](err); !ok || failed.Status != 3 ||
				!strings.HasSuffix(failed.Stderr, "\nmcp\n") && !strings.HasSuffix(failed.Stderr, "\npydantic\n") {
				return err
			}
		}
	}
	found, err := l.localProgram(ctx)
	if err != nil {
		return err
	}
	return run(found)
}

// Check type-checks the app's calls against its generated clients, which [Generate] keeps current.
func Check(ctx context.Context, c Consumer, options Options) error {
	o, dir := options.defaults(), c.Dir
	if err := checkTypeScriptServerPackage(ctx, cmp.Or(c.Server.Dir, dir)); err != nil {
		return err
	}
	var languages []string
	for _, target := range c.Targets {
		if pkg, ok := NodePackages[target]; ok {
			if err := installedRuntime(dir, pkg); err != nil {
				return err
			}
		}
		languages = append(languages, string(slots[target].language))
	}
	slices.Sort(languages)
	for _, language := range slices.Compact(languages) {
		var program string
		var extra []string
		switch language {
		case "go":
			program = "go"
			_, entry := SplitSource(c.Server.Dir)
			if err := checkGoMod(ctx, program, dir, entry, ""); err != nil {
				return err
			}
		case "typescript":
			if findUp(dir, "tsconfig.json") == "" {
				return fmt.Errorf("%s: no tsconfig.json here or in a parent directory; checking a project needs one", dir)
			}
			extra = HookFiles(dir, language)
		case "python":
			program = pythonEnvironment(dir)
		}
		if program == "" {
			found, err := typeLanguages[language].localProgram(ctx)
			if err != nil {
				return err
			}
			program = found.program
		}
		if err := RunCheck(ctx, dir, program, CheckSpec{Language: language, Extra: extra, HasConfig: true}, append(os.Environ(), hermetic...), o.Stdout, o.Stderr); err != nil {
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

type ListedTools map[string]bool

func (l ListedTools) Decode(page []json.RawMessage) ([]*mcp.Tool, error) {
	decoded, _, err := l.check(page)
	return decoded, err
}

func (l ListedTools) check(page []json.RawMessage) ([]*mcp.Tool, []Finding, error) {
	decoded, refused := make([]*mcp.Tool, 0, len(page)), error(nil)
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
	}
	findings, err := flong.Check(page[:len(decoded)])
	if err := cmp.Or(err, refused); err != nil {
		return nil, nil, err
	}
	return decoded, findings, nil
}

// Check checks what the app in dir lists, and rules for it.
func (s *Served) Check(dir string, rules map[string]protocol.AccessRule) ([]Finding, error) {
	listed, findings := ListedTools{}, []Finding{}
	if descriptor, err := serverJSON(dir); err != nil {
		return nil, err
	} else if descriptor != nil {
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
	events, err := listCatalog(&mcp.ServerCapabilities{Extensions: cmp.Or(s.Capabilities, &mcp.ServerCapabilities{}).Extensions}, s.pages)
	if err != nil {
		return nil, err
	}
	lost, err := withoutMethod(slices.Sorted(maps.Keys(listed)))
	if err != nil {
		return nil, err
	}
	for _, name := range lost {
		findings = append(findings, Finding{Rule: "client-name", Tool: name, Message: name + " has no method in a generated client, since another tool or the client itself takes its name"})
	}
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		if !listed[name] && !slices.ContainsFunc(events.Events, func(e Event) bool { return e.Name == name }) {
			return nil, fmt.Errorf("access.tools[%s] names a tool the app does not list", name)
		}
	}
	return findings, nil
}

// Descriptor starts the app at source and returns what it declares.
func Descriptor(ctx context.Context, source string, options Options) (*mcpregistry.Descriptor, error) {
	served, err := Read(ctx, source, options)
	if err != nil {
		return nil, err
	}
	dir, _ := SplitSource(source)
	return served.Descriptor(dir)
}

// Read starts the app at source, and returns what it declares and what methods list.
func Read(ctx context.Context, source string, options Options, methods ...string) (*Served, error) {
	origin, entry, err := serverEntry(source)
	if err != nil {
		return nil, err
	}
	toolingDir, remove := unpackedTooling()
	defer remove()
	return runServer(ctx, toolingDir, &preparedSource{source: source, origin: origin, entry: entry}, options.defaults(), methods...)
}

// Running returns what the app in dir declares, which answers at location, and its contract.
func Running(ctx context.Context, dir, location string) (*mcpregistry.Descriptor, *Document, error) {
	limited, cancel := context.WithTimeout(ctx, serverTimeout)
	defer cancel()
	served, err := listEndpoint(limited, location, runtimecontract.CatalogMethods)
	if err != nil {
		return nil, nil, err
	}
	contract, err := listCatalog(served.Capabilities, served.pages)
	var app *mcpregistry.Descriptor
	if err == nil {
		app, err = served.Descriptor(dir)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", location, err)
	}
	document, err := NewDocument(&Metadata{Identity: Identity{Name: app.Name, Version: app.Version}, Schema: contract})
	return app, document, err
}

func Findings(ctx context.Context, c Consumer, options Options) ([]Finding, error) {
	origin, entry, err := serverEntry(c.Server.Dir)
	source := &preparedSource{source: c.Server.Dir, origin: origin, entry: entry, server: c.Descriptor}
	if err != nil {
		return nil, err
	}
	toolingDir, remove := unpackedTooling()
	defer remove()
	served, err := runServer(ctx, toolingDir, source, options.defaults(), runtimecontract.CatalogMethods...)
	if err != nil {
		return nil, err
	}
	findings, err := served.Check(origin, nil)
	if err != nil {
		return nil, err
	}
	return findings, served.CheckNodePackages(origin)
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

func checkTypeScriptServerPackage(ctx context.Context, serverDir string) error {
	origin, entry, err := serverEntry(serverDir)
	if err != nil || entryTargets[filepath.Ext(entry)] != TargetTS {
		return nil
	}
	toolingDir, remove := unpackedTooling()
	defer remove()
	dir, err := toolingDir()
	if err != nil {
		return err
	}
	var stdout bytes.Buffer
	if err := runLocal(ctx, dir, "typescript", []string{origin, entry, "--imports"}, &stdout, false); err != nil {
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
		prepared, err := prepareSource(server, true)
		if err != nil {
			return nil, err
		}
		toolingDir, remove := unpackedTooling()
		defer remove()
		if err := extractSource(ctx, toolingDir, prepared, o, false); err != nil {
			return nil, err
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
	case Installed:
		return nil, fmt.Errorf("dependency %s %w", server, ErrNoServer)
	}
	session := *client
	session.Timeout = 0
	if client.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, client.Timeout)
		defer cancel()
	}
	return dial(ctx, location, &session, callCapabilities, o.Elicit)
}

func dial(ctx context.Context, location string, client *http.Client, capabilities *mcp.ClientCapabilities, elicit Elicit) (*mcp.ClientSession, error) {
	if err := mcpregistry.ValidateEndpoint(location); err != nil {
		return nil, err
	}
	c := mcp.NewClient(&mcp.Implementation{Name: "holon", Version: "0.0.1"}, &mcp.ClientOptions{Capabilities: capabilities, ElicitationHandler: elicit})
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
	// Only the server om serves a document from lists the document's event types.
	server, err := compiled.Document.Handler(func(context.Context, string) (string, bool) { return "", false }, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	identity := Identity{Name: compiled.Document.Title, Version: cmp.Or(compiled.Document.Version, unversioned)}
	document, err := liveContract(ctx, "https://openapi.invalid", &identity, &http.Client{Transport: clientutil.RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, r)
		return recorder.Result(), nil
	})})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return document, nil
}

func endpointClient(alias string, location Endpoint, o Options) *http.Client {
	endpoint, _ := url.Parse(string(location))
	transport := &endpointTransport{RoundTripper: cmp.Or(o.HTTPClient.Transport, http.DefaultTransport), origin: endpoint.Scheme + "://" + endpoint.Host, resource: string(location), signIn: o.SignIn}
	if alias != "" {
		transport.variable = strings.TrimSuffix(protocol.DependencyEnvName(alias), "_URL") + "_TOKEN"
		transport.token = os.Getenv(transport.variable)
		if host := endpoint.Hostname(); transport.token != "" && endpoint.Scheme == "http" && host != "localhost" && !net.ParseIP(host).IsLoopback() {
			transport.refusal = fmt.Errorf("refusing to send %s to %s without HTTPS", transport.variable, transport.origin)
		}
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
	reason := "" // what the server's JSON-RPC error says and "; ", when a refusal carries one
	send := func(req *http.Request, tok string) (*http.Response, bool, error) {
		resp, err := t.RoundTripper.RoundTrip(clientutil.Bearer(req, t.origin, tok))
		denied := err == nil && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden)
		if denied {
			var said struct{ Error struct{ Message string } }
			_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&said)
			if _, reason = resp.Body.Close(), ""; said.Error.Message != "" && !strings.ContainsFunc(said.Error.Message, unicode.IsControl) {
				reason = said.Error.Message + "; "
			}
		}
		return resp, denied, err
	}
	response, denied, err := send(request, token)
	if !denied {
		return response, err
	}
	from := cmp.Or(t.variable, "signing in")
	if token == "" && t.signIn != nil {
		if token, err = t.signIn(request.Context(), t.resource); err != nil {
			return nil, refuse(fmt.Errorf("%s%w", reason, err))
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
	return nil, refuse(fmt.Errorf("server refused the request with HTTP %d; %s%s", response.StatusCode, reason, hint))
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
		_, _, metadata, err := ImageDocument(ctx, id, o.HTTPClient)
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

func ImageRepository(image string, client *http.Client) (*remote.Repository, error) {
	named, err := ociimage.Parse(image)
	if err != nil {
		return nil, err
	}
	return Repository(named.Name(), client, nil)
}

// Repository opens a repository with credential, or with Docker's own where credential is nil.
func Repository(name string, client *http.Client, credential auth.CredentialFunc) (*remote.Repository, error) {
	repository, err := remote.NewRepository(name)
	if err != nil {
		return nil, err
	}
	if credential == nil {
		store, err := credentials.NewStoreFromDocker(credentials.StoreOptions{})
		if err != nil {
			return nil, fmt.Errorf("read source registry credentials: %w", err)
		}
		credential = credentials.Credential(store)
	}
	repository.Client = &auth.Client{Client: cmp.Or(client, retry.DefaultClient), Cache: auth.NewCache(), Credential: credential}
	return repository, nil
}

// ImageDocument resolves image in its repository and reads its contract, which is nil if the image carries none.
func ImageDocument(ctx context.Context, image string, client *http.Client) (repository *remote.Repository, descriptor ocispec.Descriptor, document *Document, err error) {
	if repository, err = ImageRepository(image, client); err != nil {
		return nil, descriptor, nil, err
	}
	if descriptor, err = repository.Resolve(ctx, image); err != nil {
		return nil, descriptor, nil, fmt.Errorf("resolve %s: %w", image, err)
	}
	var index ocispec.Index
	if ociimage.IsIndexType(descriptor.MediaType) {
		err = ociimage.FetchJSON(ctx, repository, descriptor, &index)
	}
	if ref := index.Annotations[ociimage.DigestAnnotation]; err == nil && ref != "" {
		document, err = FetchDocument(ctx, repository.Blobs(), ref)
	}
	return repository, descriptor, document, err
}

func WriteDocument(ctx context.Context, repository oras.Target, index ocispec.Index, metadata *Metadata, documents map[string]*Document) (ocispec.Descriptor, error) {
	own, err := NewDocument(metadata)
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	contents := []*Document{own}
	for _, alias := range slices.Sorted(maps.Keys(metadata.Requires)) {
		contents = append(contents, documents[metadata.Requires[alias]])
	}
	var layers []ocispec.Descriptor
	for _, doc := range contents {
		layer, err := oras.PushBytes(ctx, repository, ociimage.ContractMediaType, doc.Data)
		if err != nil {
			return ocispec.Descriptor{}, err
		}
		layers = append(layers, layer)
	}
	contract, err := oras.PackManifest(ctx, repository, oras.PackManifestVersion1_1, ociimage.ContractMediaType, oras.PackManifestOptions{
		Layers: layers, ManifestAnnotations: map[string]string{ocispec.AnnotationCreated: "1970-01-01T00:00:00Z"},
	})
	if err != nil {
		return ocispec.Descriptor{}, err
	}
	contract.Platform = &ocispec.Platform{OS: "unknown", Architecture: "unknown"}
	annotations := map[string]string{}
	maps.Copy(annotations, index.Annotations)
	annotations[ociimage.DigestAnnotation] = own.Digest
	return oras.PushBytes(ctx, repository, ocispec.MediaTypeImageIndex, ociimage.IndexBytes("", append(index.Manifests, contract), annotations))
}

func AddDocument(ctx context.Context, image string, document *Document, client *http.Client) (string, error) {
	repository, err := ImageRepository(image, client)
	if err != nil {
		return "", err
	}
	descriptor, err := repository.Resolve(ctx, image)
	var index ocispec.Index
	if err == nil && ociimage.IsIndexType(descriptor.MediaType) {
		err = ociimage.FetchJSON(ctx, repository, descriptor, &index)
		index.Manifests = slices.DeleteFunc(index.Manifests, func(m ocispec.Descriptor) bool { return m.ArtifactType == ociimage.ContractMediaType })
	} else if err == nil {
		descriptor, err = ociimage.WithPlatform(ctx, repository, descriptor)
		index.Manifests = []ocispec.Descriptor{descriptor}
	}
	if err == nil {
		descriptor, err = WriteDocument(ctx, repository, index, &Metadata{Identity: document.Identity, Schema: document.Schema}, nil)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", image, err)
	}
	return repository.Reference.String() + "@" + descriptor.Digest.String(), nil
}

func liveContract(ctx context.Context, location string, identity *Identity, client *http.Client) (*Document, error) {
	session, err := dial(ctx, location, client, clientCapabilities, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	init := session.InitializeResult()
	contract, err := listCatalog(init.Capabilities, func(method string) ([]json.RawMessage, error) {
		return sessionPages(ctx, session, method)
	})
	if err != nil {
		return nil, err
	}
	var id Identity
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
	bindings map[string][]string
	own      *Metadata // the app's identity and requirements, and its functions once they are read
	document *Document
	err      error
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

func (p *Prepared) Metadata() map[string]*Metadata {
	result := map[string]*Metadata{}
	for _, c := range p.consumers {
		result[c.Name] = c.document.Metadata
	}
	return result
}

func (p *Prepared) Signatures(consumer string) json.RawMessage {
	if c := p.consumer(consumer); c != nil && c.server != nil {
		return slices.Clone(c.server.signatures)
	}
	return nil
}

func (p *Prepared) CheckEntry(consumer string) (entry, language string, ok bool) {
	c := p.consumer(consumer)
	if c == nil || c.server == nil {
		return "", "", false
	}
	entry, _ = filepath.Rel(c.Dir, c.server.file())
	return filepath.ToSlash(entry), c.server.language(), true
}

func ContractOnly(dir string) bool {
	entry, err := SourceEntry(dir)
	return err == nil && entry == "" && IsFile(filepath.Join(dir, ContractFile))
}

func prepareSource(p Path, snapshot bool) (*preparedSource, error) {
	origin, entry, err := serverEntry(p.Dir)
	if err != nil && !ContractOnly(p.Dir) {
		return nil, err
	}
	origin = cmp.Or(origin, p.Dir)
	s := &preparedSource{source: p.Dir, origin: origin, entry: entry, metadata: &Metadata{}}
	switch {
	case entry == "":
		var doc *Document
		if doc, err = readCommittedContract(origin); err != nil {
			return nil, err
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

// preparer holds what preparation shares between consumers: each path source extracted once, each
// registry and endpoint source fetched once, and the consumers whose requirements are being resolved.
type preparer struct {
	*Prepared
	paths    map[string]*preparedSource
	fetched  map[string]func() (*Document, error)
	visiting map[*preparedConsumer]bool
	generate bool
	writeDir bool
}

// prepare prepares every consumer that it can, and returns the errors of the others too. With generate it reads only
// the functions that a client is generated from, and first writes the clients that the app needs to be read.
func prepare(ctx context.Context, consumers []Consumer, options Options, generate bool) (*Prepared, error) {
	o := options.defaults()
	p := &preparer{
		Prepared: &Prepared{consumers: make([]*preparedConsumer, 0, len(consumers)), documents: map[string]*Document{}},
		paths:    map[string]*preparedSource{}, fetched: map[string]func() (*Document, error){}, visiting: map[*preparedConsumer]bool{},
		generate: generate, writeDir: generate || options.WriteDir,
	}
	toolingDir, remove := unpackedTooling()
	defer remove()
	ctx, cancel := context.WithCancel(ctx)
	var group sync.WaitGroup
	defer group.Wait()
	defer cancel()
	for _, c := range consumers {
		var failed error
		if generate {
			if err := InstallRuntimes(ctx, c, o); err != nil {
				failed = fmt.Errorf("%s: %w", c.Name, err)
			}
		}
		for _, source := range append([]Source{{Server: c.Server}}, c.Sources...) {
			switch server := source.Server.(type) {
			case Path:
				if _, done := p.paths[server.Dir]; server.Dir == "" || done {
					continue
				}
				s, err := prepareSource(server, generate)
				if err != nil {
					failed = errors.Join(failed, err)
					continue
				}
				s.read = sync.OnceValue(func() error { return extractSource(ctx, toolingDir, s, o, true) })
				p.paths[server.Dir] = s
			case Registry, Endpoint, Installed:
				if _, started := p.fetched[source.key()]; !started {
					fetch := sync.OnceValues(func() (*Document, error) { return ResolveDocument(ctx, source, o) })
					p.fetched[source.key()] = fetch
					group.Go(func() { _, _ = fetch() })
				}
			}
		}
		own := p.paths[c.Server.Dir]
		if own != nil && own.server == nil {
			own.server = c.Descriptor
		}
		p.consumers = append(p.consumers, &preparedConsumer{Consumer: c, server: own, packages: map[string]map[string][]byte{}, bindings: map[string][]string{}, err: failed})
	}
	var reading sync.WaitGroup
	for _, s := range p.paths {
		if !slices.ContainsFunc(p.consumers, func(c *preparedConsumer) bool { return c.server == s && (len(c.Sources) > 0 || !p.reads(c)) }) {
			reading.Go(func() { _ = s.read() })
		}
	}
	reading.Wait()
	var failed []error
	for _, c := range p.consumers {
		failed = append(failed, p.prepareConsumer(ctx, c, p.reads(c)))
	}
	return p.Prepared, errors.Join(failed...)
}

// reads reports whether c's own functions are part of what is prepared. A Go client has none of them.
func (p *preparer) reads(c *preparedConsumer) bool {
	return !p.generate || slices.ContainsFunc(c.Targets, func(target string) bool { return target != TargetGo })
}

func (p *preparer) resolve(ctx context.Context, source Source) (*Document, error) {
	switch server := source.Server.(type) {
	case Path:
		dep := p.paths[server.Dir]
		if i := slices.IndexFunc(p.consumers, func(c *preparedConsumer) bool { return c.server != nil && c.server.file() == dep.file() }); i >= 0 {
			c := p.consumers[i]
			if p.visiting[c] {
				return nil, fmt.Errorf("contract dependency cycle at %s", c.Name)
			}
			if p.prepareConsumer(ctx, c, true) != nil {
				return nil, fmt.Errorf("it requires %s, which failed", c.Name)
			}
			return c.document, nil
		}
		if err := dep.read(); err != nil {
			return nil, err
		}
		return NewDocument(dep.metadata)
	case Registry, Endpoint, Installed:
		document, err := p.fetched[source.key()]()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", source.Server, err)
		}
		return document, nil
	}
	return ResolveDocument(ctx, source, Options{})
}

// prepareConsumer prepares the clients that c needs to be read, and with read set then reads its functions.
func (p *preparer) prepareConsumer(ctx context.Context, c *preparedConsumer, read bool) error {
	if c.own == nil && c.err == nil {
		p.visiting[c] = true
		if c.err = p.resolveSources(ctx, c); c.err == nil {
			c.err = p.prepareClients(c)
		}
		p.visiting[c] = false
	}
	if read && c.document == nil && c.err == nil {
		c.err = p.readConsumer(c)
	}
	return c.err
}

func (p *preparer) prepareClients(c *preparedConsumer) (err error) {
	for _, target := range c.Targets {
		if c.packages[target], err = c.clients(target, c.own, p.documents); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	if p.writeDir {
		return c.write(c.Dir)
	}
	return nil
}

func (p *preparer) readConsumer(c *preparedConsumer) (err error) {
	unread := c.ServerUnread && c.server != nil
	if s := c.server; s != nil {
		if err := s.read(); p.generate && errors.Is(err, ErrServesNothing) {
			c.server = nil
		} else if err != nil {
			return err
		} else {
			c.own.Identity, c.own.Schema = s.metadata.Identity, s.metadata.Schema
		}
	}
	if c.document, err = NewDocument(c.own); err != nil {
		return err
	}
	p.documents[c.document.Digest] = c.document
	if unread {
		c.ServerUnread = false
		return p.prepareClients(c)
	}
	return nil
}

func (p *preparer) resolveSources(ctx context.Context, c *preparedConsumer) error {
	identity, err := manifestIdentity(c.Dir, c.Targets)
	if err != nil {
		return err
	}
	d := cmp.Or(c.Descriptor, &mcpregistry.Descriptor{})
	identity = cmp.Or(Identity{Name: d.Name, Version: d.Version}, identity, Identity{Name: c.Name, Version: unversioned})
	var schema *Contract
	if c.server != nil {
		if !lexicallyInside(c.server.origin, c.Dir) {
			return fmt.Errorf("%s: own server %s is outside %s", c.Name, c.server.origin, c.Dir)
		}
		identity, schema = cmp.Or(c.server.metadata.Identity, identity), c.server.metadata.Schema
	}
	own := &Metadata{Identity: identity, Schema: schema, Requires: map[string]string{}}
	aliases := map[string]Server{}
	for _, source := range c.Sources {
		if source.Declared && aliases[source.Alias] != nil {
			continue
		}
		meta, err := p.resolve(ctx, source)
		if err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
		if meta.Schema == nil {
			return fmt.Errorf("%s: %s has no contract", c.Name, source.Server)
		}
		alias := cmp.Or(source.Alias, ServerKey(meta.Identity.Name))
		if !validAlias(alias) {
			return fmt.Errorf("%s: cannot derive a client name from %q; write ALIAS=%s", c.Name, meta.Identity.Name, source.Server)
		}
		if prior, taken := aliases[alias]; taken {
			return fmt.Errorf("%s: %s and %s both become apps.%s; write ALIAS= for one of them", c.Name, prior, source.Server, alias)
		}
		aliases[alias], own.Requires[alias], p.documents[meta.Digest] = source.Server, meta.Digest, meta
		if slices.Contains(d.Bindings, alias) {
			names, err := meta.Schema.variables(alias)
			if err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			} else if len(names) > 0 {
				c.bindings[alias] = names
			}
			if _, required := d.Requires[alias]; !required {
				delete(own.Requires, alias)
			}
		}
	}
	c.own, c.ServerUnread = own, c.ServerUnread || c.server != nil && schema == nil
	return nil
}

// Generate writes the clients of every consumer that it can, and returns the errors of the others.
func Generate(ctx context.Context, consumers []Consumer, options Options) error {
	release, err := acquireLocks(consumers, ".lock")
	if err != nil {
		return err
	}
	defer release()
	if err := MapClients(consumers, options); err != nil {
		return err
	}
	prepared, err := prepare(ctx, consumers, options, true)
	return errors.Join(err, prepared.Write(options.defaults().Stdout))
}

// installing has one app at a time install its dependencies, since those of a workspace share a folder.
var installing sync.Mutex

// InstallRuntimes installs the dependencies of an app that lacks the Holon SDK it declares.
func InstallRuntimes(ctx context.Context, c Consumer, options Options) error {
	installing.Lock()
	defer installing.Unlock()
	for _, target := range c.Targets {
		pkg, node := NodePackages[target]
		if node && installedRuntime(c.Dir, pkg) != nil || target == TargetPy && pythonEnvironment(c.Dir) == "" {
			err := Install(ctx, c.Dir, options)
			if err == nil && node {
				err = installedRuntime(c.Dir, pkg)
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Prepared) Write(stdout io.Writer) error {
	for _, c := range p.consumers {
		if c.err != nil {
			continue
		}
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
	for _, target := range slices.Sorted(maps.Keys(c.packages)) {
		if err := writeSlot(dir, target, c.packages[target]); err != nil {
			return fmt.Errorf("%s: %w", c.Name, err)
		}
	}
	return nil
}

var errDevManaged = errors.New("holon dev already keeps these types current; stop it only to change -s overrides")

// Managed reports whether holon dev keeps the clients of the app current.
func Managed(c Consumer) bool {
	release, err := acquireLocks([]Consumer{c}, ".dev.lock")
	if err == nil {
		release()
	}
	return errors.Is(err, errDevManaged)
}

// AcquireLocks takes the clients of the apps for a command that keeps them current until it releases them.
func AcquireLocks(consumers []Consumer) (func(), error) {
	return acquireLocks(consumers, ".lock", ".dev.lock")
}

func acquireLocks(consumers []Consumer, suffixes ...string) (func(), error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(cache, "holon", "type-locks")
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	paths := map[string]Consumer{}
	for _, c := range consumers {
		real, err := filepath.EvalSymlinks(c.Dir)
		if err != nil {
			return nil, err
		}
		if other, taken := paths[real]; taken && !c.callsAs(other) {
			return nil, fmt.Errorf("%s and %s are both in %s, which keeps the clients of one app: give each app its own folder", other.Name, c.Name, real)
		}
		paths[real] = c
	}
	var locks []*flock.Flock
	release := func() {
		for _, lock := range locks {
			_ = lock.Unlock()
		}
	}
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		for _, suffix := range suffixes {
			lock := flock.New(filepath.Join(dir, digest.FromString(p).Encoded()+suffix))
			ok, err := lock.TryLock()
			if err == nil && !ok {
				err = fmt.Errorf("%s is already managed by another holon command; stop it before changing dependency bindings", p)
				if suffix == ".dev.lock" || Managed(Consumer{Dir: p}) {
					err = fmt.Errorf("%s: %w", p, errDevManaged)
				}
			}
			if err != nil {
				release()
				return nil, err
			}
			locks = append(locks, lock)
		}
	}
	return release, nil
}
