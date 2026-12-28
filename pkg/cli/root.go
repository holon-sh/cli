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
	"github.com/holon-sh/protocol/hookartifact"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v4"
	"golang.org/x/term"
)

const dependencyHelp = "Leverages sh.holon.requires in the publisher-provided metadata field (https://modelcontextprotocol.io/registry/faq#can-i-add-custom-metadata-when-publishing) to resolve dependencies, or the -s list for explicit dependencies.\n\n" +
	"In a project, runs for each app that holon dev finds, as holon dev does once they start; a dependency named after another app in the project uses that app."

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

  # Print one server's contract, or commit it beside its server
  holon types generate --contract ../orders
  holon types generate --contract ../orders -o ../orders/holon-contract.json

  # Give an image the contract of the server it runs, so that others generate clients from the registry entry that names
  # it. A running server's contract takes that entry's name and version from ./server.json where there is one
  holon types generate --contract http://localhost:3000/mcp --image ghcr.io/acme/orders@sha256:...`

func ProjectFile(dir string) string {
	for _, name := range []string{"holon.yaml", "holon.yml"} {
		p := filepath.Join(dir, name)
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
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

func selectConsumers(cmd *cobra.Command, manifestFile string, servers []string, requireRuntime, allowInstalled bool) ([]typegen.Consumer, string, error) {
	var dir, file string
	var err error
	if manifestFile != "" {
		if cmd.Flags().NArg() > 0 {
			return nil, "", errors.New("--file cannot be combined with DIR")
		}
		if file, err = filepath.Abs(manifestFile); err == nil {
			dir, err = clientDir(filepath.Dir(file))
		}
	} else if dir, err = clientDir(cmd.Flags().Arg(0)); err == nil {
		file = ProjectFile(dir)
	}
	if err != nil {
		return nil, "", err
	}
	apps, found, err := projectApps(file, dir)
	if err != nil && len(servers) == 0 {
		return nil, "", err
	}
	project := newWorkspace(file, "", dir, apps, nil)
	if file == "" && (len(servers) > 0 || len(apps) == 0 || project.App != "") {
		name := project.App
		if project = enclosingProject(dir); project.Err != nil && len(servers) == 0 {
			return nil, "", project.Err
		}
		project.App = cmp.Or(project.App, name)
	}
	var consumers []typegen.Consumer
	switch {
	case len(servers) > 0:
		c, err := consumer(project.App, dir, nil, servers, requireRuntime, allowInstalled)
		if errors.Is(err, typegen.ErrNoRuntime) {
			err = fmt.Errorf("%w; -s names one app's dependencies, so pass that app's DIR", err)
		}
		return []typegen.Consumer{c}, project.File, err
	case !found:
	case project.App != "" && len(apps) == 1:
		apps[0].Name = project.App
	default:
		c, err := consumer(project.App, dir, project.siblings, nil, requireRuntime || len(apps) > 0, allowInstalled)
		switch {
		case err == nil && len(apps) == 0:
			return []typegen.Consumer{c}, project.File, nil
		case err == nil:
			if typegen.IsFile(filepath.Join(dir, "tsconfig.json")) {
				consumers = append(consumers, c)
			}
		case !errors.Is(err, typegen.ErrNoRuntime), len(apps) == 0 && file == "":
			return nil, "", err
		case len(apps) == 0:
			return nil, "", fmt.Errorf("%s: %w", file, manifest.ErrNoApps)
		}
	}
	label, paths := cmp.Or(file, dir), map[string]typegen.Path{}
	maps.Copy(paths, project.siblings)
	for _, app := range apps {
		if app.Path != "" {
			p, err := clientDir(app.Path)
			if err != nil {
				return nil, "", fmt.Errorf("%s: %s: %w", label, app.Name, err)
			}
			paths[app.Name] = typegen.Path{Dir: p}
		}
	}
	declared, seen := make([]protocol.App, 0, len(apps)), make(map[string]bool, len(apps))
	for _, app := range apps {
		var c *typegen.Consumer
		var d *mcpregistry.Descriptor
		var err error
		var validateDesc bool
		if app.Path != "" {
			c, d, err = appConsumer(app.Name, paths[app.Name].Dir, paths, true, allowInstalled)
			validateDesc = typegen.IsFile(filepath.Join(paths[app.Name].Dir, "server.json"))
		} else if app.Descriptor != "" {
			d, err = mcpregistry.ReadDescriptor(app.Descriptor)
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
		case c != nil:
			consumers = append(consumers, *c)
		}
	}
	local := declared
	for _, app := range local {
		for _, name := range slices.Concat(app.Requires, app.Bindings) {
			if seen[name] {
				continue
			}
			binding := !slices.Contains(app.Requires, name)
			if p, ok := project.siblings[name]; ok {
				if d, err := typegen.Descriptor(p.Dir); err == nil && d != nil {
					binding = d.Binding
				}
			}
			declared, seen[name] = append(declared, protocol.App{Name: name, BuildRuntime: protocol.BuildRuntime{Binding: binding}}), true
		}
	}
	if problems := protocol.Dependencies(declared); len(problems) != 0 {
		return nil, "", errors.New(strings.Join(problems, "; "))
	}
	if err := protocol.ValidateAppMounts(local); err != nil {
		return nil, "", err
	}
	if len(consumers) == 0 && (requireRuntime || len(paths) > 0) {
		return nil, "", fmt.Errorf("%s: no path app declares a Holon SDK runtime or keeps an MCP server", label)
	}
	return consumers, project.File, nil
}

type EnclosingWorkspace struct {
	File     string
	Dir      string
	App      string
	Err      error
	siblings map[string]typegen.Path
}

func EnclosingProject(dir string) EnclosingWorkspace {
	resolved, err := clientDir(dir)
	if err != nil {
		return EnclosingWorkspace{}
	}
	return enclosingProject(resolved)
}

func enclosingProject(dir string) EnclosingWorkspace {
	parent, roots := filepath.Dir(dir), ancestors(filepath.Dir(dir))
	if working, err := clientDir("."); err == nil {
		roots = append(roots, ancestors(working)...)
	}
	for _, root := range roots {
		if file := ProjectFile(root); file != "" {
			if ws := workspaceAt(file, root, dir); ws.App != "" || ws.Err != nil && clientutil.PathInside(dir, root) {
				return ws
			}
		}
	}
	if root := typegen.CheckoutRoot(dir); ProjectFile(parent) == "" && root != "" && root == typegen.CheckoutRoot(parent) {
		if ws := workspaceAt("", parent, dir); ws.App != "" {
			return ws
		}
	}
	return EnclosingWorkspace{}
}

func ancestors(dir string) []string {
	dirs := []string{dir}
	for ; filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		dirs = append(dirs, filepath.Dir(dir))
	}
	return dirs
}

func newWorkspace(file, root, dir string, apps []manifest.App, err error) EnclosingWorkspace {
	ws := EnclosingWorkspace{File: file, Dir: root, Err: err, siblings: make(map[string]typegen.Path, len(apps))}
	for _, app := range apps {
		if app.Path == "" {
			continue
		}
		if p, err := clientDir(app.Path); err != nil {
			continue
		} else if p == dir {
			ws.App = cmp.Or(ws.App, app.Name)
		} else {
			ws.siblings[app.Name] = typegen.Path{Dir: p}
		}
	}
	return ws
}

func workspaceAt(file, root, dir string) EnclosingWorkspace {
	apps, _, err := projectApps(file, root)
	return newWorkspace(file, root, dir, apps, err)
}

func projectApps(file, dir string) (apps []manifest.App, found bool, err error) {
	if file != "" {
		project, err := manifest.Read(file)
		if err != nil || len(project.Apps) > 0 {
			return project.Apps, false, err
		}
	}
	apps, err = manifest.DiscoverApps(dir)
	return apps, true, err
}

func consumer(name, dir string, paths map[string]typegen.Path, servers []string, requireRuntime, allowInstalled bool) (typegen.Consumer, error) {
	name = cmp.Or(name, filepath.Base(dir))
	c, d, err := appConsumer(name, dir, paths, len(servers) == 0, allowInstalled)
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
		own := isPath && clientutil.PathInside(path.Dir, dir) && !typegen.ContractOnly(path.Dir)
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
	if _, err := hookartifact.Discover(os.DirFS(c.Dir)); err != nil {
		return fmt.Errorf("%s: %w", c.Name, err)
	}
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

type appResolver func(manifestFile string) (typegen.AppContract, func())

func generateClients(cmd *cobra.Command, manifestFile string, servers []string, requireRuntime, keepManaged bool, resolveApp appResolver, progress io.Writer) ([]typegen.Consumer, error) {
	consumers, project, err := selectConsumers(cmd, manifestFile, servers, requireRuntime, resolveApp != nil)
	if err != nil {
		return nil, err
	}
	var appContract typegen.AppContract
	if resolveApp != nil {
		var closeClient func()
		appContract, closeClient = resolveApp(project)
		defer closeClient()
	}
	declared := slices.DeleteFunc(slices.Clone(consumers), func(c typegen.Consumer) bool {
		// Only -s says which servers this app calls, so without it the app's clients stay as they are.
		return len(c.Sources) == 0 && c.Server.Dir == "" && !typegen.IsFile(filepath.Join(c.Dir, "server.json")) || keepManaged && typegen.Managed(c)
	})
	return consumers, typegen.Generate(cmd.Context(), declared, typegen.Options{Stdout: progress, Stderr: cmd.ErrOrStderr(), AppContract: appContract})
}

func newCheck(short, long, example string, requireRuntime bool, resolveApp appResolver, checks ...func(*cobra.Command, typegen.Consumer) error) *cobra.Command {
	var manifestFile string
	var servers []string
	cmd := &cobra.Command{
		Use: "check [DIR]", Short: short, Long: long + " It generates the clients first, unless holon dev keeps them current.\n\nIn a project, checks each app that holon dev finds.",
		Example: example, Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, _ []string) error {
			consumers, err := generateClients(cmd, manifestFile, servers, requireRuntime, true, resolveApp, io.Discard)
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
	serverFlag(cmd, &servers)
	return cmd
}

func serverFlag(cmd *cobra.Command, servers *[]string) {
	cmd.Flags().StringArrayVarP(servers, "server", "s", nil, "A dependency, [ALIAS=]PATH or URL, paths relative to the working directory")
}

func NewCommand(version string, signIn typegen.SignIn, resolveApp appResolver) *cobra.Command {
	root := &cobra.Command{Use: "holon", Short: "MCP developer client", Version: version, SilenceUsage: true, SilenceErrors: true}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetVersionTemplate("holon {{.Version}}\n")
	check := newCheck("Check the project's MCP tools and its calls to MCP servers",
		"Check the tools the project's own MCP server lists with flong, print flong's findings in them, and type-check the project's calls "+
			"to the MCP servers it requires, as holon types check does. holon dev does the same on every change.",
		"  # Check the current project\n  holon check", false, resolveApp, checkTools, checkTypes)
	root.AddCommand(newInit(), newTypes(resolveApp), check, newList(signIn), newCall(signIn))
	return root
}

func newTypes(resolveApp appResolver) *cobra.Command {
	types := &cobra.Command{Use: "types", Short: "Generate and check typed MCP clients and print MCP contracts", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	var verbose bool
	var contract, output, image string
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
				options, toImage := typegen.Options{Stderr: cmd.ErrOrStderr()}, cmd.Flags().Changed("image")
				if err == nil && toImage {
					// The registry entry that names the image is published from the server.json here.
					var published *mcpregistry.Descriptor
					if published, err = typegen.Descriptor("."); published != nil {
						options.Identity = &typegen.Identity{Name: published.Name, Version: published.Version}
					}
				}
				var document *typegen.Document
				if err == nil {
					document, err = typegen.ResolveDocument(cmd.Context(), source, options)
				}
				if err == nil && toImage {
					if image, err = typegen.AddDocument(cmd.Context(), image, document, nil); err == nil {
						_, err = fmt.Fprintln(cmd.OutOrStdout(), image)
					}
					return err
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
			if output != "" || image != "" {
				return errors.New("--output and --image take a --contract document")
			}
			progress := io.Discard
			if verbose {
				progress = cmd.ErrOrStderr()
			}
			_, err := generateClients(cmd, "", servers, true, false, resolveApp, progress)
			return err
		},
	}
	generate.Flags().StringVar(&contract, "contract", "", "Print one server's MCP contract instead of generating")
	generate.Flags().StringVarP(&output, "output", "o", "", "Write the --contract document to FILE, such as holon-contract.json")
	generate.Flags().StringVar(&image, "image", "", "Give IMAGE, which docker built and pushed, the --contract document, and print the image that has it")
	generate.MarkFlagsMutuallyExclusive("output", "image")
	serverFlag(generate, &servers)
	generate.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show generation details")
	types.AddCommand(generate, newCheck("Type-check the project's calls to MCP servers",
		"Type-check the project's calls to the MCP servers it requires, using their generated clients.",
		"  # Type-check the current project\n  holon types check", true, resolveApp, checkTypes))
	return types
}

func newInit() *cobra.Command {
	var language, name string
	cmd := &cobra.Command{
		Use: "init [DIR]", Short: "Create an app: an MCP server and the view it serves",
		Long:    "Create an app in DIR, or the working directory: an MCP server in Go, Python or TypeScript, and a\nview it serves as an MCP App and as a page. The app is named after DIR.\n\nIn an empty or absent DIR, holon init writes a new project.\n\nholon init installs the dependencies and generates the clients. If an existing holon.yaml declares an\napps list, holon init adds the app there.",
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
	project := scaffold.Project{Dir: dir, Language: language, Name: name}
	if err := project.Check(); err != nil {
		return err
	}
	manifestPath, appPath := ProjectFile(dir), "."
	if relative, file := scaffold.Relative(dir), ProjectFile("."); relative != dir && file != "" {
		manifestPath, appPath = file, filepath.ToSlash(relative)
	}
	var manifestData []byte
	if manifestPath != "" {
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
		if current, _ := os.ReadFile(manifestPath); !bytes.Equal(current, manifestData) {
			if err := os.WriteFile(manifestPath, manifestData, 0o644); err != nil {
				return err
			}
		}
		fmt.Fprintf(stderr, "%s: listed in %s\n", app, scaffold.Relative(manifestPath))
	}
	var commands [][]string
	switch language {
	case typegen.TargetGo:
		commands = [][]string{{"go", "get", typegen.GoRuntimeModule + "@latest"}, {"go", "mod", "tidy"}}
	case typegen.TargetPy:
		commands = [][]string{
			{"uv", "add", "--frozen", typegen.PythonRuntime + ">=0.0.1.dev127"},
			{"uv", "add", "--frozen", "--dev", "holon-types"},
			{"uv", "lock"},
		}
	}
	options := typegen.Options{Stdout: io.Discard, Stderr: stderr}
	var c typegen.Consumer
	if err = commandenv.RunEach(cmd.Context(), dir, app, commands, nil, stderr); err == nil {
		err = typegen.Install(cmd.Context(), dir, options)
	}
	if err == nil {
		c, err = consumer(app, dir, nil, nil, true, false)
	}
	if err == nil {
		err = typegen.Generate(cmd.Context(), []typegen.Consumer{c}, options)
	}
	if err != nil {
		return fmt.Errorf("%w\nthe app is written; run holon types generate in %s once that is fixed", err, dirArg)
	}
	for _, note := range notes {
		fmt.Fprintf(stderr, "%s: %s\n", app, note)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Next:")
	if appPath == "." {
		if dirArg != "." {
			fmt.Fprintf(out, "  cd %s\n", dirArg)
		}
		fmt.Fprintln(out, "  holon dev")
	} else if discovered, err := manifest.DiscoverApps("."); manifestData != nil || err == nil && slices.ContainsFunc(discovered, func(a manifest.App) bool {
		if a.Name != app {
			return false
		}
		got, gErr := clientDir(a.Path)
		want, wErr := clientDir(dir)
		return gErr == nil && wErr == nil && got == want
	}) {
		fmt.Fprintf(out, "  holon dev %s\n", app)
	} else {
		fmt.Fprintf(out, "  holon dev %s=%s\n", app, appPath)
	}
	return nil
}

// addApp returns file's content with app listed in its apps, or nil if file declares no apps. An empty list beside an
// origin stays empty: holon then runs the apps it finds in the folders, which a first entry would hide.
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
	if i := slices.IndexFunc(project.Apps, func(a manifest.App) bool { return a.Name == app }); i >= 0 {
		if declared := project.Apps[i].Path; declared != "" && filepath.Clean(declared) == filepath.Clean(path) {
			return data, nil
		}
		return nil, fmt.Errorf("%s already has an app named %s", file, app)
	}
	singleDoc := errors.Is(dec.Decode(&extra), io.EOF)
	if singleDoc && len(project.Apps) == 0 && project.Origin != "" {
		return nil, nil
	}
	if singleDoc && len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		entries := doc.Content[0].Content
		for i := 0; i+1 < len(entries); i += 2 {
			apps := entries[i+1]
			if entries[i].Value == "apps" && (apps.Kind == yaml.SequenceNode || apps.Tag == "!!null") {
				if len(apps.Content) == 0 {
					apps.Kind, apps.Tag, apps.Value, apps.Style = yaml.SequenceNode, "", "", 0
				}
				var node yaml.Node
				_ = node.Encode(item)
				apps.Content = append(apps.Content, &node)
				return yaml.Dump(&doc, yaml.WithIndent(2), yaml.WithCompactSeqIndent(false))
			}
		}
	}
	if singleDoc && len(project.Apps) == 0 {
		return nil, nil
	}
	return nil, fmt.Errorf("could not add %s to the apps list in %s; add it there:\n  - name: %s\n    path: %q\n", app, file, app, path)
}
