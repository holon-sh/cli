package installation

import (
	"cmp"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
	"k8s.io/utils/ptr"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/protocol"
)

const appsHelp = "APP is an app in holon.yaml (or -f FILE), else the directory ./APP with a server.json. " +
	"APP=SOURCE names an app's source: a directory, an MCP Registry server version URL, or an https MCP endpoint. " +
	"Without APP arguments, every app in holon.yaml runs, or without one every ./*/server.json directory.\n\n" +
	"An app keeps the access rule and registries its session already has. " +
	"A new app requires sign-in, or is public on an installation without an identity provider; holon access set changes it."

func Commands() []*cobra.Command {
	return newCommands(commandConfig{watch: watchFiles})
}

func newCommands(config commandConfig) []*cobra.Command {
	installationCommands := []*cobra.Command{
		{
			Use:   "login [ORIGIN]",
			Short: "Sign in and select a Holon installation",
			Example: `  # Sign in and select an installation
  holon login acme.holon.tools

  # Sign in again to the selected installation
  holon login`,
			Args: cobra.MatchAll(cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
				if len(args) == 0 {
					return nil
				}
				if cmd.Flags().Changed("origin") {
					return errors.New("login ORIGIN cannot be combined with --origin")
				}
				return cmd.Flags().Set("origin", args[0])
			}),
			RunE: func(cmd *cobra.Command, _ []string) error {
				manager, err := NewClient(cmd.Context(), config.Auth)
				if err != nil {
					return err
				}
				if err := manager.loginInteractive(cmd.Context()); err != nil {
					return err
				}
				// Reading the identity proves the new credentials work before the installation is selected.
				if manager.info.OAuth != nil {
					var caller protocol.Caller
					if err := manager.Call(cmd.Context(), protocol.DevHost, protocol.ToolGetIdentity, struct{}{}, &caller); err != nil {
						return err
					}
					identity := ptr.Deref(caller.Identity, protocol.CallerIdentity{})
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Signed in to %s as %s\n", manager.origin,
						cmp.Or(ptr.Deref(identity.Profile, protocol.CallerProfile{}).Email, identity.Subject))
				}
				return saveOrigin(config.Auth, manager.origin)
			},
		},
		{
			Use:   "logout",
			Short: "Remove credentials for the selected Holon installation",
			Example: `  # Sign out of the selected installation
  holon logout

  # Sign out of another installation
  holon logout --origin acme.holon.tools`,
			Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				manager, err := newLocalAuthManager(config.Auth)
				if err != nil {
					return err
				}
				return manager.logout(cmd.Context())
			},
		},
		newDevCommand(&config),
		newSessionCommand(&config),
		newDeployCommand(&config),
		newLogsCommand(&config),
		newValuesCommand(&config, "secret", "API_KEY", &cobra.Command{
			Use:     "set APP VARIABLE",
			Long:    "Set a secret value for an app. On a terminal the value is read from a hidden prompt; otherwise it is read from standard input, with the trailing newline removed.",
			Example: scopedExample("Set the secret API_KEY of the app chat for development", "holon secret set chat API_KEY") + "\n\n  # Pipe the value in from a script or CI\n  printenv API_KEY | holon secret set chat API_KEY",
			Args:    cobra.ExactArgs(2),
		}, readSecret),
		newValuesCommand(&config, "config", "REGION", &cobra.Command{
			Use:     "set APP VARIABLE VALUE",
			Example: scopedExample("Set the config REGION of the app chat for development", "holon config set chat REGION us-east1"),
			Args:    cobra.ExactArgs(3),
		}, func(_ *cobra.Command, args []string) (string, error) { return args[2], nil }),
		newAppCommand(&config),
		newAccessCommand(&config),
		newEgressCommand(&config),
		newRegistriesCommand(&config),
	}
	for _, cmd := range installationCommands {
		cmd.PersistentFlags().StringVar(&config.Auth.Origin, "origin", config.Auth.Origin, "Holon installation origin (default HOLON_ORIGIN, then origin in holon.yaml, then the saved selection)")
		cmd.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
			config.Auth.Output = cmd.ErrOrStderr()
			_, config.Auth.Interactive = clientutil.TerminalFile(config.Auth.Output)
			if !cmd.Flags().Changed("origin") {
				return nil
			}
			_, err := canonicalOrigin(config.Auth.Origin)
			return err
		}
	}
	return installationCommands
}

func newDevCommand(config *commandConfig) *cobra.Command {
	var detached bool
	var ttl time.Duration
	var devOpts devOptions
	cmd := &cobra.Command{
		Use:   "dev [APP[=SOURCE]...]",
		Short: "Run a development session",
		Long: "Run apps and their required dependencies. Each app uses its mount, /<app-name>/ by default, on the session host. " +
			"Every change type-checks the app's calls to the apps it requires and prints flong's findings in the tools it lists. " +
			"Use --verbose to show build output, timings, app logs, and MCP calls. " +
			"You can also view app logs and MCP calls with holon logs.\n\n" + appsHelp,
		Example: `  # Run every app in holon.yaml
  holon dev

  # Run an app and the apps it requires
  holon dev chat

  # Run an app from a directory, an MCP Registry server version URL, or an https MCP endpoint
  holon dev chat=../chat
  holon dev hf=https://huggingface.co/mcp

  # Exit once the session is ready and print it as JSON
  holon dev --detach --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, flag := range []string{"json", "ttl", "session"} {
				if !detached && cmd.Flags().Changed(flag) {
					return fmt.Errorf("--%s requires --detach", flag)
				}
			}
			if detached {
				if cmd.Flags().Changed("session") && !protocol.ValidSessionName(devOpts.session) {
					return fmt.Errorf("invalid session name %q", devOpts.session)
				}
				if ttl < time.Second || ttl > protocol.MaxTTLSeconds*time.Second || ttl%time.Second != 0 {
					return errors.New("--ttl must be whole seconds between 1s and 168h")
				}
				devOpts.ttlSeconds = new(int64(ttl / time.Second))
			}
			return runDev(cmd.Context(), config.apps, cmd.OutOrStdout(), cmd.ErrOrStderr(), *config, devOpts)
		},
	}
	cmd.Flags().BoolVar(&detached, "detach", false, "Exit after readiness and retain the session until its fixed expiry")
	cmd.Flags().BoolVar(&config.jsonOutput, "json", false, "Write the ready API session as JSON (requires --detach)")
	cmd.Flags().DurationVar(&ttl, "ttl", 24*time.Hour, "Detached session lifetime (whole seconds, at most 168h)")
	cmd.Flags().StringVar(&devOpts.session, "session", "", "Name the detached session to create, or to update in place (requires --detach)")
	return withProject(withProgress(cmd, config, "Done"), config)
}

func newSessionCommand(config *commandConfig) *cobra.Command {
	return commandGroup("session", "Delete development sessions", &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete a development session",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !protocol.ValidSessionName(args[0]) {
				return fmt.Errorf("invalid session name %q", args[0])
			}
			manager, err := NewClient(cmd.Context(), config.Auth)
			if err != nil {
				return err
			}
			return manager.DeleteSession(cmd.Context(), args[0], "", false)
		},
	})
}

func newDeployCommand(config *commandConfig) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "deploy [APP[=SOURCE]...]",
		Short: "Deploy apps to production",
		Long: "Deploy every app, or the named apps and their required dependencies, to production. " +
			"Production apps this deploy does not name keep running; holon app remove removes one.\n\n" + appsHelp,
		Example: `  # Deploy every app in holon.yaml
  holon deploy

  # Deploy an app and the apps it requires
  holon deploy chat

  # Deploy an app from a directory, then let anyone call it
  holon deploy notes=../notes
  holon access set notes public --env prod`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDeploy(cmd.Context(), config.apps, cmd.OutOrStdout(), *config)
		},
	}
	return withProject(withProgress(cmd, config, "Deployment ready"), config)
}

func withProject(cmd *cobra.Command, config *commandConfig) *cobra.Command {
	cmd.Flags().StringVarP(&config.Auth.file, "file", "f", config.Auth.file, "App manifest file (default holon.yaml or holon.yml)")
	cmd.PreRunE = func(_ *cobra.Command, args []string) error {
		manifest, err := resolveManifestFile(config.Auth.file)
		if err != nil {
			return err
		}
		config.apps, err = manifest.selectApps(args)
		config.manifest = manifest
		return err
	}
	return cmd
}

func withProgress(cmd *cobra.Command, config *commandConfig, message string) *cobra.Command {
	var verbose bool
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show verbose output")
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) (result error) {
		stdout, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
		output, renderedOut, renderedErr := newProgressOutput(stdout, stderr, verbose, config.clock())
		if config.jsonOutput {
			renderedOut = stdout
		}
		config.output = output
		config.Auth.Output = renderedErr
		cmd.SetOut(renderedOut)
		cmd.SetErr(renderedErr)
		defer func() {
			result = errors.Join(result, output.finish(errors.Join(result, cmd.Context().Err()), message))
		}()
		return run(cmd, args)
	}
	return cmd
}

type configurationScope string

func withScope(cmd *cobra.Command, run func(*cobra.Command, []string, configurationScope) error) *cobra.Command {
	environment, session := "dev", ""
	cmd.Flags().StringVar(&environment, "env", environment, "Target environment: dev or prod")
	cmd.Flags().StringVar(&session, "session", "", "Target development session by name")
	cmd.MarkFlagsMutuallyExclusive("env", "session")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if environment != "dev" && environment != "prod" {
			return errors.New("--env must be dev or prod")
		}
		if session != "" && (!protocol.ValidDNSLabel(session) || session == protocol.ProductionName) {
			return errors.New("--session requires a development session name")
		}
		if environment == "prod" {
			return run(cmd, args, protocol.ProductionName)
		}
		return run(cmd, args, configurationScope(session))
	}
	return cmd
}

func (scope configurationScope) label() string {
	switch scope {
	case protocol.ProductionName:
		return "production"
	case "":
		return "development"
	default:
		return "dev session " + string(scope)
	}
}

func commandGroup(use, short string, commands ...*cobra.Command) *cobra.Command {
	cmd := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	cmd.AddCommand(commands...)
	return cmd
}

func scopedExample(title, command string) string {
	return fmt.Sprintf("  # %s\n  %s\n\n  # Production, or one development session\n  %s --env prod\n  %s --session my-session", title, command, command, command)
}

func newValuesCommand(config *commandConfig, kind, sample string, set *cobra.Command, value func(*cobra.Command, []string) (string, error)) *cobra.Command {
	set.Short = "set a " + kind + " value for an app"
	action := func(cmd *cobra.Command, read func(*cobra.Command, []string) (string, error)) *cobra.Command {
		return withScope(cmd, func(cmd *cobra.Command, args []string, scope configurationScope) error {
			app, variable := args[0], args[1]
			if !protocol.ValidAppName(app) {
				return fmt.Errorf("invalid app name %q", app)
			}
			if !protocol.ValidEnvName(variable) {
				return fmt.Errorf("invalid variable name %q", variable)
			}
			session := string(scope)
			if scope == protocol.ProductionName {
				session = ""
			}
			request := protocol.VariableRequest{Session: session, Apps: []string{app}, Kind: kind, Variable: variable}
			var input any = request
			tool, verb := protocol.ToolDeleteValue, "Deleted"
			if read != nil {
				v, err := read(cmd, args)
				if err != nil {
					return err
				}
				if !protocol.ValidInputValue(v) {
					return errors.New("value must be single-line text without NUL characters")
				}
				input, tool, verb = protocol.SetValueRequest{VariableRequest: request, Value: &v}, protocol.ToolSetValue, "Stored"
			}
			ctx := cmd.Context()
			manager, err := NewClient(ctx, config.Auth)
			if err != nil {
				return err
			}
			if err := manager.Call(ctx, ControlPlane(string(scope)), tool, input, &struct{}{}); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s for %s in %s on %s. Deployments pick this up on their next deploy.\n",
				verb, kind, variable, app, scope.label(), manager.origin)
			return err
		})
	}
	return commandGroup(kind, "Manage the "+kind+" values each app receives",
		action(set, value),
		action(&cobra.Command{
			Use:     "delete APP VARIABLE",
			Short:   "delete a " + kind + " value of an app",
			Example: scopedExample("Delete the "+kind+" "+sample+" of the app chat for development", "holon "+kind+" delete chat "+sample),
			Args:    cobra.ExactArgs(2),
		}, nil),
	)
}

func readSecret(cmd *cobra.Command, args []string) (string, error) {
	in := cmd.InOrStdin()
	var secret []byte
	var err error
	if file, ok := clientutil.TerminalFile(in); ok {
		stderr := cmd.ErrOrStderr()
		if _, err = fmt.Fprintf(stderr, "Paste %s: ", args[1]); err != nil {
			return "", err
		}
		secret, err = term.ReadPassword(int(file.Fd()))
		_, _ = fmt.Fprintln(stderr)
	} else {
		secret, err = clientutil.ReadLimited(in, maxRequestBody)
	}
	if err != nil {
		return "", err
	}
	if value := strings.TrimSuffix(string(secret), "\n"); value != "" {
		return value, nil
	}
	return "", errors.New("secret value is empty")
}
