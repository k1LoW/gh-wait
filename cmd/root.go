package cmd

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/k1LoW/gh-wait/internal/client"
	"github.com/k1LoW/gh-wait/internal/rule"
	"github.com/k1LoW/gh-wait/internal/server"
	"github.com/k1LoW/gh-wait/version"
	"github.com/spf13/cobra"
)

const (
	defaultPort         = 9248
	probeTimeout        = 2 * time.Second
	waitForReadyTimeout = 10 * time.Second
)

var (
	port       int
	foreground bool
)

var rootCmd = &cobra.Command{
	Use:   "gh-wait",
	Short: "Wait for GitHub events and get notified",
	Long: `gh-wait is a GitHub CLI extension that watches pull requests, issues,
discussions, and workflow runs for specific conditions (approvals, merges,
CI completion, comments, answers, workflow completion, etc.) and triggers
actions (server log, OS notification, open in browser) when those conditions are met.

You can pass a GitHub URL directly instead of using subcommands —
gh-wait will auto-detect the type:

  gh wait https://github.com/owner/repo/pull/42 --approved --open
  gh wait https://github.com/owner/repo/issues/5 --commented
  gh wait https://github.com/owner/repo/discussions/7 --answered
  gh wait https://github.com/owner/repo/actions/runs/12345

It uses a client-server architecture: a background server polls the GitHub
API at configurable intervals and evaluates watch rules. The server is
automatically started when you create the first watch rule.

The default polling interval depends on the resource type:
  pr, workflow:       1min
  issue, discussion:  30min
Use --interval to override (e.g., --interval 5min).

Multiple conditions on a single rule are evaluated with OR logic — if any
condition is met, the rule triggers. Use --until to set termination
conditions so the rule automatically stops watching.

Watch rules and server state are persisted to disk, so rules survive
server restarts.`,
	Example: `  # Watch a PR by URL
  gh wait https://github.com/owner/repo/pull/42 --approved --open

  # Watch an issue by URL
  gh wait https://github.com/owner/repo/issues/5 --commented

  # Watch a workflow run by URL
  gh wait https://github.com/owner/repo/actions/runs/12345

  # Watch the current branch's PR for approval, open browser when approved
  gh wait pr --approved --open

  # Watch PR #42 for merge or close
  gh wait pr 42 --merged --closed

  # Watch PR #42 for comments, stop watching when merged, poll every 1 min
  gh wait pr 42 --commented --until merged --interval 1min

  # Watch PR #10 for CI completion, trigger at most 3 times
  gh wait pr 10 --ci-completed --count 3

  # Watch PR for approval, ignoring bot users
  gh wait pr 42 --approved --ignore-user ".*\\[bot\\]"

  # Watch issue #5 for new comments on a specific repo
  gh wait issue 5 --commented --repo owner/repo

  # Watch discussion #7 for answer
  gh wait discussion 7 --answered

  # Watch a discussion by URL
  gh wait https://github.com/owner/repo/discussions/7 --commented

  # List all watch rules
  gh wait list

  # List all watch rules in JSON format
  gh wait list --json

  # Delete a specific rule by ID
  gh wait delete abc1234

  # Delete all rules
  gh wait delete --all

  # Manage the background server
  gh wait start
  gh wait stop
  gh wait restart`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if foreground {
			return runForeground(cmd.Context())
		}
		return cmd.Help()
	},
	SilenceUsage: true,
	Version:      version.Version,
}

func Execute() {
	transformed, ok, err := transformURLArgs(os.Args[1:])
	if err != nil {
		// This path bypasses Cobra, so print the error in Cobra's format ourselves.
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
	if ok {
		rootCmd.SetArgs(transformed)
	}
	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

// transformURLArgs detects a GitHub PR/issue URL in the arguments and
// rewrites them into the equivalent subcommand form so that Cobra routes
// to the correct handler.
//
//	gh-wait https://github.com/owner/repo/pull/42 --approved
//	  → pr 42 --repo owner/repo --approved
//
//	gh-wait https://github.com/owner/repo/issues/5 --commented
//	  → issue 5 --repo owner/repo --commented
//
// If the user already typed the subcommand matching the URL kind, it is not
// inserted again, so the result is identical to the subcommand-less form:
//
//	gh-wait pr https://github.com/owner/repo/pull/42 --approved
//	  → pr 42 --repo github.com/owner/repo --url ... --approved
//
// A subcommand that does not match the URL kind (e.g. "issue <PR URL>") is an
// error rather than being silently rerouted.
func transformURLArgs(args []string) ([]string, bool, error) {
	// Scan all non-flag arguments for a GitHub URL. We skip flags and the
	// values of value-taking flags (valueFlags), so that a URL given as a flag
	// value, e.g. "--ignore-user <URL>", is never rewritten into a target.
	//
	// dash is the index of the first "--" delimiter. Cobra treats everything
	// after it as positional, so generated flags must be placed before it.
	skipNext := false
	dash := -1
	for i, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if dash < 0 && a == "--" {
			dash = i
			continue
		}
		if dash < 0 && slices.Contains(valueFlags, a) {
			skipNext = true
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		subcommand, repo, number, normalizedURL, ok := parseGitHubURL(a)
		if !ok {
			continue
		}
		// Always pass the host via --repo HOST/OWNER/REPO. A bare OWNER/REPO
		// would take GH_HOST, so a github.com URL would target the wrong host.
		if u, err := url.Parse(normalizedURL); err == nil {
			repo = rule.NormalizeHost(u.Host) + "/" + repo
		}
		// Scan all of args[:i], not just the previous token, so that
		// "pr --approved <URL>" and "--port 8080 pr <URL>" are covered too.
		// Values of value-taking flags are skipped so that e.g.
		// "--ignore-user pr <URL>" is not mistaken for the pr subcommand.
		// Tokens after "--" are positional and never select a subcommand.
		scanEnd := i
		if dash >= 0 {
			scanEnd = dash
		}
		given := ""
		skipNext = false
		for _, p := range args[:scanEnd] {
			if skipNext {
				skipNext = false
				continue
			}
			if slices.Contains(valueFlags, p) {
				skipNext = true
				continue
			}
			if slices.Contains(urlSubcommands, p) {
				given = p
				break
			}
		}
		if given != "" && given != subcommand {
			return nil, false, fmt.Errorf("%s is a %s URL and cannot be used with the %q subcommand (use \"gh wait %s %s\" or \"gh wait %s\")", a, subcommand, given, subcommand, a, a)
		}
		newArgs := make([]string, 0, len(args)+5)
		if dash >= 0 {
			// Keep the number after "--" (as in "pr -- 42") and put the
			// subcommand and generated flags before it.
			newArgs = append(newArgs, args[:dash]...)
			if given == "" {
				newArgs = append(newArgs, subcommand)
			}
			newArgs = append(newArgs, "--repo", repo, "--url", normalizedURL)
			newArgs = append(newArgs, args[dash:i]...)
			newArgs = append(newArgs, strconv.Itoa(number))
			newArgs = append(newArgs, args[i+1:]...)
			return newArgs, true, nil
		}
		newArgs = append(newArgs, args[:i]...)
		if given == "" {
			newArgs = append(newArgs, subcommand)
		}
		newArgs = append(newArgs, strconv.Itoa(number), "--repo", repo, "--url", normalizedURL)
		newArgs = append(newArgs, args[i+1:]...)
		return newArgs, true, nil
	}
	return nil, false, nil
}

// valueFlags are the flags that consume the next argument as their value
// (written as "--flag value"; "--flag=value" needs no special handling).
var valueFlags = []string{"--port", "--repo", "--url", "--until", "--count", "--ignore-user", "--interval"}

// urlSubcommands are the subcommands parseGitHubURL can map a URL to.
var urlSubcommands = []string{"pr", "issue", "discussion", "workflow"}

// parseGitHubURL extracts the subcommand ("pr", "issue", "discussion", or "workflow"),
// "owner/repo", the number (or run ID), and a normalized URL from a GitHub
// URL. Returns ok=false if the URL is not a recognized PR, issue,
// discussion, or workflow run URL.
func parseGitHubURL(raw string) (subcommand, repo string, number int, normalizedURL string, ok bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", "", 0, "", false
	}

	// Accept github.com and GitHub Enterprise hosts.
	// Path formats:
	//   /{owner}/{repo}/pull/{number}
	//   /{owner}/{repo}/issues/{number}
	//   /{owner}/{repo}/actions/runs/{runID}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 4 {
		return "", "", 0, "", false
	}

	owner := parts[0]
	repoName := parts[1]

	// Check for workflow run URL: /actions/runs/{id}
	if parts[2] == "actions" && len(parts) >= 5 && parts[3] == "runs" {
		n, err := strconv.Atoi(parts[4])
		if err != nil || n <= 0 {
			return "", "", 0, "", false
		}
		normalizedURL = fmt.Sprintf("%s://%s/%s/%s/actions/runs/%d", u.Scheme, u.Host, owner, repoName, n)
		return "workflow", owner + "/" + repoName, n, normalizedURL, true
	}

	kind := parts[2] // "pull" or "issues"
	numStr := parts[3]

	n, err := strconv.Atoi(numStr)
	if err != nil || n <= 0 {
		return "", "", 0, "", false
	}

	switch kind {
	case "pull":
		subcommand = "pr"
	case "issues":
		subcommand = "issue"
	case "discussions":
		subcommand = "discussion"
	default:
		return "", "", 0, "", false
	}

	normalizedURL = fmt.Sprintf("%s://%s/%s/%s/%s/%d", u.Scheme, u.Host, owner, repoName, kind, n)
	return subcommand, owner + "/" + repoName, n, normalizedURL, true
}

func init() {
	rootCmd.PersistentFlags().IntVar(&port, "port", defaultPort, "Server port")
	rootCmd.PersistentFlags().BoolVar(&foreground, "foreground", false, "Run server in foreground")
}

func serverAddr() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
}

func probeServer() (*client.StatusResponse, error) {
	c := client.New(serverAddr())
	return c.ProbeStatus()
}

func ensureServer() error {
	if _, err := probeServer(); err == nil {
		return nil
	}
	return startBackground()
}

func startBackground() error {
	binPath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("cannot find binary: %w", err)
	}

	cmd := exec.Command(binPath, "--foreground", "--port", strconv.Itoa(port))
	setSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to start server process: %w", err)
	}

	pid := cmd.Process.Pid
	if err := cmd.Process.Release(); err != nil {
		return fmt.Errorf("failed to release process: %w", err)
	}

	if err := waitForReady(); err != nil {
		return fmt.Errorf("server failed to start (pid=%d): %w", pid, err)
	}

	fmt.Fprintf(os.Stderr, "gh-wait server started (pid=%d, port=%d)\n", pid, port)
	return nil
}

func waitForReady() error {
	deadline := time.Now().Add(waitForReadyTimeout)
	for time.Now().Before(deadline) {
		if _, err := probeServer(); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("timeout waiting for server to be ready")
}

func runForeground(ctx context.Context) error {
	addr := serverAddr()
	return server.Run(ctx, addr, port)
}

func newClient() *client.Client {
	return client.New(serverAddr())
}
