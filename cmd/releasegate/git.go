package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// execGit runs the git program in the repository at Dir.
type execGit struct {
	Dir string
}

// gitEnvironment returns the environment for a git subprocess. It starts
// empty and takes over only the variables that git needs to run: PATH to find
// its helpers, HOME so that it finds a user configuration such as
// safe.directory when the runner sets one, and TMPDIR. Every variable that selects a
// repository, an index, an object store, a graft file, a shallow file, or a
// configuration is absent by construction. It sets replacement objects off,
// the C locale, and no system configuration.
func gitEnvironment(inherited []string) []string {
	env := make([]string, 0, 6)
	for _, entry := range inherited {
		name, _, _ := strings.Cut(entry, "=")
		if name == "PATH" || name == "HOME" || name == "TMPDIR" {
			env = append(env, entry)
		}
	}
	return append(env, "LC_ALL=C", "GIT_NO_REPLACE_OBJECTS=1", "GIT_CONFIG_NOSYSTEM=1")
}

// newExecGit returns a runner for the top-level directory of the repository
// that holds dir.
func newExecGit(ctx context.Context, dir string) (execGit, error) {
	out, err := execGit{Dir: dir}.Output(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return execGit{}, err
	}
	top := strings.TrimSuffix(string(out), "\n")
	if top == "" || strings.Contains(top, "\n") {
		return execGit{}, fmt.Errorf("git rev-parse --show-toplevel: unexpected output %q", out)
	}
	return execGit{Dir: top}, nil
}

// Output runs git with the arguments. It returns an error that holds the
// exit status and the standard error when git exits nonzero.
func (g execGit) Output(ctx context.Context, args ...string) ([]byte, error) {
	full := args
	if g.Dir != "" {
		full = append([]string{"-C", g.Dir}, args...)
	}
	cmd := exec.CommandContext(ctx, "git", full...) //nolint:gosec // The gate builds every argument.
	cmd.Env = gitEnvironment(os.Environ())
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}
