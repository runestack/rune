//go:build e2e
// +build e2e

package harness

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const cliTimeout = 60 * time.Second

// CLI runs the real `rune` binary against the test's server. The
// server address and bearer token are injected through a per-test CLI
// config file (via RUNE_CLI_CONFIG), so commands run exactly as a user
// would type them — no extra flags.
type CLI struct {
	bin        string
	configPath string
}

// Result captures one CLI invocation.
type Result struct {
	Args     []string
	ExitCode int
	Stdout   string
	Stderr   string
}

// Succeeded reports a zero exit code.
func (r Result) Succeeded() bool { return r.ExitCode == 0 }

// StdoutContains reports whether stdout contains needle.
func (r Result) StdoutContains(needle string) bool { return strings.Contains(r.Stdout, needle) }

// StderrContains reports whether stderr contains needle.
func (r Result) StderrContains(needle string) bool { return strings.Contains(r.Stderr, needle) }

// Contains reports whether either stream contains needle.
func (r Result) Contains(needle string) bool {
	return r.StdoutContains(needle) || r.StderrContains(needle)
}

// Count is how often needle occurs in both streams.
func (r Result) Count(needle string) int {
	return strings.Count(r.Stdout, needle) + strings.Count(r.Stderr, needle)
}

// String renders the invocation for failure messages.
func (r Result) String() string {
	return fmt.Sprintf("rune %s (exit %d)\n--- stdout ---\n%s\n--- stderr ---\n%s",
		strings.Join(r.Args, " "), r.ExitCode, r.Stdout, r.Stderr)
}

func newCLI(t *testing.T, bin, serverAddr string) *CLI {
	t.Helper()
	c := &CLI{bin: bin, configPath: t.TempDir() + "/cli-config.yaml"}
	c.writeConfig(t, serverAddr, "")
	return c
}

// setToken rewrites the CLI config with the bearer token. Reading the
// address back from the file keeps a single source of truth.
func (c *CLI) writeConfig(t *testing.T, serverAddr, token string) {
	t.Helper()
	cfg := fmt.Sprintf("current-context: default\ncontexts:\n  default:\n    server: %s\n", serverAddr)
	if token != "" {
		cfg += fmt.Sprintf("    token: %s\n", token)
	}
	if err := os.WriteFile(c.configPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("harness: write CLI config: %v", err)
	}
}

// Run executes `rune args...` and returns the result. It fails the
// test only on harness-level errors (binary missing, timeout); a
// non-zero exit from the CLI is data for the caller.
func (c *CLI) Run(t *testing.T, args ...string) Result {
	t.Helper()
	return c.run(t, nil, c.bin, args...)
}

// RunScript pipes script into bash, as `ssh host 'bash -s' < script` does. The
// CLI is $RUNE there, and shares its stdin with the rest of the script.
func (c *CLI) RunScript(t *testing.T, script string) Result {
	t.Helper()
	return c.run(t, strings.NewReader(script), "bash", "-s")
}

func (c *CLI) run(t *testing.T, stdin io.Reader, bin string, args ...string) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = stdin
	cmd.Env = append(scrubRuneEnv(os.Environ()),
		"RUNE="+c.bin,
		"RUNE_CLI_CONFIG="+c.configPath,
		// Plain output: no ANSI color tables to fight in assertions.
		"NO_COLOR=1",
		"TERM=dumb",
	)
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("harness: rune %v timed out after %s\n--- stdout ---\n%s\n--- stderr ---\n%s",
			args, cliTimeout, stdout.String(), stderr.String())
	}
	var exitCode int
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("harness: rune %v: %v", args, err)
		}
		exitCode = ee.ExitCode()
	}

	return Result{Args: args, ExitCode: exitCode, Stdout: stdout.String(), Stderr: stderr.String()}
}

// RunAtPrompt runs `rune args...` in a terminal. Once prompt is printed it
// calls meanwhile, then types answer. Both output streams come back as Stdout.
func (c *CLI) RunAtPrompt(t *testing.T, prompt string, meanwhile func(), answer string, args ...string) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), cliTimeout)
	defer cancel()

	const inTerminal = "import os, pty, sys; sys.exit(os.waitstatus_to_exitcode(pty.spawn(sys.argv[1:])))"
	cmd := exec.CommandContext(ctx, "python3", append([]string{"-I", "-c", inTerminal, c.bin}, args...)...)
	cmd.Env = append(scrubRuneEnv(os.Environ()), "RUNE_CLI_CONFIG="+c.configPath, "NO_COLOR=1", "TERM=dumb")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("harness: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("harness: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("harness: rune %v: %v", args, err)
	}
	var out strings.Builder
	asked := false
	buf := make([]byte, 4096)
	for {
		n, readErr := stdout.Read(buf)
		out.Write(buf[:n])
		if !asked && strings.Contains(out.String(), prompt) {
			asked = true
			meanwhile()
			fmt.Fprintln(stdin, answer)
		}
		if readErr != nil {
			break
		}
	}
	err = cmd.Wait()
	if ctx.Err() != nil || !asked {
		t.Fatalf("harness: rune %v never asked %q, or didn't finish in %s: %v\n%s", args, prompt, cliTimeout, err, out.String())
	}
	return Result{Args: args, ExitCode: cmd.ProcessState.ExitCode(), Stdout: out.String()}
}

// MustRun executes the command and fails the test unless it exits 0.
func (c *CLI) MustRun(t *testing.T, args ...string) Result {
	t.Helper()
	res := c.Run(t, args...)
	if !res.Succeeded() {
		t.Fatalf("harness: command failed: %s", res)
	}
	return res
}
