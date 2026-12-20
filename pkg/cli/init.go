package cli

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/holon-sh/protocol"
	"github.com/spf13/cobra"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/commandenv"
	"github.com/holon-sh/cli/pkg/recipe"
	"github.com/holon-sh/cli/pkg/scaffold"
	"github.com/holon-sh/cli/pkg/typegen"
)

func newInit() *cobra.Command {
	var language, name string
	cmd := &cobra.Command{
		Use:   "init [DIR]",
		Short: "Create an app: an MCP server and the view it serves",
		Long: `Create an app in DIR, or the working directory: an MCP server in Go, Python or TypeScript, and a
view it serves as an MCP App and as a page. The app is named after DIR.

In an empty or absent DIR, holon init writes a new project.

holon init installs the dependencies, generates the clients, and adds the app to the working
directory's holon.yaml when DIR is inside it, or else to DIR's.`,
		Example: `  # A Go app in ./orders
  holon init orders --lang go

  # A Python app in ./orders
  holon init orders --lang py

  # A TypeScript app in the working directory, with its MCP server name
  holon init --lang ts --name io.github.acme/orders

  # Add an app to the Python project in the working directory
  holon init`,
		Args: cobra.MaximumNArgs(1),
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
	ask := prompter(cmd)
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
	manifestPath, appPath, err := manifestFor(dir)
	if err != nil {
		return err
	}
	data, err := addApp(manifestPath, app, appPath)
	if err != nil {
		return err
	}
	stderr := cmd.ErrOrStderr()
	created, changed, notes, err := project.Write()
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "%s: wrote %s\n", app, strings.Join(created, ", "))
	if len(changed) > 0 {
		fmt.Fprintf(stderr, "%s: updated %s\n", app, strings.Join(changed, ", "))
	}
	if err := os.WriteFile(manifestPath, data, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "%s: added to %s\n", app, clientutil.Relative(manifestPath))
	steps, err := installProject(cmd, project, app)
	if err != nil {
		return fmt.Errorf("%w\nthe app is written; run holon types generate in %s once that is fixed", err, dirArg)
	}
	if language == typegen.TargetGo {
		if err := commandenv.RunEach(cmd.Context(), dir, app, append(steps, []string{"go", "mod", "tidy"}), nil, stderr); err != nil {
			return err
		}
	}
	for _, note := range notes {
		fmt.Fprintf(stderr, "%s: %s\n", app, note)
	}
	out := cmd.OutOrStdout()
	fmt.Fprintln(out, "Next:")
	if appPath != "." {
		fmt.Fprintf(out, "  holon dev %s\n", app)
	} else {
		if dirArg != "." {
			fmt.Fprintf(out, "  cd %s\n", dirArg)
		}
		fmt.Fprintln(out, "  holon dev")
	}
	return nil
}

func installProject(cmd *cobra.Command, project scaffold.Project, app string) ([][]string, error) {
	ctx, stderr, version := cmd.Context(), cmd.ErrOrStderr(), cmd.Root().Version
	var commands [][]string
	switch project.Language {
	case typegen.TargetGo:
		commands = append(commands, []string{"go", "get", typegen.GoRuntimeModule + "@latest"})
	case typegen.TargetPy:
		deps, dev := project.PythonRequirements(version)
		base := []string{"uv", "add", "--no-sync", "--prerelease=if-necessary-or-explicit"}
		commands = append(commands, slices.Concat(base, deps), slices.Concat(base, []string{"--dev"}, dev))
	}
	deps, dev, err := project.NPMPackages(version)
	if err != nil {
		return nil, err
	}
	if len(deps)+len(dev) > 0 {
		steps, err := recipe.Read(os.DirFS(project.Dir))
		if err != nil {
			return nil, err
		}
		manager, add := steps.Install[len(steps.Install)-1][0], "install"
		if manager == "pnpm" {
			add = "add"
		}
		if len(deps) > 0 {
			commands = append(commands, append([]string{manager, add}, deps...))
		}
		if len(dev) > 0 {
			commands = append(commands, append([]string{manager, add, "-D"}, dev...))
		}
	}
	if err := commandenv.RunEach(ctx, project.Dir, app, commands, nil, stderr); err != nil {
		return nil, err
	}
	options := typegen.Options{Stdout: io.Discard, Stderr: stderr}
	steps, err := typegen.Install(ctx, project.Dir, options)
	if err != nil {
		return nil, err
	}
	c, err := consumer(project.Dir, nil, true)
	if err != nil {
		return nil, err
	}
	return steps, typegen.Generate(ctx, []typegen.Consumer{c}, options)
}

func manifestFor(dir string) (manifest, path string, err error) {
	working, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	if relative, err := filepath.Rel(working, dir); err == nil && filepath.IsLocal(relative) {
		if file := clientutil.ProjectFile(working); file != "" {
			return file, filepath.ToSlash(relative), nil
		}
	}
	return cmp.Or(clientutil.ProjectFile(dir), filepath.Join(dir, "holon.yaml")), ".", nil
}

func prompter(cmd *cobra.Command) func(question, fallback string) (string, error) {
	in, ok := clientutil.TerminalFile(cmd.InOrStdin())
	if !ok {
		return nil
	}
	reader := bufio.NewReader(in)
	return func(question, fallback string) (string, error) {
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
