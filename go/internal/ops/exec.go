// Package ops drives the deployment flows of the CI pipelines (GitHub
// Actions and GitLab CI) and the one-time bootstrap: Terraform states,
// the demo fleet, the tenants rollout, the demo use cases. It calls the
// external tools (terraform, kubectl, helm, az, ansible-playbook) and
// keeps all decisions in Go.
package ops

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Cmd is one external command.
type Cmd struct {
	Name  string
	Args  []string
	Dir   string
	Env   []string // added to the process environment
	Stdin io.Reader
	// Quiet sends stdout to io.Discard instead of the runner's output.
	Quiet bool
}

// Execer runs commands; tests replace it.
type Execer interface {
	Run(ctx context.Context, c Cmd, stdout, stderr io.Writer) error
}

type osExec struct{}

func (osExec) Run(ctx context.Context, c Cmd, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Stdin = c.Stdin
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", c.Name, firstArg(c.Args), err)
	}
	return nil
}

func firstArg(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}

// Runner holds what every flow needs.
type Runner struct {
	Root   string // repository root
	Out    io.Writer
	ErrOut io.Writer
	Exec   Execer
	Getenv func(string) string
	// Env is added to every command (credentials mapped for Terraform).
	Env []string
}

// New returns a Runner for the real environment.
func New(root string, out, errOut io.Writer) *Runner {
	r := &Runner{Root: root, Out: out, ErrOut: errOut, Exec: osExec{}, Getenv: os.Getenv}
	r.Env = r.mappedEnv()
	return r
}

// run executes c with output to the runner's streams.
func (r *Runner) run(ctx context.Context, c Cmd) error {
	return r.runTo(ctx, c, r.ErrOut)
}

// runTo is run with the command's stderr going to stderr.
func (r *Runner) runTo(ctx context.Context, c Cmd, stderr io.Writer) error {
	c.Env = append(append([]string{}, r.Env...), c.Env...)
	out := r.Out
	if c.Quiet {
		out = io.Discard
	}
	return r.Exec.Run(ctx, c, out, stderr)
}

// output executes c and returns its trimmed stdout.
func (r *Runner) output(ctx context.Context, c Cmd) (string, error) {
	c.Env = append(append([]string{}, r.Env...), c.Env...)
	var buf bytes.Buffer
	if err := r.Exec.Run(ctx, c, &buf, r.ErrOut); err != nil {
		return "", err
	}
	return strings.TrimSpace(buf.String()), nil
}

// outputErr is output with stderr captured too (for messages to match).
func (r *Runner) outputErr(ctx context.Context, c Cmd) (string, string, error) {
	c.Env = append(append([]string{}, r.Env...), c.Env...)
	var out, errBuf bytes.Buffer
	err := r.Exec.Run(ctx, c, &out, &errBuf)
	return strings.TrimSpace(out.String()), errBuf.String(), err
}

func (r *Runner) logf(format string, a ...any) {
	fmt.Fprintf(r.Out, format+"\n", a...)
}
