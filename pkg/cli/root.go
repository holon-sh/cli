package cli

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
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
	"golang.org/x/sync/errgroup"
	"golang.org/x/term"
)

const dependencyHelp = "Starts each app to read what it requires and binds. An app made with Holon's SDK declares both in its constructor. Any other MCP app declares them in the server.json in its folder, or in the extension sh.holon/app that it serves. -s NAME=SOURCE takes the place of the one with that name, or adds one.\n\n" +
	"In a project, runs for each app that holon dev finds, as holon dev does once they start; a dependency named after another app in the project uses that app."

const generateExamples = `  # Generate for the current project
  holon types generate

  # Another project
  holon types generate ../checkout

  # Name the project's own server to call it from outside the browser too, as apps.orders
  holon types generate -s orders=./server

  # Name a dependency's source: a server directory, a server entry, an MCP registry server, a remote MCP server named docs
  holon types generate -s ../orders
  holon types generate -s ../orders/app.py
  holon types generate -s https://registry.modelcontextprotocol.io/v0.1/servers/io.github.upstash%2Fcontext7/versions/4.4.4
  holon types generate -s hf=https://huggingface.co/mcp

  # A remote MCP server that requires a token: DOCS_MCP_TOKEN is sent to it as a bearer token
  DOCS_MCP_TOKEN=... holon types generate -s docs=https://mcp.example.com/mcp

  # Print one server's contract, or commit it beside its server
  holon types generate --contract ../orders
  holon types generate --contract ../orders -o ../orders/holon-contract.json`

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

func selectConsumers(cmd *cobra.Command, manifestFile string, servers []string, requireRuntime bool, resolveApp appResolver) ([]typegen.Consumer, string, error) {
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
	var project EnclosingWorkspace
	if file == "" {
		project = EnclosingProject(dir)
	}
	apps, found, err := project.Apps, false, project.Err
	if err == nil && len(apps) == 0 {
		apps, found, err = projectApps(file, dir)
		project = newWorkspace(file, "", dir, apps, nil)
	}
	if err != nil {
		return nil, "", err
	}
	options := typegen.Options{Stderr: cmd.ErrOrStderr(), Workspace: resolveApp.workspace(project.File, manifestFile != "")}
	var consumers []typegen.Consumer
	switch {
	case len(servers) > 0:
		c, err := consumer(cmd.Context(), project.App.Name, filepath.Join(dir, project.App.Entry), project.siblings, servers, requireRuntime, options)
		if errors.Is(err, typegen.ErrNoRuntime) {
			err = fmt.Errorf("%w; -s names one app's dependencies, so pass that app's DIR", err)
		}
		return []typegen.Consumer{c}, project.File, err
	case found && project.App.Name == "":
		c, err := consumer(cmd.Context(), "", dir, project.siblings, nil, requireRuntime || len(apps) > 0, options)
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
			paths[app.Name] = typegen.Path{Dir: filepath.Join(p, app.Entry)}
		}
	}
	group, reading := errgroup.WithContext(cmd.Context())
	read := make([]*typegen.Consumer, len(apps))
	for i, app := range apps {
		if app.Path != "" {
			group.Go(func() (err error) {
				if read[i], err = appConsumer(reading, app.Name, paths[app.Name].Dir, paths, true, options); err != nil {
					err = fmt.Errorf("%s: %w", app.Name, err)
				}
				return err
			})
		}
	}
	if err := group.Wait(); err != nil {
		return nil, "", err
	}
	declared, seen := make([]protocol.App, 0, len(apps)), make(map[string]bool, len(apps))
	for i, app := range apps {
		c := read[i]
		var d *mcpregistry.Descriptor
		var err error
		if c != nil {
			d = c.Descriptor
		} else if app.Descriptor != "" {
			d, err = mcpregistry.ReadDescriptor(app.Descriptor)
		}
		a := protocol.App{Name: app.Name, Mount: app.Mount}
		if err == nil && d != nil {
			d.Declare(&a.BuildRuntime)
			_, err = d.ResolvePackage(&a.BuildRuntime, false)
		}
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", app.Name, err)
		}
		declared, seen[app.Name] = append(declared, a), true
		if c != nil {
			consumers = append(consumers, *c)
		}
	}
	local := declared
	for _, app := range local {
		for _, name := range slices.Concat(app.Requires, app.Bindings) {
			if !seen[name] {
				declared, seen[name] = append(declared, protocol.App{Name: name}), true
			}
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
	App      manifest.App   // the first of Apps
	Apps     []manifest.App // those of the project in the folder
	Err      error
	siblings map[string]typegen.Path
}

func EnclosingProject(dir string) EnclosingWorkspace {
	dir, err := clientDir(dir)
	if err != nil {
		return EnclosingWorkspace{}
	}
	own := ancestors(dir)
	roots := own
	if working, err := clientDir("."); err == nil {
		for _, root := range ancestors(working) {
			if !slices.Contains(own, root) {
				roots = append(roots, root)
			}
		}
	}
	for i, root := range roots {
		if file := ProjectFile(root); file != "" {
			if ws := workspaceAt(file, root, dir); ws.App.Name != "" || ws.Err != nil && i > 0 && i < len(own) {
				return ws
			}
		}
	}
	parent := filepath.Dir(dir)
	if root := typegen.CheckoutRoot(dir); ProjectFile(parent) == "" && root != "" && root == typegen.CheckoutRoot(parent) {
		if ws := workspaceAt("", parent, dir); ws.App.Name != "" {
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
		p, err := clientDir(app.Path)
		if err != nil {
			continue
		}
		ws.siblings[app.Name] = typegen.Path{Dir: filepath.Join(p, app.Entry)}
		if p == dir {
			ws.Apps = append(ws.Apps, app)
		}
	}
	if len(ws.Apps) > 0 {
		ws.App = ws.Apps[0]
	}
	if len(ws.Apps) == 1 {
		delete(ws.siblings, ws.App.Name)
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

func consumer(ctx context.Context, name, dir string, paths map[string]typegen.Path, servers []string, requireRuntime bool, options typegen.Options) (typegen.Consumer, error) {
	app := name != "" || typegen.RunsFromSource(dir)
	name = cmp.Or(name, filepath.Base(dir))
	for _, arg := range servers {
		source, err := typegen.ParseSource(arg)
		if err != nil {
			return typegen.Consumer{}, fmt.Errorf("%s: %w", arg, err)
		}
		options.Sources = append(options.Sources, source)
	}
	c, err := appConsumer(ctx, name, dir, paths, app, options)
	switch {
	case err != nil:
		return typegen.Consumer{}, fmt.Errorf("%s: %w", name, err)
	case c == nil, requireRuntime && len(c.Targets) == 0:
		return typegen.Consumer{}, fmt.Errorf("%s %w", dir, typegen.ErrNoRuntime)
	}
	named, declared := false, c.Sources
	c.Sources = nil
	for i, source := range options.Sources {
		path, isPath := source.Server.(typegen.Path)
		replaces := func(d typegen.Source) bool { return d.Alias == source.Alias }
		own := isPath && clientutil.PathInside(path.Dir, c.Dir) && !typegen.ContractOnly(path.Dir) && !slices.ContainsFunc(declared, replaces)
		switch {
		case !own:
			c.Sources, declared = append(c.Sources, source), slices.DeleteFunc(declared, replaces)
		case named:
			return typegen.Consumer{}, fmt.Errorf("%s: a project has one own server", servers[i])
		default:
			c.Server, c.Alias, named = path, source.Alias, true
		}
	}
	c.Sources = append(c.Sources, declared...)
	return *c, nil
}

func appConsumer(ctx context.Context, name, dir string, paths map[string]typegen.Path, app bool, options typegen.Options) (*typegen.Consumer, error) {
	c, err := typegen.AppConsumer(name, dir, app)
	if err != nil || c == nil || c.Server.Dir == "" {
		return c, err
	}
	if err = typegen.InstallRuntimes(ctx, *c, options); err == nil {
		c.Descriptor, err = typegen.Descriptor(ctx, dir, options)
	}
	if errors.Is(err, typegen.ErrServesNothing) {
		return c, nil
	}
	if err == nil {
		c.Sources, err = typegen.RequiredSources(c.Descriptor, paths)
	}
	return c, err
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
		return nil
	}
	findings, err := typegen.Findings(cmd.Context(), c, typegen.Options{Stderr: cmd.ErrOrStderr()})
	if errors.Is(err, typegen.ErrServesNothing) {
		fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", c.Name, err)
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: %w", c.Name, err)
	}
	for _, finding := range findings {
		fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", c.Name, finding.Message)
	}
	return nil
}

type appResolver func(manifestFile string) (typegen.AppContract, func())

func (resolveApp appResolver) workspace(selected string, explicit bool) typegen.Workspace {
	return func(dir string) (map[string]typegen.Path, typegen.AppContract, func()) {
		var project EnclosingWorkspace
		if real, err := clientDir(dir); err == nil && explicit {
			project = workspaceAt(selected, filepath.Dir(selected), real)
		}
		if project.App.Name == "" {
			project = EnclosingProject(dir)
		}
		installed, done := resolveApp(cmp.Or(project.File, selected))
		return project.siblings, installed, done
	}
}

func generateClients(cmd *cobra.Command, manifestFile string, servers []string, requireRuntime, keepManaged bool, resolveApp appResolver, progress io.Writer) ([]typegen.Consumer, error) {
	consumers, project, err := selectConsumers(cmd, manifestFile, servers, requireRuntime, resolveApp)
	if err != nil {
		return nil, err
	}
	for _, c := range consumers {
		if file := filepath.Join(c.Dir, "server.json"); c.Descriptor == nil && typegen.IsFile(file) && !describesImage(project, file) {
			return nil, fmt.Errorf("%s is no longer read: name the apps it requires with -s NAME=SOURCE and delete the file. If it declares an app, name the app's entry file in its path in holon.yaml", file)
		}
	}
	appContract, closeClient := resolveApp(project)
	defer closeClient()
	declared := slices.DeleteFunc(slices.Clone(consumers), func(c typegen.Consumer) bool {
		// Only -s says which servers this app calls, so without it the app's clients stay as they are.
		return len(c.Sources) == 0 && c.Server.Dir == "" || keepManaged && typegen.Managed(c)
	})
	return consumers, typegen.Generate(cmd.Context(), declared, typegen.Options{Stdout: progress, Stderr: cmd.ErrOrStderr(), AppContract: appContract, Workspace: resolveApp.workspace(project, manifestFile != "")})
}

// describesImage reports whether file is the descriptor of an image app in project or in a project of a folder above file.
func describesImage(project, file string) bool {
	manifests := []string{project}
	for _, dir := range ancestors(filepath.Dir(file)) {
		manifests = append(manifests, ProjectFile(dir))
	}
	found, _ := os.Stat(file)
	return slices.ContainsFunc(manifests, func(p string) bool {
		declared, _ := manifest.Read(p)
		return slices.ContainsFunc(declared.Apps, func(app manifest.App) bool {
			described, _ := os.Stat(app.Descriptor)
			return os.SameFile(found, described)
		})
	})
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
		"Check the tools the project's own MCP server lists with flong, print flong's findings in them, and check the project's calls "+
			"to the MCP servers it requires, as holon types check does. holon dev does the same on every change.",
		"  # Check the current project\n  holon check", false, resolveApp, checkTools, checkTypes)
	root.AddCommand(newInit(), newTypes(resolveApp), check, newList(signIn, resolveApp), newCall(signIn, resolveApp))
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
				options, toImage := typegen.Options{Stderr: cmd.ErrOrStderr(), Workspace: resolveApp.workspace("", false)}, cmd.Flags().Changed("image")
				if err == nil && toImage {
					var published *mcpregistry.Descriptor
					if published, err = mcpregistry.ReadDescriptor("server.json"); err == nil {
						options.Identity = &typegen.Identity{Name: published.Name, Version: published.Version}
					} else if errors.Is(err, os.ErrNotExist) {
						err = nil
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
		"Type-check the project's calls to the MCP servers it requires, using their generated clients, and check that no function of the project calls one that does more than it declares: a read calls only reads, and a function that is not destructive calls none that may be.",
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
			{"uv", "add", "--frozen", typegen.PythonRuntime + ">=0.0.1.dev175"},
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
		c, err = consumer(cmd.Context(), app, dir, nil, nil, true, options)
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
	} else if resolved, _ := clientDir(dir); manifestData != nil || workspaceAt("", ".", resolved).App.Name == app {
		fmt.Fprintf(out, "  holon dev %s\n", app)
	} else {
		fmt.Fprintf(out, "  holon dev %s=%s\n", app, appPath)
	}
	return nil
}

// addApp returns file's content with app listed in its apps, or nil if file declares no apps. An empty list beside an
// origin stays empty: holon then runs the apps it finds in the folders, which a first entry would hide.
func addApp(file, app, path string) ([]byte, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var docs []yaml.Node
	var project manifest.Spec
	if err = yaml.Load(data, &docs, yaml.WithAllDocuments()); err == nil && len(docs) > 0 {
		err = docs[0].Decode(&project)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if len(docs) == 0 {
		return nil, nil
	}
	if i := slices.IndexFunc(project.Apps, func(a manifest.App) bool { return a.Name == app }); i >= 0 {
		if declared := project.Apps[i].Path; declared != "" && filepath.Clean(declared) == filepath.Clean(path) {
			return data, nil
		}
		return nil, fmt.Errorf("%s already has an app named %s", file, app)
	}
	if len(docs) == 1 {
		if len(project.Apps) == 0 && project.Origin != "" {
			return nil, nil
		}
		if len(docs[0].Content) == 1 && docs[0].Content[0].Kind == yaml.MappingNode {
			entries := docs[0].Content[0].Content
			for i := 0; i+1 < len(entries); i += 2 {
				apps := entries[i+1]
				if entries[i].Value == "apps" && (apps.Kind == yaml.SequenceNode || apps.Tag == "!!null") {
					if len(apps.Content) == 0 {
						apps.Kind, apps.Tag, apps.Value, apps.Style = yaml.SequenceNode, "", "", 0
					}
					var node yaml.Node
					_ = node.Encode(manifest.App{Name: app, Path: path})
					apps.Content = append(apps.Content, &node)
					return yaml.Dump(&docs[0], yaml.WithIndent(2), yaml.WithCompactSeqIndent(false))
				}
			}
		}
		if len(project.Apps) == 0 {
			return nil, nil
		}
	}
	return nil, fmt.Errorf("could not add %s to the apps list in %s; add it there:\n  - name: %s\n    path: %q\n", app, file, app, path)
}
