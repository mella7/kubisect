// Package cli is the command line of kubisect.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/mella7/kubisect/internal/delta"
	"github.com/mella7/kubisect/internal/engine"
	"github.com/mella7/kubisect/internal/lab"
	"github.com/mella7/kubisect/internal/manifest"
	"github.com/mella7/kubisect/internal/mcpserver"
	"github.com/mella7/kubisect/internal/redact"
	"github.com/mella7/kubisect/internal/report"
	"github.com/mella7/kubisect/internal/sandbox"
)

// Version is set when a release is built.
var Version = "dev"

// The exit codes, so that scripts can tell the outcomes apart.
const (
	exitFound     = 0
	exitError     = 1
	exitNoFailure = 3 // the bad config works, or there is nothing to test
	exitGoodFails = 4
	exitStopped   = 5
)

var exitCodes = map[engine.Status]int{
	engine.Found: exitFound, engine.BadWorks: exitNoFailure, engine.Identical: exitNoFailure,
	engine.Untestable: exitNoFailure, engine.GoodFails: exitGoodFails, engine.Stopped: exitStopped,
}

type app struct {
	in       io.Reader
	out, err io.Writer
	open     func(context.Context, lab.Options) (*lab.Lab, error)
	remove   func(name string) (bool, error)
}

// Execute runs the command line of the process and returns its exit code.
func Execute() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop) // the first Ctrl-C ends the search, a second one the program
	a := app{in: os.Stdin, out: os.Stdout, err: os.Stderr, open: lab.Open, remove: sandbox.Delete}
	return a.run(ctx, os.Args[1:])
}

// exit is an outcome that is no error and still has an exit code.
type exit int

func (e exit) Error() string { return fmt.Sprintf("exit code %d", int(e)) }

func (a app) run(ctx context.Context, args []string) int {
	root := &cobra.Command{
		Use:   "kubisect",
		Short: "Find the change that broke your Kubernetes app, by experiment",
		Long: `kubisect compares two versions of an app's manifests, one that works and one that does not,
and finds the differences that break it. It does not guess: it runs the app again and again in
a throwaway kind cluster, with fewer and fewer of the differences in it.

  kubisect fix staging.yaml prod.yaml
  kubisect fix <(helm template shop . -f staging.yaml) <(helm template shop . -f prod.yaml)

It never touches your own clusters. Pods in the throwaway cluster have no access to the
network outside of it, unless you allow that.`,
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	root.CompletionOptions.HiddenDefaultCmd = true
	root.AddCommand(a.searchCommand(false), a.searchCommand(true), a.diffCommand(), a.mcpCommand(), a.cleanCommand(), a.versionCommand())
	root.SetArgs(args)
	root.SetIn(a.in)
	root.SetOut(a.out)
	root.SetErr(a.err)

	err := root.ExecuteContext(ctx)
	var outcome exit
	switch {
	case err == nil:
		return 0
	case errors.As(err, &outcome):
		return int(outcome)
	}
	fmt.Fprintln(a.err, "kubisect:", err)
	return exitError
}

// twoConfigs is the check for commands that compare.
func twoConfigs(cmd *cobra.Command, args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("this needs two configs, as in \"kubisect %s GOOD BAD\": a file, a folder, or - for standard input", cmd.Name())
	}
	return nil
}

// settings are the flags of the commands that run experiments.
type settings struct {
	lab     lab.Options
	shared  []string
	format  string
	outFile string
}

func (s *settings) addTo(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringArrayVar(&s.shared, "with", nil, "manifests that both sides need and do not have, such as a test database")
	f.StringVar(&s.lab.Check, "check", "", "shell command that must succeed when the app works, with KUBECONFIG set to the test cluster")
	f.DurationVar(&s.lab.Engine.Timeout, "timeout", engine.DefaultTimeout, "longest time the app may take to come up, without pulling images")
	f.DurationVar(&s.lab.Engine.Watch, "watch", engine.DefaultWatch, "how long the bad config has to run before it counts as working")
	f.IntVar(&s.lab.Engine.MaxRuns, "max-runs", 100, "stop after this many experiments, 0 for no limit")
	f.BoolVar(&s.lab.Engine.AllowEgress, "allow-egress", false, "let the pods reach the network outside of the test cluster")
	f.BoolVar(&s.lab.Sandbox.Keep, "keep", false, "keep the test cluster, so that the next run starts at once")
	f.StringVar(&s.lab.Sandbox.Name, "sandbox", sandbox.DefaultName, "name of the test cluster")
	f.StringVar(&s.lab.Sandbox.NodeImage, "node-image", "", "kind node image, which decides the Kubernetes version (default is that of kind)")
}

func (a app) searchCommand(fix bool) *cobra.Command {
	var s settings
	cmd := &cobra.Command{
		Use:   "find GOOD BAD",
		Short: "Find the differences that break the app",
		Args:  twoConfigs,
		RunE: func(cmd *cobra.Command, args []string) error {
			s.lab.Engine.Fix = fix
			return a.search(cmd.Context(), s, args[0], args[1])
		},
	}
	if fix {
		cmd.Use, cmd.Short = "fix GOOD BAD", "Find what breaks the app, then test repairs and show the best one"
		cmd.Flags().StringVar(&s.outFile, "out", "", "write the bad config with the best fix in it to this file")
	}
	s.addTo(cmd)
	cmd.Flags().StringVarP(&s.format, "output", "o", "text", "text, json or markdown")
	return cmd
}

func (a app) search(ctx context.Context, s settings, goodPath, badPath string) error {
	if s.format != "text" && s.format != "json" && s.format != "markdown" {
		return fmt.Errorf("unknown output format %q, use text, json or markdown", s.format)
	}
	if _, err := os.Stat(s.outFile); s.outFile != "" && err == nil {
		return fmt.Errorf("%s exists already, pick another name for the fixed config", s.outFile)
	}
	good, bad, err := lab.Load(goodPath, badPath, s.shared, a.in)
	if err != nil {
		return err
	}
	hide := redact.New(good, bad)
	show := newProgress(a.err, hide)

	result, cleanUp, err := a.experiment(ctx, s, good, bad, show)
	defer cleanUp() // takes a while, the answer comes first
	show.clear()
	if err != nil {
		return err
	}
	if err := a.print(report.New(result, hide), s.format); err != nil {
		return err
	}
	if s.outFile != "" && result.Fixed != nil {
		if err := os.WriteFile(s.outFile, []byte(result.Fixed.YAML()), 0o600); err != nil {
			return err
		}
		show.say("wrote the fixed config to " + s.outFile)
	} else if s.outFile != "" {
		show.say("there is no fixed config to write")
	}
	if code := exitCodes[result.Status]; code != exitFound {
		return exit(code)
	}
	return nil
}

func (a app) experiment(ctx context.Context, s settings, good, bad *manifest.Set, show *progress) (result *engine.Report, cleanUp func(), err error) {
	cleanUp = func() {}
	if same := (&engine.Engine{Knows: func(manifest.Key) bool { return true }}).Start(good, bad); len(same.Differences()) == 0 {
		result, err = same.Find(ctx) // no cluster needed for that
		return result, cleanUp, err
	}
	s.lab.Sandbox.Log = show.say
	l, err := a.open(ctx, s.lab)
	if err != nil {
		return nil, cleanUp, err
	}
	cleanUp = func() {
		if err := l.Close(); err != nil {
			show.say("could not clean up: " + err.Error())
		}
	}
	session := l.Start(ctx, good, bad, show.step)
	show.say(report.Count(len(session.Differences()), "difference") + ", looking for the ones that matter")
	result, err = session.Find(ctx)
	return result, cleanUp, err
}

func (a app) print(document report.Document, format string) error {
	var err error
	switch format {
	case "json":
		encoder := json.NewEncoder(a.out)
		encoder.SetIndent("", "  ")
		encoder.SetEscapeHTML(false)
		err = encoder.Encode(document)
	case "markdown":
		_, err = io.WriteString(a.out, document.Markdown())
	default:
		_, err = io.WriteString(a.out, "\n"+document.Text(wantsColors(a.out)))
	}
	return err
}

func (a app) diffCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "diff GOOD BAD",
		Short: "List the differences the way kubisect sees them, without running anything",
		Args:  twoConfigs,
		RunE: func(_ *cobra.Command, args []string) error {
			good, bad, err := lab.Load(args[0], args[1], nil, a.in)
			if err != nil {
				return err
			}
			hide := redact.New(good, bad)
			manifest.Align(good, bad)
			changes := delta.Compare(good, bad).Changes()
			for _, c := range report.Changes(changes, hide) {
				fmt.Fprintln(a.out, c)
			}
			fmt.Fprintln(a.out, report.Count(len(changes), "difference"))
			return nil
		},
	}
}

func (a app) mcpCommand() *cobra.Command {
	var s settings
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Let a coding agent use kubisect, as an MCP server on standard input and output",
		Long: `Let a coding agent use kubisect, as an MCP server on standard input and output.

  claude mcp add kubisect -- kubisect mcp

The agent can then find the cause of a failure, and test its own ideas for a fix before it
shows them to you. The flags apply to everything it does. The test cluster starts with the
first experiment and is removed when the agent disconnects.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return mcpserver.New(version(), s.lab, s.shared).Run(cmd.Context(), &mcp.StdioTransport{})
		},
	}
	s.addTo(cmd)
	return cmd
}

func (a app) cleanCommand() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "clean",
		Short: "Remove a test cluster that was kept with --keep, or left behind",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			removed, err := a.remove(name)
			if err != nil {
				return err
			}
			if removed {
				fmt.Fprintf(a.err, "removed the test cluster %s\n", name)
			} else {
				fmt.Fprintf(a.err, "nothing to remove, there is no test cluster %s\n", name)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "sandbox", sandbox.DefaultName, "name of the test cluster")
	return cmd
}

func (a app) versionCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  cobra.NoArgs,
		Run:   func(*cobra.Command, []string) { fmt.Fprintln(a.out, "kubisect", version()) },
	}
}

// version also knows builds that were made with "go install".
func version() string {
	if info, ok := debug.ReadBuildInfo(); Version == "dev" && ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return Version
}
