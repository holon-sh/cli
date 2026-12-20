// Package cli provides the portable Holon commands for standalone and extended executables.
package cli

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	yaml "go.yaml.in/yaml/v4"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/pkg/typegen"
	"github.com/spf13/cobra"
)

const dependencyHelp = "Leverages sh.holon.requires in the publisher-provided metadata field (https://modelcontextprotocol.io/registry/faq#can-i-add-custom-metadata-when-publishing) to resolve dependencies, or the -s list for explicit dependencies.\n\n" +
	"In a directory with a holon.yaml, runs for each of its path apps, as holon dev does once they start; a dependency named after another app in the file uses that app."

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

// clientDir resolves the optional client directory, defaulting to the working directory.
func clientDir(path string) (string, error) {
	path = cmp.Or(path, ".")
	dir, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", path)
	}
	return filepath.EvalSymlinks(dir)
}

// selectConsumers resolves DIR to what holon generates and checks: each app of the holon.yaml there,
// or else DIR itself.
func selectConsumers(cmd *cobra.Command, servers []string, resolve bool) ([]typegen.Consumer, error) {
	dir, err := clientDir(cmd.Flags().Arg(0))
	if err != nil {
		return nil, err
	}
	consumers, err := projectConsumers(dir, resolve)
	switch {
	case err != nil:
		return nil, err
	case consumers == nil:
		c, err := consumer(dir, servers, resolve)
		return []typegen.Consumer{c}, err
	case len(servers) > 0:
		return nil, errors.New("-s names one app's dependencies; pass that app's DIR")
	}
	return consumers, nil
}

// consumer is the app kept in dir, with -s in place of its declared dependencies. A -s path inside
// dir names the app's own server instead, which supplies its identity and contract.
func consumer(dir string, servers []string, resolve bool) (typegen.Consumer, error) {
	name := filepath.Base(dir)
	c, err := appConsumer(name, dir, nil, resolve && len(servers) == 0)
	switch {
	case err != nil:
		return typegen.Consumer{}, fmt.Errorf("%s: %w", name, err)
	case c == nil || len(c.Targets) == 0:
		return typegen.Consumer{}, fmt.Errorf("%s %w", dir, typegen.ErrNoRuntime)
	}
	named := false
	for _, arg := range servers {
		source, err := typegen.ParseSource(arg)
		path, isPath := source.Server.(typegen.Path)
		own := isPath && clientutil.PathInside(path.Dir, dir)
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

// appConsumer is the app kept in dir (see typegen.AppConsumer) with the dependencies sh.holon.requires
// declares beside it and beside its own server, read always and resolved when resolve is set.
func appConsumer(
	name, dir string, paths map[string]typegen.Path, resolve bool,
) (*typegen.Consumer, error) {
	c, err := typegen.AppConsumer(name, dir)
	if err != nil || c == nil {
		return c, err
	}
	roots := []string{dir}
	if c.Server.Dir != "" && c.Server.Dir != dir {
		roots = append(roots, c.Server.Dir)
	}
	for _, root := range roots {
		requires, err := typegen.Requires(root)
		if err != nil {
			return nil, err
		}
		if !resolve {
			continue
		}
		for _, alias := range slices.Sorted(maps.Keys(requires)) {
			source, err := typegen.RequiredSource(alias, requires[alias], paths[alias])
			if err != nil && source.Server != nil {
				err = fmt.Errorf("%s: %w", source.Server, err)
			}
			if err != nil {
				return nil, err
			}
			c.Sources = append(c.Sources, source)
		}
	}
	return c, nil
}

// printContract prints one server's contract document, or writes it to output when given.
func printContract(cmd *cobra.Command, arg, output string) error {
	source, err := typegen.ParseSource(arg)
	if err != nil {
		return err
	}
	document, err := typegen.ResolveDocument(cmd.Context(), source, typegen.Options{Stderr: cmd.ErrOrStderr()})
	if err != nil {
		return err
	}
	if output == "" {
		return writeJSON(cmd.OutOrStdout(), document.Metadata)
	}
	var data bytes.Buffer
	if err := writeJSON(&data, document.Metadata); err != nil {
		return err
	}
	return os.WriteFile(output, data.Bytes(), 0o644)
}

func checkTypes(cmd *cobra.Command, c typegen.Consumer) error {
	if len(c.Targets) == 0 {
		return nil
	}
	return typegen.Check(cmd.Context(), c, typegen.Options{Stdout: cmd.OutOrStdout(), Stderr: cmd.ErrOrStderr()})
}

func checkTools(cmd *cobra.Command, c typegen.Consumer) error {
	if c.Server.Dir == "" {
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

func newCheck(short, long, example string, checks ...func(*cobra.Command, typegen.Consumer) error) *cobra.Command {
	return &cobra.Command{Use: "check [DIR]", Short: short, Long: long + "\n\nIn a directory with a holon.yaml, checks each of its path apps.",
		Example: example, Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, _ []string) error {
			consumers, err := selectConsumers(cmd, nil, false)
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
		}}
}

// NewCommand builds the standalone CLI.
func NewCommand(version string, signIn typegen.SignIn) *cobra.Command {
	root := &cobra.Command{Use: "holon", Short: "MCP developer client", Version: version, SilenceUsage: true, SilenceErrors: true}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetVersionTemplate("holon {{.Version}}\n")
	check := newCheck("Check the project's MCP tools and its calls to MCP servers",
		"Check the tools the project's own MCP server lists with flong, print flong's findings in them, and type-check the project's calls "+
			"to the MCP servers it requires, as holon types check does. holon dev does the same on every change.",
		`  # Check the current project
  holon check`, checkTools, checkTypes)
	root.AddCommand(newInit(), newTypes(), check, newList(signIn), newCall(signIn))
	return root
}

func newTypes() *cobra.Command {
	// NoArgs makes removed subcommands such as "types contract" fail instead of printing help.
	types := &cobra.Command{Use: "types", Short: "Generate and check typed MCP clients and print MCP contracts", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	var verbose bool
	var contract, output string
	var servers []string
	generate := &cobra.Command{Use: "generate [DIR]", Short: "Generate typed clients for MCP servers", Long: "Generate typed clients for MCP servers.\n\n" + dependencyHelp, Example: generateExamples, Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("contract") {
			if len(args) > 0 || len(servers) > 0 {
				return errors.New("--contract takes one SERVER and nothing else")
			}
			return printContract(cmd, contract, output)
		}
		if output != "" {
			return errors.New("--output writes a --contract document")
		}
		progress := io.Discard
		if verbose {
			progress = cmd.ErrOrStderr()
		}
		consumers, err := selectConsumers(cmd, servers, true)
		if err != nil {
			return err
		}
		return typegen.Generate(cmd.Context(), consumers, typegen.Options{Stdout: progress, Stderr: cmd.ErrOrStderr()})
	}}
	generate.Flags().StringVar(&contract, "contract", "", "Print one server's MCP contract instead of generating")
	generate.Flags().StringVarP(&output, "output", "o", "", "Write the --contract document to FILE, such as holon-contract.json")
	generate.Flags().StringArrayVarP(&servers, "server", "s", nil, "A dependency, [ALIAS=]PATH or URL, paths relative to the working directory")
	generate.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show generation details")
	types.AddCommand(generate, newCheck("Type-check the project's calls to MCP servers",
		"Type-check the project's calls to the MCP servers it requires, using the clients that holon types generate or holon dev wrote. "+
			"It reads only: no network, no installs, no writes, so it runs beside holon dev, which holds the clients' lock.",
		`  # Type-check the current project
  holon types check

  # After changing its dependencies, generate the clients first
  holon types generate && holon types check`, checkTypes))

	return types
}

func projectConsumers(dir string, resolve bool) ([]typegen.Consumer, error) {
	file := clientutil.ProjectFile(dir)
	if file == "" {
		return nil, nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var project struct{ Apps []struct{ Name, Path string } }
	if err := yaml.Unmarshal(data, &project); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	paths := map[string]typegen.Path{}
	for _, app := range project.Apps {
		if filepath.IsAbs(app.Path) {
			return nil, fmt.Errorf("%s: %s path must be a relative directory", file, app.Name)
		}
		if app.Path != "" {
			path, err := clientDir(filepath.Join(dir, app.Path))
			if err != nil {
				return nil, fmt.Errorf("%s: %s: %w", file, app.Name, err)
			}
			paths[app.Name] = typegen.Path{Dir: path}
		}
	}
	var consumers []typegen.Consumer
	for _, app := range project.Apps {
		if app.Path == "" {
			continue
		}
		switch c, err := appConsumer(app.Name, paths[app.Name].Dir, paths, resolve); {
		case err != nil:
			return nil, fmt.Errorf("%s: %w", app.Name, err)
		case c != nil && app.Name == "" && resolve:
			return nil, errors.New("consumer name is required")
		case c != nil:
			consumers = append(consumers, *c)
		}
	}
	if len(consumers) == 0 {
		return nil, fmt.Errorf("%s: no path app declares a Holon SDK runtime or keeps an MCP server", file)
	}
	return consumers, nil
}

// addApp adds app, kept at path relative to the manifest's directory, to the holon.yaml at file,
// creating it when absent and preserving comments in an existing file.
func addApp(file, app, path string) ([]byte, error) {
	data, err := os.ReadFile(file)
	var doc yaml.Node
	if errors.Is(err, fs.ErrNotExist) {
		_ = yaml.Unmarshal([]byte("apps: []\n"), &doc)
	} else if err != nil {
		return nil, err
	} else if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	var apps *yaml.Node
	if len(doc.Content) == 1 && doc.Content[0].Kind == yaml.MappingNode {
		for i := 0; i+1 < len(doc.Content[0].Content); i += 2 {
			if doc.Content[0].Content[i].Value == "apps" {
				apps = doc.Content[0].Content[i+1]
				break
			}
		}
	}
	if apps == nil || apps.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("could not add %s to the apps list in %s", app, file)
	}
	for _, item := range apps.Content {
		for i := 0; i+1 < len(item.Content); i += 2 {
			if item.Content[i].Value == "name" && item.Content[i+1].Value == app {
				return nil, fmt.Errorf("%s already has an app named %s", file, app)
			}
		}
	}
	apps.Style = 0
	apps.Content = append(apps.Content, &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
		{Kind: yaml.ScalarNode, Value: "name"}, {Kind: yaml.ScalarNode, Value: app},
		{Kind: yaml.ScalarNode, Value: "path"}, {Kind: yaml.ScalarNode, Value: path},
	}})
	var out bytes.Buffer
	encoder := yaml.NewEncoder(&out)
	encoder.SetIndent(2)
	err = errors.Join(encoder.Encode(&doc), encoder.Close())
	return out.Bytes(), err
}
