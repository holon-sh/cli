package typegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/tooling"
	"github.com/holon-sh/protocol/runtimecontract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ContractFile = "holon-contract.json"
	tscRunner    = `const r=require("node:module").createRequire(process.cwd()+"/package.json"),p=r.resolve("typescript/package.json");process.argv.splice(1,0,require("node:path").join(require("node:path").dirname(p),require(p).bin.tsc));require(process.argv[1])`
)

// Served is what a running server answers to initialize and to each catalog list.
type Served struct {
	ServerInfo   json.RawMessage         `json:"serverInfo"`
	Capabilities *mcp.ServerCapabilities `json:"capabilities"`
	Lists        map[string]ServedList   `json:"lists"`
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

// RunnerError is a contract runner's failure: status 2 is a diagnostic; status 3 is a missing package.
type RunnerError struct {
	Status int
	Stderr string
}

func (e *RunnerError) Error() string {
	return fmt.Sprintf("contract runner exited with status %d: %s", e.Status, strings.TrimSpace(e.Stderr))
}

var (
	serverTimeout = 30 * time.Second
	typeLanguages = map[string]struct {
		runner          string
		programs, probe []string
	}{
		"typescript": {"runner.mjs", []string{"node"}, []string{"-e", "process.exit(Number(process.versions.node.split('.')[0]) < 22 ? 1 : 0)"}},
		"python":     {"extract.py", []string{"python3", "python3.15", "python3.14", "python3.13", "python3.12", "python3.11"}, []string{"-I", "-c", "import sys; sys.exit(sys.version_info < (3, 11))"}},
	}
)

// RunnerCommand is the interpreter arguments that run language's contract runner from dir.
func RunnerCommand(language, dir string) []string {
	return []string{filepath.Join(dir, typeLanguages[language].runner)}
}

// CheckArgs returns the interpreter arguments that type-check entry (or the whole project when empty).
func CheckArgs(language, entry string, hasConfig bool, devNull string) []string {
	if language == "python" {
		return []string{"-m", "mypy", "--no-incremental", "--cache-dir", devNull, "--check-untyped-defs", "--explicit-package-bases", "--exclude", `/(\.venv|venv|node_modules)/`, cmp.Or(entry, ".")}
	}
	args := []string{"-e", tscRunner, "--", "--noEmit"}
	if !hasConfig {
		args = append(args, "--strict", "--skipLibCheck", "--allowJs", "--target", "ES2023", "--module", "NodeNext", "--moduleResolution", "NodeNext", "--allowImportingTsExtensions", entry)
	}
	return args
}

func localProgram(ctx context.Context, language string) (string, error) {
	l := typeLanguages[language]
	for _, program := range l.programs {
		if exec.CommandContext(ctx, program, l.probe...).Run() == nil {
			return program, nil
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return "", fmt.Errorf("install a supported interpreter (%s)", strings.Join(l.programs, ", "))
}

type missingPackage struct{ name, diagnostic string }

func (m *missingPackage) Error() string { return m.name + " is not installed" }

func withTooling(fn func(root string) error) error {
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

func extractSources(ctx context.Context, sources []*preparedSource, o Options, drift bool) error {
	type job struct {
		src       *preparedSource
		committed *Document
		served    *Served
		err       error
	}
	var jobs []job
	for _, s := range sources {
		if s.language() == "go" || s.metadata.Schema != nil {
			continue
		}
		document, err := s.committedContract()
		if err != nil {
			return err
		}
		jobs = append(jobs, job{src: s, committed: document})
	}
	if len(jobs) == 0 {
		return nil
	}
	if err := withTooling(func(root string) error {
		var group sync.WaitGroup
		for i := range jobs {
			group.Go(func() { jobs[i].served, jobs[i].err = runServer(ctx, root, jobs[i].src, o) })
		}
		group.Wait()
		return nil
	}); err != nil {
		return err
	}
	for _, j := range jobs {
		s := j.src
		if missing, ok := errors.AsType[*missingPackage](j.err); ok {
			if j.committed == nil {
				return fmt.Errorf("%s: %s is not installed; install the application's dependencies, or commit its contract (holon types generate --contract %s -o %s)\n%s", s.origin, missing.name, s.origin, filepath.Join(s.origin, ContractFile), missing.diagnostic)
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

func (s *preparedSource) committedContract() (*Document, error) {
	file := filepath.Join(s.origin, ContractFile)
	data, err := readOptional(file)
	if err != nil || data == nil {
		return nil, err
	}
	document, err := ParseDocument(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if document.Schema == nil {
		return nil, fmt.Errorf("%s has no contract", file)
	}
	if s.metadata.Identity != (Identity{}) && document.Identity != s.metadata.Identity {
		return nil, fmt.Errorf("%s describes %s but server.json names %s", file, document.Identity, s.metadata.Identity)
	}
	return document, nil
}

func runServer(ctx context.Context, toolingDir string, s *preparedSource, o Options) (*Served, error) {
	language := s.language()
	extensions, _ := json.Marshal(clientExtensions)
	args := append([]string{s.origin, s.entry, string(extensions), string(emptyClients(language))}, runtimecontract.CatalogMethods...)
	var stdout bytes.Buffer
	var err error
	if o.Run != nil {
		err = o.Run(ctx, language, toolingDir, args, &stdout)
	} else {
		err = runLocal(ctx, toolingDir, language, args, &stdout, o.Env)
	}
	if failed, ok := errors.AsType[*RunnerError](err); ok {
		switch failed.Status {
		case 3:
			lines := strings.Split(strings.TrimRight(failed.Stderr, "\n"), "\n")
			return nil, &missingPackage{name: lines[len(lines)-1], diagnostic: strings.Join(lines[:len(lines)-1], "\n")}
		case 2:
			return nil, fmt.Errorf("%s: %s", s.origin, strings.TrimSpace(failed.Stderr))
		}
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

func emptyClients(language string) []byte {
	target, name, text := TargetPy, pythonModule, pythonEmpty
	if language == "typescript" {
		files, _ := typeScriptSlot(TargetTS, Identity{"holon-contract", unversioned}, "", "", nil)
		target, name, text = TargetTS, typeScriptModule, string(files[typeScriptModule])
	}
	clients, _ := json.Marshal(map[string]string{path.Join(slots[target].directory, name): text})
	return clients
}

func runLocal(ctx context.Context, toolingDir, language string, args []string, stdout io.Writer, env []string) error {
	run := func(program string) error {
		limited, cancel := context.WithTimeout(ctx, serverTimeout)
		defer cancel()
		command := exec.CommandContext(limited, program, slices.Concat(RunnerCommand(language, filepath.Join(toolingDir, language)), args)...)
		command.Env = commandenv.Environ(env)
		var stderr bytes.Buffer
		command.Stdout, command.Stderr = stdout, &stderr
		err := command.Run()
		if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return fmt.Errorf("%s: no catalog within %s", args[1], serverTimeout)
		}
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return &RunnerError{Status: exit.ExitCode(), Stderr: stderr.String()}
		}
		return err
	}
	if language == "python" {
		if own := pythonEnvironment(args[0]); own != "" && exec.CommandContext(ctx, own, typeLanguages[language].probe...).Run() == nil {
			if err := run(own); err == nil {
				return nil
			} else if failed, ok := errors.AsType[*RunnerError](err); !ok || failed.Status != 3 || !strings.HasSuffix(failed.Stderr, "\nmcp\n") && !strings.HasSuffix(failed.Stderr, "\npydantic\n") {
				return err
			}
		}
	}
	program, err := localProgram(ctx, language)
	if err != nil {
		return err
	}
	return run(program)
}

func Check(ctx context.Context, c Consumer, options Options) error {
	o, dir := options.defaults(), c.Dir
	var languages []string
	for _, target := range c.Targets {
		language := string(slots[target].language)
		if language == "go" {
			continue
		}
		if pkg, ok := NodePackages[target]; ok {
			if err := installedRuntime(dir, pkg); err != nil {
				return err
			}
		}
		if !generatedSlot(dir, target) {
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
		var program string
		if language == "python" {
			program = pythonEnvironment(dir)
		}
		if program == "" {
			var err error
			if program, err = localProgram(ctx, language); err != nil {
				return err
			}
		}
		if err := commandenv.RunStreaming(ctx, dir, program, CheckArgs(language, "", hasConfig, os.DevNull), append(commandenv.Environ(o.Env), "PYTHONDONTWRITEBYTECODE=1"), o.Stdout, o.Stderr); err != nil {
			return fmt.Errorf("%s does not type-check against its typed contracts: %w", filepath.Base(dir), err)
		}
	}
	fmt.Fprintf(o.Stdout, "%s: typed contracts check passed.\n", filepath.Base(dir))
	return nil
}

// CheckEntry is the consumer's own server entry, relative to the consumer directory, and its language.
func (p *Prepared) CheckEntry(consumer string) (entry, language string, ok bool) {
	c := p.byName(consumer)
	if c == nil || c.server == nil || c.server.metadata.Schema == nil {
		return "", "", false
	}
	entry, _ = filepath.Rel(c.Dir, filepath.Join(c.server.origin, c.server.entry))
	return filepath.ToSlash(entry), c.server.language(), true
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

func IsFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
