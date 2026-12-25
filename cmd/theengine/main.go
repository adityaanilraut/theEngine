// Command theengine is a minimal CLI AI agent.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/adityaanilraut/theEngine/internal/app"
	"github.com/adityaanilraut/theEngine/internal/config"
	"github.com/adityaanilraut/theEngine/internal/permissions"
	"github.com/adityaanilraut/theEngine/internal/session"
	"github.com/adityaanilraut/theEngine/internal/tui"
	"github.com/adityaanilraut/theEngine/internal/ui"
)

var version = "0.2.0"

func main() { os.Exit(run()) }

func run() int {
	model := flag.String("m", "", "model to use (default "+config.DefaultModel+")")
	thinking := flag.String("thinking", "", "reasoning effort override (none, low, medium, high)")
	todosFlag := flag.Bool("todos", false, "enable todo_write tool in headless mode")
	prompt := flag.String("p", "", "run this prompt headless and exit")
	headlessFlag := flag.Bool("headless", false, "run in headless mode (non-interactive; also implied by -p, prompt args or piped stdin)")
	finalOnly := flag.Bool("final-only", false, "run headless and print only the final answer to stdout")
	trustProject := flag.Bool("trust-project", false, "load .theengine/config.json for this invocation, including commands and permissions")
	verboseLog := flag.Bool("log", false, "enable detailed execution logs (steps, timing, tokens, prompt cache) to stderr")
	cont := flag.Bool("c", false, "continue the latest session in this directory")
	resume := flag.String("r", "", "resume the session with this ID in its original directory")
	yes := flag.Bool("yes", false, "allow tools without prompting, subject to deny rules")
	ask := flag.Bool("ask", false, "require approval (default) for non-read-only tools unless allowed by a rule (headless cannot prompt)")
	readonly := flag.Bool("readonly", false, "only allow read-only tools")
	sessions := flag.Bool("sessions", false, "list sessions in this directory and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	plan := flag.Bool("plan", false, "inspect files and draft a plan without making changes")
	plain := flag.Bool("plain", false, "use the simple line-based UI instead of the interactive terminal UI")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, "theEngine - a local coding agent\n\nUsage:\n  theengine [flags]            interactive mode\n  theengine [flags] PROMPT     headless mode (also -p PROMPT or piped stdin)\n\nAll applicable tools are enabled by default. Use /tools in an interactive session to list them.\n\nFlags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("theengine", version)
		return 0
	}
	modeFlags := 0
	for _, set := range []bool{*yes, *ask, *readonly} {
		if set {
			modeFlags++
		}
	}
	if modeFlags > 1 {
		fmt.Fprintln(os.Stderr, "-yes, -ask and -readonly cannot be combined")
		return 2
	}
	cwd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "working directory:", err)
		return 1
	}
	if *sessions {
		app.PrintSessions(cwd, func(s string) { fmt.Println(s) })
		return 0
	}

	input := strings.TrimSpace(*prompt + " " + strings.Join(flag.Args(), " "))
	piped := !ui.IsTerminal(os.Stdin)
	headless := *headlessFlag || *finalOnly || input != "" || piped
	var stdin string
	if piped {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "stdin:", err)
			return 1
		}
		stdin = strings.TrimSpace(string(data))
	}
	if headless && input == "" && stdin == "" {
		flag.Usage()
		return 2
	}

	cfg, err := config.LoadWithTrust(func(project config.Config) bool {
		if *trustProject {
			return true
		}
		if headless {
			fmt.Fprintln(os.Stderr, "Ignoring .theengine/config.json except deny rules. Use -trust-project to load all settings for this run.")
			return false
		}
		return reviewProject(os.Stdin, os.Stderr, cwd, project)
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		return 1
	}
	if *model != "" {
		cfg.Model = *model
		cfg.ModelOverride = true
	}
	if *thinking != "" {
		cfg.ReasoningEffort = *thinking
	}
	if *yes {
		cfg.Permission = permissions.Allow
	}
	if *ask {
		cfg.Permission = permissions.Ask
	}
	if *readonly {
		cfg.Permission = permissions.ReadOnly
	}

	sess := session.New(cwd, cfg.Model)
	resumed := false
	if *resume != "" {
		if sess, err = session.LoadInDir(*resume, cwd); err != nil {
			fmt.Fprintln(os.Stderr, "resume:", err)
			return 1
		}
		resumed = true
	} else if *cont {
		if list := session.List(cwd); len(list) > 0 {
			if sess, err = session.LoadInDir(list[0].ID, cwd); err != nil {
				fmt.Fprintln(os.Stderr, "continue:", err)
				return 1
			}
			resumed = true
		}
	}
	if resumed && *model != "" {
		sess.Model = *model
	}

	if *plan && !sess.PlanMode {
		sess.Plan = ""
		sess.PlanMode = true
	}
	var fe ui.Frontend = ui.New()
	var tuiUI *tui.Adapter
	if !headless && !*plain && ui.IsTerminal(os.Stdout) && ui.IsTerminal(os.Stderr) && os.Getenv("TERM") != "dumb" {
		tuiUI = tui.New()
		fe = tuiUI
	}
	a := app.New(cfg, fe, !headless, version)
	defer a.Close()
	if tuiUI != nil {
		// Deferred after a.Close, so it runs first: the terminal is restored
		// before MCP servers and jobs shut down.
		defer tuiUI.Close()
		tuiUI.Bind(a.Interrupt, func() {
			a.Close()
			os.Exit(130)
		}, a.Commands())
		tuiUI.SetShortcuts(a.CycleMode, a.CycleThinking)
	}
	a.SetVerbose(*verboseLog)
	if *todosFlag {
		a.SetEnableTodos(true)
	}
	if err := a.Load(sess); err != nil {
		fe.Error("load session: " + err.Error())
		return 1
	}
	if tuiUI == nil {
		a.HandleInterrupts() // the TUI handles Ctrl-C as a key instead
	}
	if !headless {
		a.Interactive()
		if tuiUI != nil {
			tuiUI.Close()
		}
		if id := a.ResumeID(); id != "" {
			fmt.Fprintln(os.Stderr, "Resume with theengine -r "+id)
		}
		return 0
	}
	if *finalOnly {
		a.SetFinalOnly(true)
	}
	if *verboseLog {
		fe.Log(fmt.Sprintf("[theengine %s] headless · model=%s · session=%s · perm=%s · cwd=%s",
			version, sess.Model, sess.ID, cfg.Permission, cwd))
	}
	if err := a.TurnWithStdin(input, stdin); err != nil {
		fe.Error("error: " + err.Error())
		if errors.Is(err, context.Canceled) {
			return 130
		}
		return 1
	}
	return 0
}
