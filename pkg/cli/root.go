package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/cli/pkg/mcpregistry"
	"github.com/holon-sh/cli/pkg/scaffold"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/holon-sh/protocol"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v4"
	"golang.org/x/term"
)

const dependencyHelp = "Leverages sh.holon.requires in the publisher-provided metadata field (https://modelcontextprotocol.io/registry/faq#can-i-add-custom-metadata-when-publishing) to resolve dependencies, or the -s list for explicit dependencies.\n\n" +
	"In a directory with a holon.yaml, ./server.json, or ./*/server.json, runs for each app, as holon dev does once they start; a dependency named after another app in the project uses that app."

const generateExamples = `  # Generate for the current project
  holon types generate

  # Another project
  holon types generate ../checkout

  # Name the project's own server to call it from outside the browser too, as apps.orders
  holon types generate -s orders=./server

  # Explicit dependencies: a server directory, a server entry, an MCP registry server, a remote MCP server named docs
  holon types generate -s ../orders
  holon types generate -s ../orders/server.py
  holon types generate -s https://registry.modelcontextprotocol.io/v0.1/servers/io.github.upstash%2Fcontext7/versions/4.4.4
  holon types generate -s hf=https://huggingface.co/mcp

  # A remote MCP server that requires a token: DOCS_MCP_TOKEN is sent to it as a bearer token
  DOCS_MCP_TOKEN=... holon types generate -s docs=https://mcp.example.com/mcp

  # Print one server's contract, or commit it beside its server.json
  holon types generate --contract ../orders
  holon types generate --contract ../orders -o ../orders/holon-contract.json`

func ProjectFile(dir string) string {
	for _, name := range []string{"holon.yaml", "holon.yml"} {
		if p := filepath.Join(dir, name); func() bool { _, err := os.Lstat(p); return !errors.Is(err, os.ErrNotExist) }() {
			return p
		}
	}
	return ""
}

func clientDir(path string) (string, error) {
	path = cmp.Or(path, ".")
	dir, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", path)
	}
	return filepath.EvalSymlinks(dir)
}

func selectConsumers(cmd *cobra.Command, manifestFile string, servers []string, resolve, requireRuntime, allowInstalled bool) ([]typegen.Consumer, string, error) {
	var dir, file string
	if manifestFile != "" {
		if cmd.Flags().NArg() > 0 {
			return nil, "", errors.New("--file cannot be combined with DIR")
		}
		var err error
		if file, err = filepath.Abs(manifestFile); err != nil {
			return nil, "", err
		}
		if dir, err = clientDir(filepath.Dir(file)); err != nil {
			return nil, "", err
		}
	} else {
		var err error
		if dir, err = clientDir(cmd.Flags().Arg(0)); err != nil {
			return nil, "", err
		}
		file = ProjectFile(dir)
	}
	var apps []manifest.App
	var siblingPaths map[string]typegen.Path
	originFile := file
	if file != "" {
		data, err := clientutil.ReadRegularFile(file, "manifest", 0)
		if err != nil {
			return nil, "", fmt.Errorf("read manifest %s: %w", file, err)
		}
		project, err := manifest.Parse(data, file)
		if err != nil {
			return nil, "", err
		}
		apps = project.Apps
		if len(apps) == 0 {
			apps, err = manifest.DiscoverApps(dir)
			if err != nil {
				return nil, "", err
			}
			if len(apps) == 0 {
				c, err := consumer("", dir, nil, servers, resolve, requireRuntime, allowInstalled)
				if err != nil {
					if errors.Is(err, typegen.ErrNoRuntime) {
						return nil, "", fmt.Errorf("%s: no apps declared and no server.json or ./*/server.json found", file)
					}
					return nil, "", err
				}
				return []typegen.Consumer{c}, file, nil
			}
		}
	} else {
		discovered, err := manifest.DiscoverApps(dir)
		if err != nil {
			return nil, "", err
		}
		if len(discovered) == 0 {
			enc := enclosingProject(dir)
			if enc.Err != nil {
				return nil, "", enc.Err
			}
			c, err := consumer(enc.App, dir, enc.siblings, servers, resolve, requireRuntime, allowInstalled)
			return []typegen.Consumer{c}, enc.File, err
		}
		apps = discovered
		if len(apps) == 1 && isDir(apps[0].Path, dir) {
			enc := enclosingProject(dir)
			if enc.Err != nil {
				return nil, "", enc.Err
			}
			originFile, siblingPaths = enc.File, enc.siblings
			if enc.App != "" {
				apps[0].Name = enc.App
			}
		}
	}
	if len(servers) > 0 {
		local := slices.DeleteFunc(slices.Clone(apps), func(app manifest.App) bool { return app.Path == "" })
		if len(local) != 1 || !isDir(local[0].Path, dir) {
			return nil, "", errors.New("-s names one app's dependencies; pass that app's DIR")
		}
		c, err := consumer(local[0].Name, dir, nil, servers, resolve, requireRuntime, allowInstalled)
		return []typegen.Consumer{c}, originFile, err
	}
	label := cmp.Or(file, dir)
	paths := maps.Clone(siblingPaths)
	if paths == nil {
		paths = map[string]typegen.Path{}
	}
	for _, app := range apps {
		if app.Path != "" {
			p, err := clientDir(app.Path)
			if err != nil {
				return nil, "", fmt.Errorf("%s: %s: %w", label, app.Name, err)
			}
			paths[app.Name] = typegen.Path{Dir: p}
		}
	}
	var consumers []typegen.Consumer
	declared, seen := make([]protocol.App, 0, len(apps)), make(map[string]bool, len(apps))
	for _, app := range apps {
		var c *typegen.Consumer
		var d *mcpregistry.Descriptor
		var err error
		var validateDesc bool
		if app.Path != "" {
			c, d, err = appConsumer(app.Name, paths[app.Name].Dir, paths, resolve, allowInstalled)
			validateDesc = typegen.IsFile(filepath.Join(paths[app.Name].Dir, "server.json"))
		} else if app.Descriptor != "" {
			var raw []byte
			if raw, err = clientutil.ReadRegularFile(app.Descriptor, "server descriptor", mcpregistry.MaxDescriptorBytes); err == nil {
				d, err = mcpregistry.ParseLocalDescriptor(raw)
			}
			validateDesc = true
		}
		if err == nil && d != nil && validateDesc {
			err = d.ValidateLocal()
		}
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", app.Name, err)
		}
		a := protocol.App{Name: app.Name, Mount: app.Mount}
		if d != nil {
			d.Declare(&a.BuildRuntime)
		}
		declared, seen[app.Name] = append(declared, a), true
		if app.Path == "" {
			continue
		}
		switch {
		case c == nil && d != nil && d.Binding:
			return nil, "", fmt.Errorf("%s: %w", app.Name, typegen.ValidateBinding(nil))
		case c != nil && app.Name == "" && resolve:
			return nil, "", errors.New("consumer name is required")
		case c != nil:
			consumers = append(consumers, *c)
		}
	}
	local := declared
	for _, app := range slices.Clone(declared) {
		for _, name := range app.Requires {
			if !seen[name] {
				binding := false
				if p, ok := siblingPaths[name]; ok {
					if d, err := typegen.Descriptor(p.Dir); err == nil && d != nil {
						binding = d.Binding
					}
				}
				declared, seen[name] = append(declared, protocol.App{Name: name, BuildRuntime: protocol.BuildRuntime{Binding: binding}}), true
			}
		}
		for _, name := range app.Bindings {
			if !seen[name] {
				binding := true
				if p, ok := siblingPaths[name]; ok {
					if d, err := typegen.Descriptor(p.Dir); err == nil && d != nil {
						binding = d.Binding
					}
				}
				declared, seen[name] = append(declared, protocol.App{Name: name, BuildRuntime: protocol.BuildRuntime{Binding: binding}}), true
			}
		}
	}
	if problems := protocol.Dependencies(declared); len(problems) != 0 {
		return nil, "", errors.New(strings.Join(problems, "; "))
	}
	if err := protocol.ValidateAppMounts(local); err != nil {
		return nil, "", err
	}
	if len(consumers) == 0 && (resolve || requireRuntime || len(paths) > 0) {
		return nil, "", fmt.Errorf("%s: no path app declares a Holon SDK runtime or keeps an MCP server", label)
	}
	return consumers, originFile, nil
}

func isDir(path, dir string) bool {
	resolved, err := clientDir(path)
	return err == nil && resolved == dir
}

type EnclosingWorkspace struct {
	File     string
	Dir      string
	App      string
	Err      error
	siblings map[string]typegen.Path
}

func EnclosingProjectFile(dir string) string {
	return EnclosingProject(dir).File
}

func EnclosingProject(dir string) EnclosingWorkspace {
	resolved, err := clientDir(dir)
	if err != nil {
		return EnclosingWorkspace{}
	}
	return enclosingProject(resolved)
}

func hasGitBoundary(dir, parent string) bool {
	if _, err := os.Lstat(filepath.Join(dir, ".git")); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_, err := os.Lstat(filepath.Join(parent, ".git"))
	return err == nil
}

func enclosingProject(dir string) EnclosingWorkspace {
	seen := map[string]bool{}
	for root := filepath.Dir(dir); root != "" && root != dir; root = filepath.Dir(root) {
		seen[root] = true
		if file := ProjectFile(root); file != "" {
			data, err := clientutil.ReadRegularFile(file, "manifest", 0)
			if err != nil {
				return EnclosingWorkspace{File: file, Dir: root, Err: fmt.Errorf("read manifest %s: %w", file, err)}
			}
			project, err := manifest.Parse(data, file)
			if err != nil {
				return EnclosingWorkspace{File: file, Dir: root, Err: err}
			}
			apps := project.Apps
			if len(apps) == 0 {
				apps, err = manifest.DiscoverApps(root)
				if err != nil {
					return EnclosingWorkspace{File: file, Dir: root, Err: err}
				}
			}
			if idx := slices.IndexFunc(apps, func(app manifest.App) bool {
				return app.Path != "" && isDir(app.Path, dir)
			}); idx >= 0 {
				return EnclosingWorkspace{File: file, Dir: root, App: apps[idx].Name, siblings: siblingPathMap(apps, dir)}
			}
		}
		if root == filepath.Dir(root) {
			break
		}
	}
	if working, err := clientDir("."); err == nil {
		for root := working; root != ""; root = filepath.Dir(root) {
			if !seen[root] {
				if file := ProjectFile(root); file != "" {
					if data, err := clientutil.ReadRegularFile(file, "manifest", 0); err == nil {
						if project, err := manifest.Parse(data, file); err == nil {
							apps := project.Apps
							if len(apps) == 0 {
								apps, _ = manifest.DiscoverApps(root)
							}
							if idx := slices.IndexFunc(apps, func(app manifest.App) bool {
								return app.Path != "" && isDir(app.Path, dir)
							}); idx >= 0 {
								return EnclosingWorkspace{File: file, Dir: root, App: apps[idx].Name, siblings: siblingPathMap(apps, dir)}
							}
						}
					}
				}
			}
			if root == filepath.Dir(root) {
				break
			}
		}
	}
	parent := filepath.Dir(dir)
	if parent != dir && ProjectFile(parent) == "" && hasGitBoundary(dir, parent) {
		if _, err := os.Lstat(filepath.Join(parent, "server.json")); errors.Is(err, os.ErrNotExist) {
			if apps, err := manifest.DiscoverApps(parent); err == nil && len(apps) >= 1 {
				if idx := slices.IndexFunc(apps, func(app manifest.App) bool {
					return app.Path != "" && isDir(app.Path, dir)
				}); idx >= 0 {
					return EnclosingWorkspace{Dir: parent, App: apps[idx].Name, siblings: siblingPathMap(apps, dir)}
				}
			}
		}
	}
	return EnclosingWorkspace{}
}

func siblingPathMap(apps []manifest.App, self string) map[string]typegen.Path {
	paths := make(map[string]typegen.Path, len(apps))
	for _, app := range apps {
		if app.Path == "" || isDir(app.Path, self) {
			continue
		}
		if p, err := clientDir(app.Path); err == nil {
			paths[app.Name] = typegen.Path{Dir: p}
		}
	}
	return paths
}

func isContractOnlyDir(p string) bool {
	info, err := os.Stat(p)
	if err != nil || !info.IsDir() || !typegen.IsFile(filepath.Join(p, typegen.ContractFile)) {
		return false
	}
	entry, err := typegen.SourceEntry(p)
	return err == nil && entry == ""
}

func consumer(name, dir string, paths map[string]typegen.Path, servers []string, resolve, requireRuntime, allowInstalled bool) (typegen.Consumer, error) {
	name = cmp.Or(name, filepath.Base(dir))
	c, d, err := appConsumer(name, dir, paths, resolve && len(servers) == 0, allowInstalled)
	switch {
	case c == nil && err == nil && d != nil && d.Binding:
		return typegen.Consumer{}, fmt.Errorf("%s: %w", name, typegen.ValidateBinding(nil))
	case c == nil && err == nil, c != nil && requireRuntime && len(c.Targets) == 0:
		return typegen.Consumer{}, fmt.Errorf("%s %w", dir, typegen.ErrNoRuntime)
	case c != nil && err != nil:
		return typegen.Consumer{}, fmt.Errorf("%s: %w", c.Name, err)
	case err != nil:
		return typegen.Consumer{}, err
	}
	named := false
	for _, arg := range servers {
		source, err := typegen.ParseSource(arg)
		path, isPath := source.Server.(typegen.Path)
		own := isPath && clientutil.PathInside(path.Dir, dir) && !isContractOnlyDir(path.Dir)
		switch {
		case err != nil && source.Server == nil:
			return typegen.Consumer{}, fmt.Errorf("%s: %w", arg, err)
		case err != nil && own:
			return typegen.Consumer{}, fmt.Errorf("%s: %w", c.Name, err)
		case err != nil:
			return typegen.Consumer{}, fmt.Errorf("%s: %s: %w", c.Name, source.Server, err)
		case !own:
			c.Sources = append(c.Sources, source)
		case named:
			return typegen.Consumer{}, fmt.Errorf("%s: a project has one own server", arg)
		default:
			c.Server, c.Alias, named = path, source.Alias, true
		}
	}
	return *c, nil
}

func descriptorRoots(dir string) []string {
	if info, err := os.Stat(filepath.Join(dir, "server")); err == nil && info.IsDir() {
		return []string{dir, filepath.Join(dir, "server")}
	}
	return []string{dir}
}

func appConsumer(name, dir string, paths map[string]typegen.Path, resolve, allowInstalled bool) (*typegen.Consumer, *mcpregistry.Descriptor, error) {
	c, err := typegen.AppConsumer(name, dir)
	if err != nil {
		return nil, nil, err
	}
	roots := descriptorRoots(dir)
	if c != nil && c.Server.Dir == dir {
		roots = []string{dir}
	}
	var desc *mcpregistry.Descriptor
	for _, root := range roots {
		d, err := typegen.Descriptor(root)
		if err != nil {
			return nil, nil, err
		}
		if d == nil {
			continue
		}
		desc = cmp.Or(desc, d)
		if c == nil || !resolve || root != dir && root != c.Server.Dir {
			continue
		}
		for _, alias := range slices.Sorted(maps.Keys(d.Requires)) {
			source, err := typegen.RequiredSource(alias, d.Requires[alias], paths[alias])
			if errors.Is(err, typegen.ErrNoServer) && allowInstalled {
				source, err = typegen.Source{Alias: alias, Server: typegen.Installed(alias)}, nil
			}
			if err != nil {
				if source.Server != nil {
					err = fmt.Errorf("%s: %w", source.Server, err)
				}
				return c, desc, err
			}
			c.Sources = append(c.Sources, source)
		}
	}
	return c, desc, nil
}

func checkTypes(cmd *cobra.Command, c typegen.Consumer) error {
	if len(c.Targets) == 0 {
		return nil
	}
	return typegen.Check(cmd.Context(), c, typegen.Options{Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()})
}

func checkTools(cmd *cobra.Command, c typegen.Consumer) error {
	if c.Server.Dir == "" {
		for _, root := range descriptorRoots(c.Dir) {
			if d, err := typegen.Descriptor(root); err != nil {
				return fmt.Errorf("%s: %w", c.Name, err)
			} else if d != nil {
				if d.Binding {
					return fmt.Errorf("%s: %w", c.Name, typegen.ValidateBinding(nil))
				}
				return nil
			}
		}
		return nil
	}
	findings, err := typegen.Findings(cmd.Context(), c.Server, typegen.Options{Stderr: cmd.ErrOrStderr()})
	if err != nil {
		return fmt.Errorf("%s: %w", c.Name, err)
	}
	for _, finding := range findings {
		fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", c.Name, finding.Message)
	}
	return nil
}

func newCheck(short, long, example string, requireRuntime bool, checks ...func(*cobra.Command, typegen.Consumer) error) *cobra.Command {
	var manifestFile string
	cmd := &cobra.Command{
		Use: "check [DIR]", Short: short, Long: long + "\n\nIn a directory with a holon.yaml, ./server.json, or ./*/server.json, checks each app.",
		Example: example, Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, _ []string) error {
			consumers, _, err := selectConsumers(cmd, manifestFile, nil, false, requireRuntime, false)
			if err != nil {
				return err
			}
			for _, c := range consumers {
				for _, check := range checks {
					if err := check(cmd, c); err != nil {
						return err
					}
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&manifestFile, "file", "f", "", "App manifest file (default holon.yaml or holon.yml)")
	return cmd
}

func NewCommand(version string, signIn typegen.SignIn, contracts ...func(string) typegen.AppContract) *cobra.Command {
	var resolveApp func(string) typegen.AppContract
	if len(contracts) > 0 {
		resolveApp = contracts[0]
	}
	root := &cobra.Command{Use: "holon", Short: "MCP developer client", Version: version, SilenceUsage: true, SilenceErrors: true}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetVersionTemplate("holon {{.Version}}\n")
	check := newCheck("Check the project's MCP tools and its calls to MCP servers",
		"Check the tools the project's own MCP server lists with flong, print flong's findings in them, and type-check the project's calls "+
			"to the MCP servers it requires, as holon types check does. holon dev does the same on every change.",
		"  # Check the current project\n  holon check", false, checkTools, checkTypes)
	root.AddCommand(newInit(), newTypes(resolveApp), check, newList(signIn), newCall(signIn))
	return root
}

func newTypes(resolveApp func(string) typegen.AppContract) *cobra.Command {
	types := &cobra.Command{Use: "types", Short: "Generate and check typed MCP clients and print MCP contracts", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	var verbose bool
	var contract, output string
	var servers []string
	generate := &cobra.Command{
		Use: "generate [DIR]", Short: "Generate typed clients for MCP servers", Long: "Generate typed clients for MCP servers.\n\n" + dependencyHelp,
		Example: generateExamples, Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("contract") {
				if len(args) > 0 || len(servers) > 0 {
					return errors.New("--contract takes one SERVER and nothing else")
				}
				source, err := typegen.ParseSource(contract)
				var document *typegen.Document
				if err == nil {
					document, err = typegen.ResolveDocument(cmd.Context(), source, typegen.Options{Stderr: cmd.ErrOrStderr()})
				}
				var buf bytes.Buffer
				if err == nil {
					err = writeJSON(&buf, document.Metadata)
				}
				if err != nil {
					return err
				}
				if output != "" {
					return os.WriteFile(output, buf.Bytes(), 0o644)
				}
				_, err = cmd.OutOrStdout().Write(buf.Bytes())
				return err
			}
			if output != "" {
				return errors.New("--output writes a --contract document")
			}
			progress := io.Discard
			if verbose {
				progress = cmd.ErrOrStderr()
			}
			consumers, manifestFile, err := selectConsumers(cmd, "", servers, true, true, resolveApp != nil)
			if err != nil {
				return err
			}
			var appContract typegen.AppContract
			if resolveApp != nil {
				appContract = resolveApp(manifestFile)
			}
			return typegen.Generate(cmd.Context(), consumers, typegen.Options{Stdout: progress, Stderr: cmd.ErrOrStderr(), AppContract: appContract})
		},
	}
	generate.Flags().StringVar(&contract, "contract", "", "Print one server's MCP contract instead of generating")
	generate.Flags().StringVarP(&output, "output", "o", "", "Write the --contract document to FILE, such as holon-contract.json")
	generate.Flags().StringArrayVarP(&servers, "server", "s", nil, "A dependency, [ALIAS=]PATH or URL, paths relative to the working directory")
	generate.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show generation details")
	types.AddCommand(generate, newCheck("Type-check the project's calls to MCP servers",
		"Type-check the project's calls to the MCP servers it requires, using the clients that holon types generate or holon dev wrote. "+
			"It reads only: no network, no installs, no writes, so it runs beside holon dev, which holds the clients' lock.",
		"  # Type-check the current project\n  holon types check\n\n  # After changing its dependencies, generate the clients first\n  holon types generate && holon types check", true, checkTypes))
	return types
}

func newInit() *cobra.Command {
	var language, name string
	cmd := &cobra.Command{
		Use: "init [DIR]", Short: "Create an app: an MCP server and the view it serves",
		Long:    "Create an app in DIR, or the working directory: an MCP server in Go, Python or TypeScript, and a\nview it serves as an MCP App and as a page. The app is named after DIR.\n\nIn an empty or absent DIR, holon init writes a new project.\n\nholon init installs the dependencies and generates the clients. For Python and TypeScript apps, if an\nexisting holon.yaml declares an apps list, holon init adds the app there. Go apps include a Dockerfile\nand ship as image: entries in holon.yaml.",
		Example: "  # A Go app in ./orders\n  holon init orders --lang go\n\n  # A Python app in ./orders\n  holon init orders --lang py\n\n  # A TypeScript app in the working directory, with its MCP server name\n  holon init --lang ts --name io.github.acme/orders\n\n  # Add an app to the Python project in the working directory\n  holon init",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runInit(cmd, cmp.Or(cmd.Flags().Arg(0), "."), language, name)
		},
	}
	cmd.Flags().StringVar(&language, "lang", "", "The server's language: go, py or ts; detected in an existing project")
	cmd.Flags().StringVar(&name, "name", "", "The MCP server name (default com.example/APP)")
	return cmd
}

func runInit(cmd *cobra.Command, dirArg, language, name string) error {
	dir, err := filepath.Abs(dirArg)
	if err != nil {
		return err
	}
	app := scaffold.AppName(dir)
	if !protocol.ValidAppName(app) {
		return fmt.Errorf("%s cannot name an app: name the directory with a lowercase DNS label, such as orders", filepath.Base(dir))
	}
	languages, existing, err := scaffold.Detect(dir)
	if err != nil {
		return err
	}
	var ask func(string, string) (string, error)
	if in, ok := cmd.InOrStdin().(*os.File); ok && term.IsTerminal(int(in.Fd())) {
		reader := bufio.NewReader(in)
		ask = func(question, fallback string) (string, error) {
			if fallback != "" {
				question += " (" + fallback + ")"
			}
			fmt.Fprint(cmd.ErrOrStderr(), question+": ")
			line, err := reader.ReadString('\n')
			if err != nil && line == "" {
				return "", err
			}
			return cmp.Or(strings.TrimSpace(line), fallback), nil
		}
	}
	switch {
	case language != "":
	case existing && len(languages) == 0:
		return fmt.Errorf("%s has no go.mod, pyproject.toml or package.json: holon init adds an app to a Go, Python or Node.js project, or creates one in an empty directory", dirArg)
	case existing && len(languages) == 1:
		language = languages[0]
	case ask == nil:
		return fmt.Errorf("--lang is required: %s", strings.Join(languages, " or "))
	default:
		if language, err = ask("Language ("+strings.Join(languages, ", ")+")", ""); err != nil {
			return err
		}
	}
	if !slices.Contains(scaffold.Languages, language) {
		return fmt.Errorf("--lang %q: use go, py or ts", language)
	}
	if name == "" {
		name = "com.example/" + app
		if ask != nil {
			if name, err = ask("MCP server name", name); err != nil {
				return err
			}
		}
	}
	if !typegen.ValidServerName(name) || typegen.ServerKey(name) == "" {
		return fmt.Errorf("%s is not an MCP server name such as io.github.acme/%s", name, app)
	}
	if tool := map[string]string{typegen.TargetGo: "go", typegen.TargetPy: "uv"}[language]; tool != "" {
		if _, err := exec.LookPath(tool); err != nil {
			return fmt.Errorf("a %s app needs %s; install it and run holon init again", language, tool)
		}
	}
	project := scaffold.Project{Dir: dir, Language: language, Name: name, CLIVersion: cmd.Root().Version}
	if err := project.Check(); err != nil {
		return err
	}
	manifestPath, appPath := ProjectFile(dir), "."
	if relative, file := scaffold.Relative(dir), ProjectFile("."); relative != dir && file != "" {
		manifestPath, appPath = file, filepath.ToSlash(relative)
	}
	var manifestData []byte
	if language != typegen.TargetGo && manifestPath != "" {
		manifestData, err = addApp(manifestPath, app, appPath)
	}
	var created, changed, notes []string
	if err == nil {
		created, changed, notes, err = project.Write()
	}
	if err != nil {
		return err
	}
	stderr := cmd.ErrOrStderr()
	fmt.Fprintf(stderr, "%s: wrote %s\n", app, strings.Join(created, ", "))
	if len(changed) > 0 {
		fmt.Fprintf(stderr, "%s: updated %s\n", app, strings.Join(changed, ", "))
	}
	if manifestData != nil {
		if err := os.WriteFile(manifestPath, manifestData, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "%s: added to %s\n", app, scaffold.Relative(manifestPath))
	}
	err = func() error {
		var commands [][]string
		switch language {
		case typegen.TargetGo:
			commands = append(commands, []string{"go", "get", typegen.GoRuntimeModule + "@latest"})
		case typegen.TargetPy:
			dependencies, dev := project.PythonRequirements()
			commands = append(commands, append([]string{"uv", "add", "--frozen"}, dependencies...),
				append([]string{"uv", "add", "--frozen", "--dev"}, dev...), []string{"uv", "lock"})
		}
		if err := commandenv.RunEach(cmd.Context(), dir, app, commands, nil, stderr); err != nil {
			return err
		}
		options := typegen.Options{Stdout: io.Discard, Stderr: stderr}
		steps, err := typegen.Install(cmd.Context(), dir, options)
		if err == nil && language == typegen.TargetGo {
			err = commandenv.RunEach(cmd.Context(), dir, app, append(steps, []string{"go", "mod", "tidy"}), nil, stderr)
		}
		var c typegen.Consumer
		if err == nil {
			c, err = consumer(app, dir, nil, nil, true, true, false)
		}
		if err != nil {
			return err
		}
		return typegen.Generate(cmd.Context(), []typegen.Consumer{c}, options)
	}()
	if err != nil {
		return fmt.Errorf("%w\nthe app is written; run holon types generate in %s once that is fixed", err, dirArg)
	}
	for _, note := range notes {
		fmt.Fprintf(stderr, "%s: %s\n", app, note)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Next:")
	if language == typegen.TargetGo {
		manifestName := "holon.yaml"
		if manifestPath != "" {
			manifestName = filepath.Base(manifestPath)
		}
		if appPath == "." {
			if dirArg != "." {
				fmt.Fprintf(out, "  cd %s\n", dirArg)
			}
			fmt.Fprintf(out, "  docker build -t <registry>/%s .\n", app)
			fmt.Fprintf(out, "  docker push <registry>/%s\n", app)
			fmt.Fprintf(out, "  # Add the pushed image digest to %s:\n", manifestName)
			fmt.Fprintf(out, "  #   apps:\n  #     - name: %s\n  #       image: <registry>/%s@sha256:<digest>\n  #       descriptor: server.json\n", app, app)
			fmt.Fprintln(out, "  holon dev")
		} else {
			fmt.Fprintf(out, "  docker build -t <registry>/%s %s\n", app, appPath)
			fmt.Fprintf(out, "  docker push <registry>/%s\n", app)
			fmt.Fprintf(out, "  # Add the pushed image digest to %s:\n", scaffold.Relative(manifestPath))
			fmt.Fprintf(out, "  #   - name: %s\n  #     image: <registry>/%s@sha256:<digest>\n  #     descriptor: %s\n", app, app, path.Join(appPath, "server.json"))
			fmt.Fprintf(out, "  holon dev %s\n", app)
		}
		return nil
	}
	if appPath == "." {
		if dirArg != "." {
			fmt.Fprintf(out, "  cd %s\n", dirArg)
		}
		fmt.Fprintln(out, "  holon dev")
	} else if manifestData != nil {
		fmt.Fprintf(out, "  holon dev %s\n", app)
	} else if discovered, err := manifest.DiscoverApps("."); err == nil && slices.ContainsFunc(discovered, func(a manifest.App) bool {
		return a.Name == app && isDir(a.Path, dir)
	}) {
		fmt.Fprintf(out, "  holon dev %s\n", app)
	} else {
		fmt.Fprintf(out, "  holon dev %s=%s\n", app, appPath)
	}
	return nil
}

func addApp(file, app, path string) ([]byte, error) {
	item := manifest.App{Name: app, Path: path}
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var doc, extra yaml.Node
	var project manifest.Spec
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err = dec.Decode(&doc); errors.Is(err, io.EOF) {
		err = nil
	} else if err == nil {
		err = doc.Decode(&project)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	singleDoc := errors.Is(dec.Decode(&extra), io.EOF)
	if len(project.Apps) == 0 && singleDoc {
		return nil, nil
	}
	if slices.ContainsFunc(project.Apps, func(a manifest.App) bool { return a.Name == app }) {
		return nil, fmt.Errorf("%s already has an app named %s", file, app)
	}
	if singleDoc && len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		entries := doc.Content[0].Content
		for i := 0; i+1 < len(entries); i += 2 {
			if entries[i].Value == "apps" && entries[i+1].Kind == yaml.SequenceNode {
				var node yaml.Node
				_ = node.Encode(item)
				entries[i+1].Content = append(entries[i+1].Content, &node)
				return yaml.Dump(&doc, yaml.WithIndent(2), yaml.WithCompactSeqIndent(false))
			}
		}
	}
	return nil, fmt.Errorf("could not add %s to the apps list in %s; add it there:\n  - name: %s\n    path: %q\n", app, file, app, path)
}
