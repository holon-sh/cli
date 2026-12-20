package installation

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v4"
	"golang.org/x/term"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/protocol"
)

const (
	everyDevelopmentSession = "Without --env or --session, it acts on the app in every development session that has it."
	appsHelp                = "APP is an app in holon.yaml (or -f FILE), else the directory ./APP with a server.json. " +
		"APP=SOURCE names an app's source: a directory, an MCP Registry server version URL, or an https MCP endpoint. " +
		"Without APP arguments, every app in holon.yaml runs, or without one every ./*/server.json directory.\n\n" +
		"An app keeps the access rule and registries its session already has. " +
		"A new app requires sign-in, or is public on an installation without an identity provider; holon access set changes it."
)

func Commands() []*cobra.Command { return newCommands(commandConfig{watch: watchFiles}) }

func newCommands(config commandConfig) []*cobra.Command {
	cmds := []*cobra.Command{
		{
			Use: "login [ORIGIN]", Short: "Sign in and select a Holon installation",
			Example: "  # Sign in and select an installation\n  holon login acme.holon.tools\n\n  # Sign in again to the selected installation\n  holon login",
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
				if manager.info.OAuth != nil {
					var caller protocol.Caller
					if err := manager.Call(cmd.Context(), protocol.DevHost, protocol.ToolGetIdentity, struct{}{}, &caller); err != nil {
						return err
					}
					who := ""
					if id := caller.Identity; id != nil {
						if id.Profile != nil {
							who = id.Profile.Email
						}
						who = cmp.Or(who, id.Subject)
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "Signed in to %s as %s\n", manager.baseURL, who)
				}
				return manager.saveOrigin()
			},
		},
		{
			Use: "logout", Short: "Remove credentials for the selected Holon installation", Args: cobra.NoArgs,
			Example: "  # Sign out of the selected installation\n  holon logout\n\n  # Sign out of another installation\n  holon logout --origin acme.holon.tools",
			RunE: func(cmd *cobra.Command, _ []string) error {
				manager, err := newLocalAuthManager(config.Auth)
				if err != nil {
					return err
				}
				return manager.logout(cmd.Context())
			},
		},
		newDevCommand(&config),
		commandGroup("session", "Delete development sessions", &cobra.Command{
			Use: "delete NAME", Short: "Delete a development session", Args: cobra.ExactArgs(1),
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
		}),
		newDeployCommand(&config),
		newLogsCommand(&config),
		newValuesCommand(&config, "secret", "API_KEY", &cobra.Command{
			Use: "set APP VARIABLE", Args: cobra.ExactArgs(2),
			Long:    "Set a secret value for an app. On a terminal the value is read from a hidden prompt; otherwise it is read from standard input, with the trailing newline removed.",
			Example: scopedExample("Set the secret API_KEY of the app chat for development", "holon secret set chat API_KEY") + "\n\n  # Pipe the value in from a script or CI\n  printenv API_KEY | holon secret set chat API_KEY",
		}, readSecret),
		newValuesCommand(&config, "config", "REGION", &cobra.Command{
			Use: "set APP VARIABLE VALUE", Args: cobra.ExactArgs(3),
			Example: scopedExample("Set the config REGION of the app chat for development", "holon config set chat REGION us-east1"),
		}, func(_ *cobra.Command, args []string) (string, error) { return args[2], nil }),
		newAppCommand(&config),
		newAccessCommand(&config),
		newEgressCommand(&config),
		newRegistriesCommand(&config),
	}
	for _, cmd := range cmds {
		cmd.PersistentFlags().StringVar(&config.Auth.Origin, "origin", config.Auth.Origin, "Holon installation origin (default HOLON_ORIGIN, then origin in holon.yaml, then the saved selection)")
		cmd.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
			config.Auth.Output = cmd.ErrOrStderr()
			_, config.Auth.Interactive = terminalFile(config.Auth.Output)
			if !cmd.Flags().Changed("origin") {
				return nil
			}
			_, err := canonicalOrigin(config.Auth.Origin)
			return err
		}
	}
	return cmds
}

func newDevCommand(config *commandConfig) *cobra.Command {
	var detached bool
	var ttl time.Duration
	var devOpts devOptions
	cmd := &cobra.Command{
		Use: "dev [APP[=SOURCE]...]", Short: "Run a development session",
		Long: "Run apps and their required dependencies. Each app uses its mount, /<app-name>/ by default, on the session host. " +
			"Every change type-checks the app's calls to the apps it requires and prints flong's findings in the tools it lists. " +
			"A failed install or build prints the last lines of its output. " +
			"Use --verbose to show all build output, timings, app logs, and MCP calls. " +
			"You can also view app logs and MCP calls with holon logs.\n\n" + appsHelp,
		Example: "  # Run every app in holon.yaml\n  holon dev\n\n  # Run an app and the apps it requires\n  holon dev chat\n\n  # Run an app from a directory, an MCP Registry server version URL, or an https MCP endpoint\n  holon dev chat=../chat\n  holon dev hf=https://huggingface.co/mcp\n\n  # Exit once the session is ready and print it as JSON\n  holon dev --detach --json",
	}
	cmd.Flags().BoolVar(&detached, "detach", false, "Exit after readiness and retain the session until its fixed expiry")
	cmd.Flags().BoolVar(&devOpts.jsonOutput, "json", false, "Write the ready API session, with the apps that serve a page, as JSON (requires --detach)")
	cmd.Flags().DurationVar(&ttl, "ttl", 24*time.Hour, "Detached session lifetime (whole seconds, at most 168h)")
	cmd.Flags().StringVar(&devOpts.session, "session", "", "Name the detached session to create, or to update in place (requires --detach)")
	return withProject(cmd, config, "Done", &devOpts.jsonOutput, func(cmd *cobra.Command, manifest manifestSpec, apps []string) error {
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
		return runDev(cmd.Context(), manifest, apps, cmd.OutOrStdout(), cmd.ErrOrStderr(), *config, devOpts)
	})
}

func newDeployCommand(config *commandConfig) *cobra.Command {
	return withProject(&cobra.Command{
		Use: "deploy [APP[=SOURCE]...]", Short: "Deploy apps to production",
		Long:    "Deploy every app, or the named apps and their required dependencies, to production. Production apps this deploy does not name keep running; holon app remove removes one.\n\n" + appsHelp,
		Example: "  # Deploy every app in holon.yaml\n  holon deploy\n\n  # Deploy an app and the apps it requires\n  holon deploy chat\n\n  # Deploy an app from a directory, then let anyone call it\n  holon deploy notes=../notes\n  holon access set notes public --env prod",
	}, config, "Deployment ready", nil, func(cmd *cobra.Command, manifest manifestSpec, apps []string) error {
		return runDeploy(cmd.Context(), manifest, apps, cmd.OutOrStdout(), *config)
	})
}

func withProject(cmd *cobra.Command, config *commandConfig, message string, jsonOut *bool, run func(*cobra.Command, manifestSpec, []string) error) *cobra.Command {
	var file string
	var manifest manifestSpec
	var apps []string
	cmd.Flags().StringVarP(&file, "file", "f", "", "App manifest file (default holon.yaml or holon.yml)")
	cmd.PreRunE = func(_ *cobra.Command, args []string) error {
		var err error
		if manifest, err = resolveManifestFile(file); err != nil {
			return err
		}
		config.Auth.manifestOrigin = new(manifest.Origin)
		apps, err = manifest.selectApps(args)
		return err
	}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error { return run(cmd, manifest, apps) }
	return withProgress(cmd, config, message, jsonOut)
}

func withProgress(cmd *cobra.Command, config *commandConfig, message string, jsonOut *bool) *cobra.Command {
	cmd.Flags().BoolVarP(&config.verbose, "verbose", "v", false, "Show verbose output")
	run := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) (result error) {
		stdout, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
		output, renderedOut, renderedErr := newProgressOutput(stdout, stderr, config.verbose, config.clock())
		if jsonOut != nil && *jsonOut {
			renderedOut = stdout
		}
		config.output, config.Auth.Output = output, renderedErr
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
	env, session := "dev", ""
	cmd.Flags().StringVar(&env, "env", env, "Target environment: dev or prod")
	cmd.Flags().StringVar(&session, "session", "", "Target development session by name")
	cmd.MarkFlagsMutuallyExclusive("env", "session")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if env != "dev" && env != "prod" {
			return errors.New("--env must be dev or prod")
		}
		if session != "" && (!protocol.ValidDNSLabel(session) || session == protocol.ProductionName) {
			return errors.New("--session requires a development session name")
		}
		if env == "prod" {
			return run(cmd, args, protocol.ProductionName)
		}
		return run(cmd, args, configurationScope(session))
	}
	return cmd
}

func (s configurationScope) label() string {
	switch s {
	case protocol.ProductionName:
		return "production"
	case "":
		return "development"
	default:
		return "dev session " + string(s)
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

func writeTable(out io.Writer, header string, rows func(io.Writer)) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, header)
	rows(table)
	return table.Flush()
}

func newValuesCommand(config *commandConfig, kind, sample string, set *cobra.Command, value func(*cobra.Command, []string) (string, error)) *cobra.Command {
	set.Short = "set a " + kind + " value for an app"
	makeCmd := func(cmd *cobra.Command, fn func(*cobra.Command, []string) (string, error)) *cobra.Command {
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
			req := protocol.VariableRequest{Session: session, Apps: []string{app}, Kind: kind, Variable: variable}
			var input any = req
			tool, verb := protocol.ToolDeleteValue, "Deleted"
			if fn != nil {
				v, err := fn(cmd, args)
				if err != nil {
					return err
				}
				if !protocol.ValidInputValue(v) {
					return errors.New("value must be single-line text without NUL characters")
				}
				input, tool, verb = protocol.SetValueRequest{VariableRequest: req, Value: &v}, protocol.ToolSetValue, "Stored"
			}
			manager, err := NewClient(cmd.Context(), config.Auth)
			if err != nil {
				return err
			}
			if err := manager.Call(cmd.Context(), ControlPlane(string(scope)), tool, input, &struct{}{}); err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s for %s in %s on %s. Deployments pick this up on their next deploy.\n", verb, kind, variable, app, scope.label(), manager.baseURL)
			return err
		})
	}
	return commandGroup(kind, "Manage the "+kind+" values each app receives",
		makeCmd(set, value),
		makeCmd(&cobra.Command{Use: "delete APP VARIABLE", Short: "delete a " + kind + " value of an app", Example: scopedExample("Delete the "+kind+" "+sample+" of the app chat for development", "holon "+kind+" delete chat "+sample), Args: cobra.ExactArgs(2)}, nil))
}

func readSecret(cmd *cobra.Command, args []string) (string, error) {
	var secret []byte
	var err error
	if file, ok := terminalFile(cmd.InOrStdin()); ok {
		if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "Paste %s: ", args[1]); err != nil {
			return "", err
		}
		secret, err = term.ReadPassword(int(file.Fd()))
		fmt.Fprintln(cmd.ErrOrStderr())
	} else {
		secret, err = clientutil.ReadLimited(cmd.InOrStdin(), maxRequestBody)
	}
	if err != nil {
		return "", err
	}
	if value := strings.TrimSuffix(string(secret), "\n"); value != "" {
		return value, nil
	}
	return "", errors.New("secret value is empty")
}

func newAppCommand(config *commandConfig) *cobra.Command {
	return commandGroup("app", "Inspect and remove deployed apps",
		withScope(&cobra.Command{Use: "list", Short: "List apps with their source, access and egress", Args: cobra.NoArgs, Example: scopedExample("List the apps of every development session", "holon app list")},
			func(cmd *cobra.Command, _ []string, scope configurationScope) error {
				manager, err := NewClient(cmd.Context(), config.Auth)
				if err != nil {
					return err
				}
				sessions, err := scopeSessions(cmd.Context(), manager, scope)
				if err != nil {
					return err
				}
				now := config.clock().Now()
				return writeTable(cmd.OutOrStdout(), "SESSION\tEXPIRES\tAPP\tURL\tSOURCE\tACCESS\tEGRESS\tRESTRICTED", func(w io.Writer) {
					for _, s := range sessions {
						expires := "-"
						if expiry, err := time.Parse(time.RFC3339, s.ExpiresAt); err == nil {
							expires = strings.TrimSuffix(max(expiry.Sub(now), time.Minute).Round(time.Minute).String(), "0s")
						}
						if len(s.Apps) == 0 {
							fmt.Fprintf(w, "%s\t%s\t-\n", s.Name, expires)
							continue
						}
						for _, app := range s.Apps {
							ep := "-"
							if i := slices.IndexFunc(s.Endpoints, func(e protocol.SessionEndpoint) bool { return e.Name == app.Name }); i >= 0 {
								ep = s.Endpoints[i].URL
							}
							fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, expires, app.Name, ep,
								appSource(app), accessSummary(app.Access), egressSummary(app), egressDestinations(deniedEgress(s, app.Name)))
						}
					}
				})
			}),
		withScope(&cobra.Command{Use: "get APP", Short: "Print an app's declaration as YAML", Args: cobra.ExactArgs(1), Long: "Print an app's declaration. " + everyDevelopmentSession, Example: scopedExample("Print an app's declaration from every development session", "holon app get chat")},
			func(cmd *cobra.Command, args []string, scope configurationScope) error {
				_, targets, err := sessionApps(cmd, config, scope, args[0])
				if err != nil {
					return err
				}
				for _, target := range targets {
					raw, _ := json.Marshal(struct {
						protocol.App
						EgressRestricted string `json:"egressRestricted,omitempty"`
					}{target.app(), egressDestinations(deniedEgress(target.session, args[0]))})
					var doc any
					_ = json.Unmarshal(raw, &doc)
					data, err := yaml.Marshal(doc)
					if err != nil {
						return err
					}
					if len(targets) > 1 {
						fmt.Fprintf(cmd.OutOrStdout(), "---\n# %s\n", target.label())
					}
					if _, err := cmd.OutOrStdout().Write(data); err != nil {
						return err
					}
				}
				return nil
			}),
		withProgress(withScope(&cobra.Command{Use: "remove APP", Short: "Remove an app from a deployment", Args: cobra.ExactArgs(1), Long: "Remove an app. " + everyDevelopmentSession,
			Example: "  # Remove an app from every development session\n  holon app remove chat\n\n  # Remove an app from production\n  holon app remove chat --env prod\n\n  # Remove an app from one development session\n  holon app remove chat --session my-session"},
			func(cmd *cobra.Command, args []string, scope configurationScope) error {
				manager, targets, err := sessionApps(cmd, config, scope, args[0])
				if err != nil {
					return err
				}
				for _, target := range targets {
					accepted, err := target.replace(cmd.Context(), manager, []protocol.App{}, args...)
					if err == nil {
						_, err = waitSessionReady(cmd.Context(), manager, accepted, config.output)
					}
					if err != nil {
						return err
					}
					fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from %s.\n", args[0], target.label())
				}
				return nil
			}), config, "Done", nil),
	)
}

func newAccessCommand(config *commandConfig) *cobra.Command {
	var callers []string
	var anyCaller bool
	set := withScope(&cobra.Command{
		Use: "set APP[/TOOL] public|oauth [SCOPE...]", Short: "Replace an app's server rule, or one tool's rule", Args: cobra.MinimumNArgs(2),
		Long:    "Replace the server rule of APP, or the rule of APP/TOOL. A tool rule replaces the server rule for that tool. The rule keeps the apps that may call it unless --callers or --any-caller names them again. " + everyDevelopmentSession,
		Example: "  # Require sign-in for an app in every development session, with or without scopes\n  holon access set chat oauth\n  holon access set chat oauth app:chat:read\n\n  # Let anyone call an app in production, without signing in\n  holon access set chat public --env prod\n\n  # Replace the rule of one tool\n  holon access set chat/send_message oauth app:chat:write\n\n  # Let only the finance app call agent; --callers '' lets no app call, --any-caller lets every app call\n  holon access set agent public --callers finance\n\n  # Production, or one development session\n  holon access set chat oauth --env prod\n  holon access set chat oauth --session my-session",
	}, func(cmd *cobra.Command, args []string, scope configurationScope) error {
		rule := protocol.AccessRule{}
		switch {
		case args[1] == "oauth":
			rule.OAuth = &protocol.OAuthRequirement{Scopes: args[2:]}
		case args[1] != "public":
			return errors.New("access must be public or oauth")
		case len(args) > 2:
			return errors.New("public access takes no scopes")
		}
		named := cmd.Flags().Changed("callers") || anyCaller
		if cmd.Flags().Changed("callers") {
			rule.Callers = callers
		}
		return updateAccess(cmd, config, scope, args[0], func(access *protocol.AppAccess, tool string) error {
			replaced := rule
			if !named {
				replaced.Callers = access.Server.Callers
				if tool != "" {
					replaced.Callers = access.Tools[tool].Callers
				}
			}
			if tool == "" {
				access.Server = &replaced
				return nil
			}
			if access.Tools == nil {
				access.Tools = map[string]protocol.AccessRule{}
			}
			access.Tools[tool] = replaced
			return nil
		})
	})
	set.Flags().StringSliceVar(&callers, "callers", nil, "Let only these apps call: APP,...; '' lets no app call")
	set.Flags().BoolVar(&anyCaller, "any-caller", false, "Let every app call")
	set.MarkFlagsMutuallyExclusive("callers", "any-caller")
	return commandGroup("access", "Set the access rules of deployed apps", set,
		withScope(&cobra.Command{Use: "delete APP/TOOL", Short: "Delete a tool rule so the tool follows the server rule", Args: cobra.ExactArgs(1), Example: scopedExample("Make a tool follow its app's rule again in every development session", "holon access delete chat/send_message")},
			func(cmd *cobra.Command, args []string, scope configurationScope) error {
				return updateAccess(cmd, config, scope, args[0], func(access *protocol.AppAccess, tool string) error {
					if tool == "" {
						return errors.New("the server rule cannot be deleted; replace it with holon access set")
					}
					if _, ok := access.Tools[tool]; !ok {
						return fmt.Errorf("%s has no rule", args[0])
					}
					delete(access.Tools, tool)
					return nil
				})
			}))
}

func updateAccess(cmd *cobra.Command, config *commandConfig, scope configurationScope, target string, change func(*protocol.AppAccess, string) error) error {
	name, tool, _ := strings.Cut(target, "/")
	manager, targets, err := sessionApps(cmd, config, scope, name)
	if err != nil {
		return err
	}
	updated := make([]protocol.App, len(targets))
	for i, t := range targets {
		app := t.app()
		access := *app.Access
		access.Tools = maps.Clone(access.Tools)
		app.Access = &access
		if err := change(app.Access, tool); err != nil {
			return fmt.Errorf("%s: %w", t.label(), err)
		}
		updated[i] = app
	}
	for i, t := range targets {
		if _, err := t.replace(cmd.Context(), manager, []protocol.App{updated[i]}); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s access in %s: %s\n", name, t.label(), accessSummary(updated[i].Access))
	}
	return nil
}

func newEgressCommand(config *commandConfig) *cobra.Command {
	run := func(cmd *cobra.Command, app string, policy *protocol.AppEgressPolicy) error {
		if app != "*" && !protocol.ValidAppName(app) {
			return fmt.Errorf("invalid app name %q", app)
		}
		client, err := NewClient(cmd.Context(), config.Auth)
		if err != nil {
			return err
		}
		var result protocol.EgressResponse
		err = client.Call(cmd.Context(), protocol.AdminHost, protocol.ToolGetEgress, protocol.EgressRequest{App: app}, &result)
		if err == nil && policy != nil {
			input := protocol.SetEgressRequest{
				EgressRequest: protocol.EgressRequest{App: app}, Policy: *policy,
				WritePrecondition: protocol.WritePrecondition{ExpectedRevision: result.Revision, CreateOnly: result.Revision == ""},
			}
			result = protocol.EgressResponse{}
			err = client.Call(cmd.Context(), protocol.AdminHost, protocol.ToolSetEgress, input, &result)
		}
		if err != nil {
			return err
		}
		status := "applying"
		if result.Status.Degraded {
			status = "degraded: " + result.Status.Message
		} else if result.Status.Reconciled && result.Status.RolloutComplete {
			status = "applied"
		}
		return writeTable(cmd.OutOrStdout(), "APP\tCEILING\tSTATUS", func(w io.Writer) {
			fmt.Fprintf(w, "%s\t%s\t%s\n", result.App, ceilingSummary(result.Allow), status)
		})
	}
	return commandGroup("egress", "Manage the installation's egress ceiling",
		&cobra.Command{Use: "get APP|'*'", Short: "Show an app's egress ceiling, or the installation-wide one", Args: cobra.ExactArgs(1),
			Example: "  # An app's egress ceiling\n  holon egress get chat\n\n  # The installation-wide ceiling\n  holon egress get '*'",
			RunE:    func(cmd *cobra.Command, args []string) error { return run(cmd, args[0], nil) }},
		&cobra.Command{Use: "set APP|'*' [HOST:PORT...]", Short: "Limit an app's egress to the destinations, or to none", Args: cobra.MinimumNArgs(1),
			Example: "  # Limit an app to the destinations\n  holon egress set chat api.example.com:443 db.example.com:5432\n\n  # Allow no egress\n  holon egress set chat\n\n  # The installation-wide ceiling\n  holon egress set '*' api.example.com:443",
			RunE: func(cmd *cobra.Command, args []string) error {
				allow := protocol.Egress{}
				for _, dest := range args[1:] {
					host, port, err := net.SplitHostPort(dest)
					if err != nil {
						return err
					}
					n, err := strconv.ParseInt(port, 10, 32)
					if err != nil {
						return fmt.Errorf("port in %q must be an integer", dest)
					}
					allow = append(allow, protocol.EgressDestination{Host: host, Ports: []int32{int32(n)}})
				}
				normalized, err := allow.Normalize()
				if err != nil {
					return err
				}
				return run(cmd, args[0], &protocol.AppEgressPolicy{Allow: normalized})
			}},
		&cobra.Command{Use: "delete APP|'*'", Short: "Remove an app's egress ceiling", Args: cobra.ExactArgs(1),
			Example: "  # Remove an app's ceiling\n  holon egress delete chat\n\n  # Remove the installation-wide ceiling\n  holon egress delete '*'",
			RunE:    func(cmd *cobra.Command, args []string) error { return run(cmd, args[0], &protocol.AppEgressPolicy{}) }},
	)
}

func newRegistriesCommand(config *commandConfig) *cobra.Command {
	writeListings := func(out io.Writer, session protocol.SessionResponse, app string) error {
		return writeTable(out, "APP\tNAME\tVERSION\tREGISTRY", func(w io.Writer) {
			listing := protocol.Listing{Name: "-", Version: "-", Registries: []string{"-"}}
			if i := slices.IndexFunc(session.Listings, func(l protocol.Listing) bool { return l.App == app }); i >= 0 {
				listing = session.Listings[i]
			}
			for _, reg := range listing.Registries {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", app, listing.Name, listing.Version, reg)
			}
		})
	}
	set := func(cmd *cobra.Command, name string, registries []string) error {
		if err := protocol.ValidateRegistries(registries); err != nil {
			return err
		}
		manager, targets, err := sessionApps(cmd, config, protocol.ProductionName, name)
		if err != nil {
			return err
		}
		app := targets[0].app()
		app.Registries = registries
		accepted, err := targets[0].replace(cmd.Context(), manager, []protocol.App{app})
		if err != nil {
			return err
		}
		return writeListings(cmd.OutOrStdout(), accepted, name)
	}
	return commandGroup("registries", "Choose the MCP registries that list production apps",
		&cobra.Command{Use: "get APP", Short: "Show the MCP registries that list a production app", Args: cobra.ExactArgs(1),
			Example: "  # Where an app is listed, under which name and version\n  holon registries get weather",
			RunE: func(cmd *cobra.Command, args []string) error {
				_, targets, err := sessionApps(cmd, config, protocol.ProductionName, args[0])
				if err != nil {
					return err
				}
				return writeListings(cmd.OutOrStdout(), targets[0].session, args[0])
			}},
		&cobra.Command{Use: "set APP [REGISTRY...]", Short: "List a production app in exactly these MCP registries, or in none", Args: cobra.MinimumNArgs(1),
			Example: "  # List an app that needs sign-in in the official MCP Registry\n  holon registries set orders https://registry.modelcontextprotocol.io\n\n  # List an app in no registry\n  holon registries set demo",
			RunE:    func(cmd *cobra.Command, args []string) error { return set(cmd, args[0], args[1:]) }},
		&cobra.Command{Use: "delete APP", Short: "List a production app where the installation lists its public apps", Args: cobra.ExactArgs(1),
			Example: "  # Return an app to the installation's registries if it is public\n  holon registries delete orders",
			RunE:    func(cmd *cobra.Command, args []string) error { return set(cmd, args[0], nil) }},
	)
}

func newLogsCommand(config *commandConfig) *cobra.Command {
	var since string
	var follow bool
	cmd := withScope(&cobra.Command{
		Use: "logs [APP]", Short: "Show what apps write to stdout and stderr, and each MCP call", Args: cobra.MaximumNArgs(1),
		Long:    "Show what an app, or every app, writes to stdout and stderr, with Holon's record of each MCP call. Without --env or --session, it reads the development session that runs the app.",
		Example: "  # The development session's logs\n  holon logs chat\n\n  # Production, from the last hour on, then as they arrive\n  holon logs chat --env prod --since 1h -f\n\n  # Every app in one development session\n  holon logs --session my-session",
	}, func(cmd *cobra.Command, args []string, scope configurationScope) error {
		manager, err := NewClient(cmd.Context(), config.Auth)
		if err != nil {
			return err
		}
		input := protocol.SessionLogsRequest{SessionRequest: protocol.SessionRequest{Session: string(scope)}, Since: since}
		if len(args) > 0 {
			input.App = args[0]
		}
		if scope == "" {
			sessions, err := scopeSessions(cmd.Context(), manager, "")
			if err != nil {
				return err
			}
			var names []string
			for _, s := range sessions {
				if input.App == "" || slices.ContainsFunc(s.Apps, func(a protocol.App) bool { return a.Name == input.App }) {
					names = append(names, s.Name)
				}
			}
			switch len(names) {
			case 1:
				input.Session = names[0]
			case 0:
				if input.App == "" {
					return errors.New("no development session is running; use --env prod for production")
				}
				return fmt.Errorf("app %s is not in any development session; use --env prod for production", input.App)
			default:
				return fmt.Errorf("choose a development session with --session: %s", strings.Join(names, ", "))
			}
		}
		if follow {
			return manager.StreamLogs(cmd.Context(), input, cmd.OutOrStdout())
		}
		var logs protocol.SessionLogs
		if err := manager.Call(cmd.Context(), ControlPlane(input.Session), protocol.ToolGetLogs, input, &logs); err != nil {
			return err
		}
		var lines strings.Builder
		for _, r := range logs.Records {
			if at, err := time.Parse(time.RFC3339Nano, r.Time); err == nil {
				r.Time = at.Local().Format(time.TimeOnly)
			}
			lines.WriteString(r.Line())
		}
		_, err = io.WriteString(cmd.OutOrStdout(), lines.String())
		return err
	})
	cmd.Flags().StringVar(&since, "since", "", "Start this duration ago or at this RFC 3339 time (default 15m)")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Keep showing logs as they arrive")
	return cmd
}

type sessionTarget struct {
	session protocol.SessionResponse
	index   int
}

func (t sessionTarget) app() protocol.App { return t.session.Apps[t.index] }
func (t sessionTarget) label() string     { return configurationScope(t.session.Name).label() }
func (t sessionTarget) replace(ctx context.Context, manager *Client, apps []protocol.App, remove ...string) (protocol.SessionResponse, error) {
	return replaceExecution(ctx, manager, t.session.Name, t.session, protocol.AppsRequest{Apps: protocol.WritableApps(apps)}, remove...)
}

func scopeSessions(ctx context.Context, manager *Client, scope configurationScope) ([]protocol.SessionResponse, error) {
	if scope != "" {
		s, err := manager.Session(ctx, string(scope))
		return []protocol.SessionResponse{s}, err
	}
	var list protocol.Sessions
	return list.Items, manager.Call(ctx, protocol.DevHost, protocol.ToolListSessions, struct{}{}, &list)
}

func sessionApps(cmd *cobra.Command, config *commandConfig, scope configurationScope, name string) (*Client, []sessionTarget, error) {
	if !protocol.ValidAppName(name) {
		return nil, nil, fmt.Errorf("invalid app name %q", name)
	}
	manager, err := NewClient(cmd.Context(), config.Auth)
	if err != nil {
		return nil, nil, err
	}
	sessions, err := scopeSessions(cmd.Context(), manager, scope)
	if err != nil {
		return nil, nil, err
	}
	var targets []sessionTarget
	for _, s := range sessions {
		if i := slices.IndexFunc(s.Apps, func(app protocol.App) bool { return app.Name == name }); i >= 0 {
			targets = append(targets, sessionTarget{s, i})
		}
	}
	if len(targets) == 0 {
		return nil, nil, fmt.Errorf("app %s is not in %s", name, cmp.Or(map[bool]string{true: scope.label()}[scope != ""], "any development session"))
	}
	return manager, targets, nil
}

func appSource(app protocol.App) string {
	switch {
	case app.Remote != nil:
		return "remote " + remoteHost(*app.Remote)
	case app.Release != nil && app.Release.Name != "":
		return "registry " + app.Release.Name + "@" + app.Release.Version
	case app.Source:
		return "source"
	}
	repo, dgst, _ := strings.Cut(app.Image, "@sha256:")
	return "image " + repo + "@sha256:" + dgst[:12]
}

func accessSummary(access *protocol.AppAccess) string {
	ruleText := func(rule protocol.AccessRule) string {
		text := "public"
		if rule.OAuth != nil {
			text = strings.Join(append([]string{"oauth"}, rule.OAuth.Scopes...), " ")
		}
		if rule.Callers == nil {
			return text
		}
		return text + " (callers: " + cmp.Or(strings.Join(rule.Callers, " "), "none") + ")"
	}
	var b strings.Builder
	b.WriteString(ruleText(*access.Server))
	for _, tool := range slices.Sorted(maps.Keys(access.Tools)) {
		fmt.Fprintf(&b, ", %s: %s", tool, ruleText(access.Tools[tool]))
	}
	return b.String()
}

func deniedEgress(s protocol.SessionResponse, app string) protocol.Egress {
	if i := slices.IndexFunc(s.DeniedEgress, func(d protocol.DeniedEgress) bool { return d.App == app }); i >= 0 {
		return s.DeniedEgress[i].Egress
	}
	return nil
}

func remoteHost(remote protocol.Remote) string {
	u, _ := url.Parse(remote.URL)
	return u.Host
}

func egressSummary(app protocol.App) string {
	if app.Remote != nil {
		if host := remoteHost(*app.Remote); !strings.Contains(host, ":") {
			return host + ":443"
		} else {
			return host
		}
	}
	if app.Egress == nil {
		return "any"
	}
	return cmp.Or(egressDestinations(app.Egress), "none")
}

func egressDestinations(egress protocol.Egress) string {
	dests := make([]string, len(egress))
	for i, d := range egress {
		ports := make([]string, len(d.Ports))
		for j, p := range d.Ports {
			ports[j] = strconv.Itoa(int(p))
		}
		dests[i] = d.Host + ":" + strings.Join(ports, ",")
	}
	return strings.Join(dests, " ")
}

func ceilingSummary(allow protocol.Egress) string {
	if allow == nil {
		return "none set"
	}
	var dests []string
	for _, d := range allow {
		for _, p := range d.Ports {
			dests = append(dests, net.JoinHostPort(d.Host, strconv.Itoa(int(p))))
		}
	}
	return cmp.Or(strings.Join(dests, " "), "no egress")
}
