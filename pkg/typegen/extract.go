package typegen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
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
	if list := s.Lists[method]; list.Error != "" {
		return nil, errors.New(list.Error)
	} else {
		return list.Pages, nil
	}
}

// RunnerError is a contract runner's failure: the status it exited with and what it wrote to
// stderr. Status 2 is a diagnostic; status 3 means the server stopped on an uninstalled package,
// named on the last line.
type RunnerError struct {
	Status int
	Stderr string
}

func (e *RunnerError) Error() string {
	return fmt.Sprintf("contract runner exited with status %d: %s", e.Status, strings.TrimSpace(e.Stderr))
}

func (e *RunnerError) missing() (name, diagnostic string, ok bool) {
	if e.Status != 3 {
		return "", "", false
	}
	lines := strings.Split(strings.TrimRight(e.Stderr, "\n"), "\n")
	return lines[len(lines)-1], strings.Join(lines[:len(lines)-1], "\n"), true
}

var serverTimeout = 30 * time.Second

type typeLanguage struct {
	flags           []string
	runner          string
	programs, probe []string
}

var typeLanguages = map[string]typeLanguage{
	"typescript": {[]string{"--experimental-vm-modules", "--no-warnings"}, "runner.mjs", []string{"node"}, []string{"-e", "process.exit(Number(process.versions.node.split('.')[0]) < 22 ? 1 : 0)"}},
	"python":     {nil, "extract.py", []string{"python3", "python3.15", "python3.14", "python3.13", "python3.12", "python3.11"}, []string{"-I", "-c", "import sys; sys.exit(sys.version_info < (3, 11))"}},
}

// RunnerCommand is the interpreter arguments that run language's contract runner from dir, its tooling directory.
func RunnerCommand(language, dir string) []string {
	return append(slices.Clone(typeLanguages[language].flags), filepath.Join(dir, typeLanguages[language].runner))
}

func (l typeLanguage) localProgram(ctx context.Context) (string, error) {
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

// ContractFile is a server's committed contract document, beside its server.json: what
// holon types generate --contract prints for it. It stands in for running the server when a
// package the server imports is not installed.
const ContractFile = "holon-contract.json"

func unpackTooling() (string, func(), error) {
	root, err := os.MkdirTemp("", "holon-types-")
	if err != nil {
		return "", nil, err
	}
	dir := filepath.Join(root, "tooling")
	if err := tooling.Unpack(dir); err != nil {
		_ = os.RemoveAll(root)
		return "", nil, err
	}
	return dir, func() { _ = os.RemoveAll(root) }, nil
}

// extractSources obtains each non-Go path source's contract by running its server, or from its
// committed ContractFile when a package the server imports is not installed. With drift, a
// committed contract that differs from what the server answers is an error.
func extractSources(ctx context.Context, sources []*preparedSource, o Options, drift bool) error {
	var run []*preparedSource
	committed := map[*preparedSource]*Document{}
	for _, s := range sources {
		if s.language() == "go" || s.metadata.Schema != nil {
			continue
		}
		document, err := s.committedContract()
		if err != nil {
			return err
		}
		committed[s], run = document, append(run, s)
	}
	if len(run) == 0 {
		return nil
	}
	toolingDir, cleanup, err := unpackTooling()
	if err != nil {
		return err
	}
	defer cleanup()
	results, failures := make([]*Served, len(run)), make([]error, len(run))
	var group sync.WaitGroup
	for i, s := range run {
		group.Go(func() { results[i], failures[i] = runServer(ctx, toolingDir, s, o) })
	}
	group.Wait()
	for i, s := range run {
		document := committed[s]
		if failed, ok := errors.AsType[*RunnerError](failures[i]); ok {
			if name, diagnostic, missing := failed.missing(); missing {
				if document == nil {
					return fmt.Errorf("%s: %s is not installed; install the application's dependencies, or commit its contract (holon types generate --contract %s -o %s)\n%s", s.origin, name, s.origin, filepath.Join(s.origin, ContractFile), diagnostic)
				}
				s.metadata.Identity, s.metadata.Schema = document.Identity, document.Schema
				continue
			}
		}
		if failures[i] != nil {
			return failures[i]
		}
		if err := s.extract(results[i]); err != nil {
			return err
		}
		if drift && document != nil && len(Changes(document.Metadata, s.metadata))+len(Changes(s.metadata, document.Metadata)) != 0 {
			contract := filepath.Join(s.origin, ContractFile)
			return fmt.Errorf("%s is stale: the server answers a different contract; regenerate it with holon types generate --contract %s -o %s", contract, s.origin, contract)
		}
	}
	return nil
}

func (s *preparedSource) committedContract() (*Document, error) {
	path := filepath.Join(s.origin, ContractFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	document, err := ParseDocument(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if document.Schema == nil {
		return nil, fmt.Errorf("%s has no contract", path)
	}
	if s.metadata.Identity != (Identity{}) && document.Identity != s.metadata.Identity {
		return nil, fmt.Errorf("%s describes %s but server.json names %s", path, document.Identity, s.metadata.Identity)
	}
	return document, nil
}

func runServer(ctx context.Context, tooling string, s *preparedSource, o Options) (*Served, error) {
	language := s.language()
	extensions, _ := json.Marshal(clientExtensions)
	args := append([]string{s.origin, s.entry, string(extensions), string(emptyClients(language))}, runtimecontract.CatalogMethods...)
	var stdout bytes.Buffer
	var err error
	if o.Run != nil {
		err = o.Run(ctx, language, tooling, args, &stdout)
	} else {
		err = runLocal(ctx, tooling, language, args, &stdout, o.Env)
	}
	if failed, ok := errors.AsType[*RunnerError](err); ok && failed.Status == 2 {
		return nil, fmt.Errorf("%s: %s", s.origin, strings.TrimSpace(failed.Stderr))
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
		target = TargetTS
		files, _ := typeScriptSlot(target, Identity{"holon-contract", unversioned}, "", "", nil)
		name, text = typeScriptModule, string(files[typeScriptModule])
	}
	clients, _ := json.Marshal(map[string]string{path.Join(slots[target].directory, name): text})
	return clients
}

func runLocal(ctx context.Context, tooling, language string, args []string, stdout io.Writer, env []string) error {
	l := typeLanguages[language]
	run := func(program string) error {
		limited, cancel := context.WithTimeout(ctx, serverTimeout)
		defer cancel()
		command := exec.CommandContext(limited, program, slices.Concat(RunnerCommand(language, filepath.Join(tooling, language)), args)...)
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
		if own := pythonEnvironment(args[0]); own != "" && exec.CommandContext(ctx, own, l.probe...).Run() == nil {
			err := run(own)
			if failed, ok := errors.AsType[*RunnerError](err); !ok {
				return err
			} else if name, _, missing := failed.missing(); !missing || (name != "mcp" && name != "pydantic") {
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
