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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v4"
	"golang.org/x/term"

	"github.com/holon-sh/cli/internal/clientutil"
	"github.com/holon-sh/cli/internal/manifest"
	"github.com/holon-sh/protocol"
	"github.com/holon-sh/protocol/recipe"
)

const (
	singleDevelopmentSession = "Without --env or --session, it targets the development session that runs the app."
	egressAllApps            = "*"
)

var appsHelp = "APP is an app in holon.yaml (or -f FILE), else the app in this folder or in ./APP. " +
	"APP=SOURCE names an app's source: a directory or the entry file in it, an MCP Registry server version URL, or an https MCP endpoint. " +
	"Without APP arguments, every app in holon.yaml runs, or without apps in holon.yaml the app in this folder or every app in the folders in it. An app is a folder with an entry file (" + strings.Join(recipe.Entries, ", ") + "), and a server.json or a go.mod, pyproject.toml or package.json that depends on an MCP server SDK.\n\n" +
	"Holon first starts an app from a directory without its settings, to read what it declares. An app declares itself in its MCP constructor or in the server.json in its folder, and not in both.\n\n" +
	"An app keeps the access rule and registries its session already has. " +
	"A new app requires sign-in, or is public on an installation without an identity provider; holon access set changes it."

var remoteURL = regexp.MustCompile(`^(?:[^/?#]*://)?(?:[^/?#]*@)?([^/?#]*)`)

func Commands() []*cobra.Command { return newCommands(commandConfig{watch: watchFiles}) }

func subcmd(use, short, example string, args cobra.PositionalArgs, run func(*cobra.Command, []string) error) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Example: example, Args: args, RunE: run}
}

func commandGroup(use, short string, commands ...*cobra.Command) *cobra.Command {
	cmd := &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() }}
	cmd.AddCommand(commands...)
	return cmd
}

func withClient(cmd *cobra.Command, config *commandConfig, fn func(*Client) error) error {
	manager, err := NewClient(cmd.Context(), config.Auth)
	if err != nil {
		return err
	}
	defer manager.Close()
	return fn(manager)
}

func newCommands(config commandConfig) []*cobra.Command {
	cmds := []*cobra.Command{
		subcmd("login [ORIGIN]", "Sign in and select a Holon installation",
			"  # Sign in and select an installation\n  holon login acme.holon.tools\n\n  # Sign in again to the selected installation\n  holon login",
			cobra.MatchAll(cobra.MaximumNArgs(1), func(cmd *cobra.Command, args []string) error {
				if len(args) == 0 {
					return nil
				}
				if cmd.Flags().Changed("origin") {
					return errors.New("login ORIGIN cannot be combined with --origin")
				}
				return cmd.Flags().Set("origin", args[0])
			}),
			func(cmd *cobra.Command, _ []string) error {
				return withClient(cmd, &config, func(manager *Client) error {
					if err := manager.loginInteractive(cmd.Context()); err != nil {
						return err
					}
					if manager.info.OAuth != nil {
						var caller protocol.Caller
						if err := manager.Call(cmd.Context(), protocol.ToolGetIdentity, struct{}{}, &caller); err != nil {
							return err
						}
						var who string
						if caller.Identity != nil {
							if caller.Identity.Profile != nil {
								who = caller.Identity.Profile.Email
							}
							who = cmp.Or(who, caller.Identity.Subject)
						}
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Signed in to %s as %s\n", manager.baseURL, who)
					}
					return manager.saveOrigin()
				})
			}),
		subcmd("logout", "Remove credentials for the selected Holon installation",
			"  # Sign out of the selected installation\n  holon logout\n\n  # Sign out of another installation\n  holon logout --origin acme.holon.tools",
			cobra.NoArgs,
			func(cmd *cobra.Command, _ []string) error {
				manager, err := newLocalAuthManager(config.Auth)
				if err != nil {
					return err
				}
				return manager.logout(cmd.Context())
			}),
		newDevCommand(&config),
		commandGroup("session", "Delete development sessions", subcmd("delete NAME", "Delete a development session", "", cobra.ExactArgs(1),
			func(cmd *cobra.Command, args []string) error {
				if !protocol.ValidSessionName(args[0]) {
					return fmt.Errorf("invalid session name %q", args[0])
				}
				return withClient(cmd, &config, func(m *Client) error { return m.DeleteSession(cmd.Context(), args[0], "", false) })
			})),
		withProject(withProgress(&cobra.Command{
			Use: "deploy [APP[=SOURCE]...]", Short: "Deploy apps to production",
			Long:    "Deploy every app, or the named apps, to production, with any app they require that is not there yet. Production apps this deploy does not name keep running; holon app remove removes one.\n\n" + appsHelp,
			Example: "  # Deploy every app in holon.yaml\n  holon deploy\n\n  # Deploy one app\n  holon deploy chat\n\n  # Deploy an app from a directory, then let anyone call it\n  holon deploy notes=../notes\n  holon access set notes public --env prod",
			RunE: func(cmd *cobra.Command, _ []string) error {
				return runDeploy(cmd.Context(), cmd.OutOrStdout(), config)
			},
		}, &config, "Deployment ready"), &config),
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
		newMemoryCommand(&config),
		newAccessCommand(&config),
		newEgressCommand(&config),
		commandGroup("registries", "Choose the MCP registries that list production apps",
			subcmd("get APP", "Show the MCP registries that list a production app",
				"  # Where an app is listed, under which name and version\n  holon registries get weather", cobra.ExactArgs(1),
				func(cmd *cobra.Command, args []string) error { return runRegistries(cmd, &config, args[0], false, nil) }),
			subcmd("set APP [REGISTRY...]", "List a production app in exactly these MCP registries, or in none",
				"  # List an app that needs sign-in in the official MCP Registry\n  holon registries set orders https://registry.modelcontextprotocol.io\n\n  # List an app in no registry\n  holon registries set demo", cobra.MinimumNArgs(1),
				func(cmd *cobra.Command, args []string) error {
					return runRegistries(cmd, &config, args[0], true, args[1:])
				}),
			subcmd("delete APP", "List a production app where the installation lists its public apps",
				"  # Return an app to the installation's registries if it is public\n  holon registries delete orders", cobra.ExactArgs(1),
				func(cmd *cobra.Command, args []string) error { return runRegistries(cmd, &config, args[0], true, nil) }),
		),
	}
	for _, cmd := range cmds {
		cmd.PersistentFlags().StringVar(&config.Auth.Origin, "origin", config.Auth.Origin, "Holon installation origin (default HOLON_ORIGIN, then origin in holon.yaml, then the saved selection)")
		cmd.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
			config.Auth.Output = cmd.ErrOrStderr()
			_, config.Auth.Interactive = terminalFile(config.Auth.Output)
			if !cmd.Flags().Changed("origin") {
				return nil
			}
			_, err := manifest.CanonicalOrigin(config.Auth.Origin)
			return err
		}
	}
	return cmds
}

func newDevCommand(config *commandConfig) *cobra.Command {
	var detached bool
	var ttl time.Duration
	var opts devOptions
	cmd := &cobra.Command{
		Use: "dev [APP[=SOURCE]...]", Short: "Run a development session",
		Long: "Run apps and their required dependencies. Each app uses its mount, /<app-name>/ by default, on the session host. " +
			"Every change type-checks the app as holon deploy does, and prints flong's findings in the tools it lists. An app that holon deploy would refuse runs all the same. " +
			"A failed install or build prints the last lines of its output. " +
			"Use --verbose to show all build output, timings, app logs, and MCP calls. " +
			"You can also view app logs and MCP calls with holon logs.\n\n" + appsHelp,
		Example: "  # Run every app in holon.yaml\n  holon dev\n\n  # Run an app and the apps it requires\n  holon dev chat\n\n  # Run an app from a directory, an MCP Registry server version URL, or an https MCP endpoint\n  holon dev chat=../chat\n  holon dev hf=https://huggingface.co/mcp\n\n  # Exit once the session is ready and print it as JSON\n  holon dev --detach --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, flag := range []string{"json", "ttl", "session"} {
				if !detached && cmd.Flags().Changed(flag) {
					return fmt.Errorf("--%s requires --detach", flag)
				}
			}
			if detached {
				if cmd.Flags().Changed("session") && !protocol.ValidSessionName(opts.session) {
					return fmt.Errorf("invalid session name %q", opts.session)
				}
				if ttl < time.Second || ttl > protocol.MaxTTLSeconds*time.Second || ttl%time.Second != 0 {
					return errors.New("--ttl must be whole seconds between 1s and 168h")
				}
				opts.ttl = new(int64(ttl / time.Second))
			}
			return runDev(cmd.Context(), cmd.OutOrStdout(), cmd.ErrOrStderr(), *config, opts)
		},
	}
	cmd.Flags().BoolVar(&detached, "detach", false, "Exit after readiness and retain the session until its fixed expiry")
	cmd.Flags().BoolVar(&opts.json, "json", false, "Write the ready API session, with the apps that serve a page, as JSON, and each app's progress as lines of JSON on stderr (requires --detach)")
	cmd.Flags().DurationVar(&ttl, "ttl", 24*time.Hour, "Detached session lifetime (whole seconds, at most 168h)")
	cmd.Flags().StringVar(&opts.session, "session", "", "Name the detached session to create, or to update in place (requires --detach)")
	return withProject(withProgress(cmd, config, "Done"), config)
}

func newLogsCommand(config *commandConfig) *cobra.Command {
	var request logsRequest
	var follow bool
	cmd := withScope(&cobra.Command{
		Use: "logs [APP]", Short: "Show what apps write to stdout and stderr, and each MCP call", Args: cobra.MaximumNArgs(1),
		Long:    "Show what an app, or every app, writes to stdout and stderr, with Holon's record of each MCP call. " + singleDevelopmentSession,
		Example: "  # The development session's logs\n  holon logs chat\n\n  # Production, from the last hour on, then as they arrive\n  holon logs chat --env prod --since 1h -f\n\n  # Filter by trace ID or substring\n  holon logs chat --trace 0123456789abcdef0123456789abcdef --text timeout\n\n  # Every app in one development session\n  holon logs --session my-session",
	}, func(cmd *cobra.Command, _ []string, scope configurationScope) error {
		if request.Limit < 1 {
			return errors.New("--limit must be at least 1")
		}
		return withClient(cmd, config, func(manager *Client) error {
			request.Session, request.App = string(scope), cmd.Flags().Arg(0)
			if scope == "" {
				session, err := developmentSession(cmd.Context(), manager, request.App)
				if err != nil {
					return err
				}
				request.Session = session.Name
			}
			return manager.logs(cmd.Context(), request, follow, cmd.OutOrStdout(), cmd.ErrOrStderr())
		})
	})
	cmd.Flags().StringVar(&request.Since, "since", "", "Start this duration ago or at this RFC 3339 time (default 15m)")
	cmd.Flags().StringVar(&request.Before, "before", "", "Read records strictly before this RFC 3339 time")
	cmd.Flags().IntVar(&request.Limit, "limit", maxLogPage, "Maximum number of log records to return")
	cmd.Flags().StringVar(&request.TraceID, "trace", "", "Show only records for this trace ID")
	cmd.Flags().StringVar(&request.Text, "text", "", "Show only records whose body contains this text")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Keep showing logs as they arrive")
	cmd.MarkFlagsMutuallyExclusive("follow", "before")
	return cmd
}

type configurationScope string

func withEnvironment(cmd *cobra.Command, run func(*cobra.Command, []string, configurationScope) error) *cobra.Command {
	var environment string
	cmd.Flags().StringVar(&environment, "env", "dev", "Target environment: dev or prod")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		switch environment {
		case "dev":
			return run(cmd, args, "")
		case "prod":
			return run(cmd, args, protocol.ProductionName)
		}
		return errors.New("--env must be dev or prod")
	}
	return cmd
}

func withScope(cmd *cobra.Command, run func(*cobra.Command, []string, configurationScope) error) *cobra.Command {
	var session string
	cmd = withEnvironment(cmd, func(cmd *cobra.Command, args []string, scope configurationScope) error {
		if session != "" && !protocol.ValidSessionName(session) {
			return errors.New("--session requires a development session name")
		}
		return run(cmd, args, cmp.Or(scope, configurationScope(session)))
	})
	cmd.Flags().StringVar(&session, "session", "", "Target development session by name")
	cmd.MarkFlagsMutuallyExclusive("env", "session")
	return cmd
}

func (scope configurationScope) label() string {
	switch scope {
	case protocol.ProductionName:
		return "production"
	case "":
		return "development"
	}
	return "dev session " + string(scope)
}

func newValuesCommand(config *commandConfig, kind, sample string, set *cobra.Command, value func(*cobra.Command, []string) (string, error)) *cobra.Command {
	set.Short = "set a " + kind + " value for an app"
	action := func(cmd *cobra.Command, value func(*cobra.Command, []string) (string, error)) *cobra.Command {
		return withScope(cmd, func(cmd *cobra.Command, args []string, scope configurationScope) error {
			app, variable := args[0], args[1]
			if !protocol.ValidAppName(app) {
				return fmt.Errorf("invalid app name %q", app)
			}
			if !protocol.ValidEnvName(variable) {
				return fmt.Errorf("invalid variable name %q", variable)
			}
			req := protocol.VariableRequest{Session: string(scope), Apps: []string{app}, Kind: kind, Variable: variable}
			var input any = req
			tool, verb := protocol.ToolDeleteValue, "Deleted"
			if value != nil {
				v, err := value(cmd, args)
				if err != nil {
					return err
				}
				if !protocol.ValidInputValue(v) {
					return errors.New("value must be single-line text without NUL characters")
				}
				input, tool, verb = protocol.SetValueRequest{VariableRequest: req, Value: &v}, protocol.ToolSetValue, "Stored"
			}
			return withClient(cmd, config, func(manager *Client) error {
				if err := manager.Call(cmd.Context(), tool, input, &struct{}{}); err != nil {
					return err
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s for %s in %s on %s. Apps pick this up on their next deploy or the next time holon dev starts.\n",
					verb, kind, variable, app, scope.label(), manager.baseURL)
				return err
			})
		})
	}
	list := withScope(&cobra.Command{
		Use: "list [APP]", Short: "list " + kind + " values", Args: cobra.MaximumNArgs(1),
		Example: scopedExample("List the "+kind+" values for development", "holon "+kind+" list"),
	}, func(cmd *cobra.Command, args []string, scope configurationScope) error {
		if len(args) > 0 && !protocol.ValidAppName(args[0]) {
			return fmt.Errorf("invalid app name %q", args[0])
		}
		return withClient(cmd, config, func(manager *Client) error {
			var listed protocol.ConfigValues
			if err := manager.Call(cmd.Context(), protocol.ToolListValues, protocol.SessionRequest{Session: string(scope)}, &listed); err != nil {
				return err
			}
			row := func(cols ...string) string {
				if kind != "config" {
					cols = slices.Delete(cols, 3, 4)
				}
				for i, c := range cols {
					if strings.ContainsFunc(c, unicode.IsControl) {
						cols[i] = strconv.Quote(c)
					}
				}
				return strings.Join(cols, "\t")
			}
			return writeTable(cmd.OutOrStdout(), row("SCOPE", "APP", "VARIABLE", "VALUE", "UPDATED", "UPDATED BY"), func(table io.Writer) {
				for _, v := range listed.Values {
					if v.Kind == kind && (len(args) == 0 || slices.Contains(v.Apps, args[0])) {
						_, _ = fmt.Fprintln(table, row(cmp.Or(v.Session, "development"), cmp.Or(strings.Join(v.Apps, ","), "-"), v.Variable, *cmp.Or(v.Value, new("")), cmp.Or(v.UpdatedAt, "-"), cmp.Or(v.UpdatedBy, "-")))
					}
				}
			})
		})
	})
	return commandGroup(kind, "Manage the "+kind+" values each app receives",
		list,
		action(set, value),
		action(&cobra.Command{
			Use: "delete APP VARIABLE", Short: "delete a " + kind + " value of an app", Args: cobra.ExactArgs(2),
			Example: scopedExample("Delete the "+kind+" "+sample+" of the app chat for development", "holon "+kind+" delete chat "+sample),
		}, nil),
	)
}

func readSecret(cmd *cobra.Command, args []string) (string, error) {
	in := cmd.InOrStdin()
	var secret []byte
	var err error
	if file, ok := terminalFile(in); ok {
		stderr := cmd.ErrOrStderr()
		if _, err := fmt.Fprintf(stderr, "Paste %s: ", args[1]); err != nil {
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

func scopedExample(title, command string) string {
	return fmt.Sprintf("  # %s\n  %s\n\n  # Production, or one development session\n  %s --env prod\n  %s --session my-session", title, command, command, command)
}

func withProject(cmd *cobra.Command, config *commandConfig) *cobra.Command {
	cmd.Flags().StringVarP(&config.Auth.file, "file", "f", config.Auth.file, "App manifest file (default holon.yaml or holon.yml)")
	cmd.PreRunE = func(_ *cobra.Command, args []string) error {
		manifest, err := resolveManifestFile(config.Auth.file, ".")
		if err == nil {
			config.apps, err = manifest.selectApps(args)
			config.manifest = manifest
		}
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
		raw, _ := cmd.Flags().GetBool("json")
		output, renderedOut := newProgressOutput(stdout, stderr, verbose, raw)
		config.output, config.Auth.Output = output, output
		cmd.SetOut(renderedOut)
		cmd.SetErr(output)
		defer func() { output.finish(cmp.Or(result, cmd.Context().Err()), message) }()
		return run(cmd, args)
	}
	return cmd
}

func writeTable(out io.Writer, header string, write func(io.Writer)) error {
	table := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(table, header)
	write(table)
	return table.Flush()
}

func newAppCommand(config *commandConfig) *cobra.Command {
	remove := withProgress(withScope(&cobra.Command{Use: "remove APP", Short: "Remove an app from a deployment", Args: cobra.ExactArgs(1),
		Long:    "Remove an app. " + singleDevelopmentSession,
		Example: "  # Remove an app from its development session\n  holon app remove chat\n\n  # Remove an app from production\n  holon app remove chat --env prod\n\n  # Remove an app from one development session\n  holon app remove chat --session my-session"},
		func(cmd *cobra.Command, args []string, scope configurationScope) error {
			return withSessionApp(cmd, config, scope, args[0], func(manager *Client, target sessionTarget) error {
				accepted, err := target.replace(cmd.Context(), manager, []protocol.App{}, args...)
				if err == nil {
					_, err = waitSessionReady(cmd.Context(), manager, accepted, config.output, []protocol.App{target.app})
					err = updateError(err)
				}
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Removed %s from %s.\n", args[0], target.label())
				return err
			})
		}), config, "Done")
	return commandGroup("app", "Inspect and remove deployed apps",
		withScope(&cobra.Command{Use: "list", Short: "List apps with their source, access and egress", Args: cobra.NoArgs,
			Example: scopedExample("List the apps of every development session", "holon app list")},
			func(cmd *cobra.Command, _ []string, scope configurationScope) error {
				return withClient(cmd, config, func(manager *Client) error {
					sessions, err := scopeSessions(cmd.Context(), manager, scope)
					if err != nil {
						return err
					}
					now := time.Now()
					var notices []string
					env := func(prod bool) string {
						if prod {
							return "prod"
						}
						return "dev"
					}
					err = writeTable(cmd.OutOrStdout(), "SESSION\tENV\tEXPIRES\tAPP\tURL\tSOURCE\tACCESS\tEGRESS\tRESTRICTED", func(table io.Writer) {
						for _, s := range sessions {
							notices = append(notices, s.Compute.lines("")...)
							expires := "-"
							if expiry, err := time.Parse(time.RFC3339, s.ExpiresAt); err == nil {
								expires = strings.TrimSuffix(max(expiry.Sub(now), time.Minute).Round(time.Minute).String(), "0s")
							}
							if len(s.Apps) == 0 {
								_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t-\n", s.Name, env(s.Name == protocol.ProductionName), expires)
								continue
							}
							for _, app := range s.Apps {
								url := "-"
								if i := slices.IndexFunc(s.Endpoints, func(e protocol.SessionEndpoint) bool { return e.Name == app.Name }); i >= 0 {
									url = s.Endpoints[i].URL
								}
								_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.Name, env(s.Name == protocol.ProductionName || app.Inherited), expires, app.Name, url,
									appSource(servingApp(s.SessionResponse, app)), accessSummary(app.Access), egressSummary(app), deniedEgress(s.SessionResponse, app.Name))
							}
						}
					})
					if err == nil && len(notices) > 0 {
						_, err = fmt.Fprintln(cmd.OutOrStdout(), "\n"+strings.Join(notices, "\n"))
					}
					return err
				})
			}),
		withScope(&cobra.Command{Use: "get APP", Short: "Print an app's declaration as YAML", Args: cobra.ExactArgs(1),
			Long:    "Print an app's declaration, and as serving the image that serves if it is another one, such as after a deploy that failed. " + singleDevelopmentSession,
			Example: scopedExample("Print an app's declaration from its development session", "holon app get chat")},
			func(cmd *cobra.Command, args []string, scope configurationScope) error {
				return withSessionApp(cmd, config, scope, args[0], func(_ *Client, target sessionTarget) error {
					serving := servingApp(target.session, target.app).Image
					if serving == target.app.Image {
						serving = ""
					}
					raw, _ := json.Marshal(struct {
						protocol.App
						Serving          string   `json:"serving,omitempty"`
						EgressRestricted string   `json:"egressRestricted,omitempty"`
						Notices          []string `json:"notices,omitempty"`
					}{target.app, serving, deniedEgress(target.session, args[0]), target.notices})
					var doc any
					_ = json.Unmarshal(raw, &doc)
					data, err := yaml.Marshal(doc)
					if err != nil {
						return err
					}
					_, err = cmd.OutOrStdout().Write(data)
					return err
				})
			}),
		remove,
	)
}

func newMemoryCommand(config *commandConfig) *cobra.Command {
	action := func(cmd *cobra.Command) *cobra.Command {
		cmd.Long = cmd.Short + ". It applies to every development session, including ones that start later. " +
			"Production takes its memory from the installation's Helm values."
		return withEnvironment(cmd, func(cmd *cobra.Command, args []string, scope configurationScope) error {
			app, memory := args[0], cmd.Flags().Arg(1)
			if !protocol.ValidAppName(app) {
				return fmt.Errorf("invalid app name %q", app)
			}
			if scope == protocol.ProductionName {
				return fmt.Errorf("production takes its memory from the installation's Helm values, such as --set apps.memory.%s=2Gi", app)
			}
			input := map[string]string{"app": app, "memory": strings.TrimSuffix(memory, "B")}
			if len(args) > 1 && input["memory"] == "" {
				return errors.New("the memory is empty; holon memory delete returns an app to the default")
			}
			return withClient(cmd, config, func(manager *Client) error {
				if err := manager.Call(cmd.Context(), "set_app_memory", input, &struct{}{}); err != nil {
					return err
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s has %s memory in every development session on %s. Sessions that run it restart it.\n",
					app, cmp.Or(memory, "default"), manager.baseURL)
				return err
			})
		})
	}
	return commandGroup("memory", "Manage how much memory each app has",
		action(&cobra.Command{
			Use: "set APP SIZE", Short: "Set the memory of an app", Args: cobra.ExactArgs(2),
			Example: "  # Give an app 1 GiB in every development session\n  holon memory set chat 1GiB",
		}),
		action(&cobra.Command{
			Use: "delete APP", Short: "Return an app to the default memory", Args: cobra.ExactArgs(1),
			Example: "  # Return an app to the default in every development session\n  holon memory delete chat",
		}),
	)
}

func newAccessCommand(config *commandConfig) *cobra.Command {
	var callers []string
	var anyCaller bool
	set := withScope(&cobra.Command{
		Use: "set APP[/TOOL] public|oauth [SCOPE...]", Short: "Replace an app's server rule, or one tool's rule", Args: cobra.MinimumNArgs(2),
		Long: "Replace the server rule of APP, or the rule of APP/TOOL. A tool rule replaces the server rule for that tool. " +
			"The rule keeps the apps that may call it unless --callers or --any-caller names them again. " + singleDevelopmentSession,
		Example: "  # Require sign-in for an app in its development session, with or without scopes\n  holon access set chat oauth\n  holon access set chat oauth app:chat:read\n\n  # Let anyone call an app in production, without signing in\n  holon access set chat public --env prod\n\n  # Replace the rule of one tool\n  holon access set chat/send_message oauth app:chat:write\n\n  # Let only the finance app call agent; --callers '' lets no app call, --any-caller lets every app call\n  holon access set agent public --callers finance\n\n  # Production, or one development session\n  holon access set chat oauth --env prod\n  holon access set chat oauth --session my-session",
	}, func(cmd *cobra.Command, args []string, scope configurationScope) error {
		rule := protocol.AccessRule{Callers: callers}
		switch {
		case args[1] == "oauth":
			rule.OAuth = &protocol.OAuthRequirement{Scopes: args[2:]}
		case args[1] != "public":
			return errors.New("access must be public or oauth")
		case len(args) > 2:
			return errors.New("public access takes no scopes")
		}
		named := cmd.Flags().Changed("callers") || anyCaller
		return updateAccess(cmd, config, scope, args[0], func(access *protocol.AppAccess, tool string) error {
			if tool == "" {
				if !named {
					rule.Callers = access.Server.Callers
				}
				access.Server = &rule
			} else {
				if !named {
					rule.Callers = access.Tools[tool].Callers
				}
				if access.Tools == nil {
					access.Tools = map[string]protocol.AccessRule{}
				}
				access.Tools[tool] = rule
			}
			return nil
		})
	})
	set.Flags().StringSliceVar(&callers, "callers", nil, "Let only these apps call: APP,...; '' lets no app call")
	set.Flags().BoolVar(&anyCaller, "any-caller", false, "Let every app call")
	set.MarkFlagsMutuallyExclusive("callers", "any-caller")
	return commandGroup("access", "Set the access rules of deployed apps", set,
		withScope(&cobra.Command{
			Use: "delete APP/TOOL", Short: "Delete a tool rule so the tool follows the server rule", Args: cobra.ExactArgs(1),
			Long:    "Delete a tool rule so the tool follows the server rule. " + singleDevelopmentSession,
			Example: scopedExample("Make a tool follow its app's rule again in its development session", "holon access delete chat/send_message"),
		}, func(cmd *cobra.Command, args []string, scope configurationScope) error {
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
		}),
	)
}

func updateAccess(cmd *cobra.Command, config *commandConfig, scope configurationScope, target string, change func(*protocol.AppAccess, string) error) error {
	name, tool, _ := strings.Cut(target, "/")
	return withSessionApp(cmd, config, scope, name, func(manager *Client, t sessionTarget) error {
		access := *t.app.Access
		access.Tools = maps.Clone(access.Tools)
		if err := change(&access, tool); err != nil {
			return fmt.Errorf("%s: %w", t.label(), err)
		}
		t.app.Access = &access
		if _, err := t.replace(cmd.Context(), manager, []protocol.App{t.app}); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s access in %s: %s\n", name, t.label(), accessSummary(t.app.Access))
		return nil
	})
}

func newEgressCommand(config *commandConfig) *cobra.Command {
	return commandGroup("egress", "Manage the installation's egress ceiling",
		subcmd("get APP|'*'", "Show an app's egress ceiling, or the installation-wide one",
			"  # An app's egress ceiling\n  holon egress get chat\n\n  # The installation-wide ceiling\n  holon egress get '*'", cobra.ExactArgs(1),
			func(cmd *cobra.Command, args []string) error { return runEgress(cmd, config, args[0], nil) }),
		subcmd("set APP|'*' [HOST:PORT...]", "Limit an app's egress to the destinations, or to none",
			"  # Limit an app to the destinations\n  holon egress set chat api.example.com:443 db.example.com:5432\n\n  # Allow no egress\n  holon egress set chat\n\n  # The installation-wide ceiling\n  holon egress set '*' api.example.com:443", cobra.MinimumNArgs(1),
			func(cmd *cobra.Command, args []string) error {
				allow := protocol.Egress{}
				for _, dest := range args[1:] {
					host, port, err := net.SplitHostPort(dest)
					if err != nil {
						return err
					}
					number, err := strconv.ParseInt(port, 10, 32)
					if err != nil {
						return fmt.Errorf("port in %q must be an integer", dest)
					}
					allow = append(allow, protocol.EgressDestination{Host: host, Ports: []int32{int32(number)}})
				}
				normalized, err := allow.Normalize()
				if err != nil {
					return err
				}
				return runEgress(cmd, config, args[0], &protocol.AppEgressPolicy{Allow: normalized})
			}),
		subcmd("delete APP|'*'", "Remove an app's egress ceiling",
			"  # Remove an app's ceiling\n  holon egress delete chat\n\n  # Remove the installation-wide ceiling\n  holon egress delete '*'", cobra.ExactArgs(1),
			func(cmd *cobra.Command, args []string) error {
				return runEgress(cmd, config, args[0], &protocol.AppEgressPolicy{})
			}),
	)
}

func runEgress(cmd *cobra.Command, config *commandConfig, app string, policy *protocol.AppEgressPolicy) error {
	if app != egressAllApps && !protocol.ValidAppName(app) {
		return fmt.Errorf("invalid app name %q", app)
	}
	return withClient(cmd, config, func(client *Client) error {
		var result protocol.EgressResponse
		err := client.Call(cmd.Context(), protocol.ToolGetEgress, protocol.EgressRequest{App: app}, &result)
		if err == nil && policy != nil {
			input := protocol.SetEgressRequest{
				App: app, Policy: *policy, ExpectedRevision: result.Revision, CreateOnly: result.Revision == "",
			}
			result = protocol.EgressResponse{}
			err = client.Call(cmd.Context(), protocol.ToolSetEgress, input, &result)
		}
		if err != nil {
			return err
		}
		status := "applying"
		switch {
		case result.Status.Degraded:
			status = "degraded: " + result.Status.Message
		case result.Status.Reconciled && result.Status.RolloutComplete:
			status = "applied"
		}
		ceiling := "none set"
		if result.Allow != nil {
			ceiling = cmp.Or(strings.Join(result.Allow.Endpoints(), " "), "no egress")
		}
		return writeTable(cmd.OutOrStdout(), "APP\tCEILING\tSTATUS", func(table io.Writer) {
			_, _ = fmt.Fprintf(table, "%s\t%s\t%s\n", result.App, ceiling, status)
		})
	})
}

func runRegistries(cmd *cobra.Command, config *commandConfig, name string, update bool, registries []string) error {
	if err := protocol.ValidateRegistries(registries); err != nil {
		return err
	}
	return withSessionApp(cmd, config, protocol.ProductionName, name, func(manager *Client, target sessionTarget) error {
		session := target.session
		if update {
			target.app.Registries = registries
			var err error
			if session, err = target.replace(cmd.Context(), manager, []protocol.App{target.app}); err != nil {
				return err
			}
		}
		return writeTable(cmd.OutOrStdout(), "APP\tNAME\tVERSION\tREGISTRY", func(table io.Writer) {
			listing := protocol.Listing{Name: "-", Version: "-", Registries: []string{"-"}}
			if i := slices.IndexFunc(session.Listings, func(l protocol.Listing) bool { return l.App == name }); i >= 0 {
				listing = session.Listings[i]
			}
			for _, r := range listing.Registries {
				_, _ = fmt.Fprintf(table, "%s\t%s\t%s\t%s\n", name, listing.Name, listing.Version, r)
			}
		})
	})
}

type sessionTarget struct {
	session protocol.SessionResponse
	app     protocol.App
	notices []string
}

func (t sessionTarget) label() string { return configurationScope(t.session.Name).label() }

func (t sessionTarget) replace(ctx context.Context, manager *Client, apps []protocol.App, remove ...string) (protocol.SessionResponse, error) {
	return replaceExecution(ctx, manager, t.session.Name, t.session, protocol.AppsRequest{Apps: protocol.WritableApps(apps)}, remove...)
}

func scopeSessions(ctx context.Context, manager *Client, scope configurationScope) ([]sessionAnswer, error) {
	if scope != "" {
		s, err := manager.awaitSession(ctx, string(scope), "")
		return []sessionAnswer{s}, err
	}
	var list struct {
		Items []sessionAnswer `json:"items"`
	}
	err := manager.Call(ctx, protocol.ToolListSessions, struct{}{}, &list)
	return slices.DeleteFunc(list.Items, func(s sessionAnswer) bool { return s.Name == protocol.ProductionName }), err
}

// developmentSession returns the one development session that runs app or, for an empty app, the only session.
func developmentSession(ctx context.Context, manager *Client, app string) (sessionAnswer, error) {
	sessions, err := scopeSessions(ctx, manager, "")
	if err != nil {
		return sessionAnswer{}, err
	}
	var match sessionAnswer
	var names []string
	for _, s := range sessions {
		if app == "" || slices.ContainsFunc(s.Apps, func(a protocol.App) bool { return !a.Inherited && a.Name == app }) {
			match, names = s, append(names, s.Name)
		}
	}
	switch {
	case len(names) == 1:
		return match, nil
	case len(names) > 1:
		return sessionAnswer{}, fmt.Errorf("choose a development session with --session: %s", strings.Join(names, ", "))
	case app == "":
		return sessionAnswer{}, errors.New("no development session is running; use --env prod for production")
	}
	return sessionAnswer{}, fmt.Errorf("app %s is not in any development session; use --env prod for production", app)
}

func withSessionApp(cmd *cobra.Command, config *commandConfig, scope configurationScope, name string, fn func(*Client, sessionTarget) error) error {
	if !protocol.ValidAppName(name) {
		return fmt.Errorf("invalid app name %q", name)
	}
	return withClient(cmd, config, func(manager *Client) error {
		var s sessionAnswer
		var err error
		if scope == "" {
			s, err = developmentSession(cmd.Context(), manager, name)
		} else {
			s, err = manager.awaitSession(cmd.Context(), string(scope), "")
		}
		if err != nil {
			return err
		}
		i := slices.IndexFunc(s.Apps, func(a protocol.App) bool { return a.Name == name })
		if i < 0 {
			return fmt.Errorf("app %s is not in %s", name, scope.label())
		}
		return fn(manager, sessionTarget{s.SessionResponse, s.Apps[i], s.Compute.lines(name)})
	})
}

// servingApp is app as session serves it, such as before a deploy that failed, or app itself if session reports no other.
func servingApp(session protocol.SessionResponse, app protocol.App) protocol.App {
	i := slices.IndexFunc(session.Releases, func(r protocol.InstalledRelease) bool { return r.Name == app.Name && r.Installed != nil })
	if i < 0 || app.Inherited {
		return app
	}
	return *session.Releases[i].Installed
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
	repo, digest, _ := strings.Cut(app.Image, "@sha256:")
	return "image " + repo + "@sha256:" + digest[:12]
}

func accessSummary(access *protocol.AppAccess) string {
	parts := []string{accessRule(*access.Server)}
	for _, tool := range slices.Sorted(maps.Keys(access.Tools)) {
		parts = append(parts, tool+": "+accessRule(access.Tools[tool]))
	}
	return strings.Join(parts, ", ")
}

func accessRule(rule protocol.AccessRule) string {
	text := "public"
	if rule.OAuth != nil {
		text = strings.Join(append([]string{"oauth"}, rule.OAuth.Scopes...), " ")
	}
	if rule.Callers == nil {
		return text
	}
	return text + " (callers: " + cmp.Or(strings.Join(rule.Callers, " "), "none") + ")"
}

// remoteHost cuts the host, without any user info, out of the URL's text, because the URL may have placeholders that no
// URL parser takes.
func remoteHost(remote protocol.Remote) string { return remoteURL.FindStringSubmatch(remote.URL)[1] }

func egressSummary(app protocol.App) string {
	if app.Remote != nil {
		host := remoteHost(*app.Remote)
		if host == "" || host[0] == ':' {
			return ""
		}
		if _, port, _ := net.SplitHostPort(host); port != "" {
			return host
		}
		return strings.TrimSuffix(host, ":") + ":443"
	}
	if app.Egress == nil {
		return "any"
	}
	return cmp.Or(strings.Join(app.Egress.Endpoints(), " "), "none")
}

func deniedEgress(session protocol.SessionResponse, app string) string {
	if i := slices.IndexFunc(session.DeniedEgress, func(d protocol.DeniedEgress) bool { return d.App == app }); i >= 0 {
		return strings.Join(session.DeniedEgress[i].Egress.Endpoints(), " ")
	}
	return ""
}
