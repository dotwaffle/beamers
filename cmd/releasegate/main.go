// Command releasegate checks the release evidence for the tagged commit. The
// release workflow runs it before it builds any artifact. It is not part of
// the release binary.
//
// The gate accepts the tagged commit T when a trusted "Certified commit: C"
// comment on the certification issue names a commit C, C is T or an ancestor
// of T, and every path that differs between C and T is under docs/ or ends in
// .md. The Browser and Capacity evidence must belong to C. Every failure of
// an external command or of the GitHub API stops the gate with a nonzero
// status.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

const certificationIssue = 51

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "release blocked: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	repository := os.Getenv("GITHUB_REPOSITORY")
	commit := os.Getenv("GITHUB_SHA")
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	if repository == "" || commit == "" || token == "" {
		return errors.New("GITHUB_REPOSITORY, GITHUB_SHA, and GITHUB_TOKEN are required")
	}
	api := os.Getenv("GITHUB_API_URL")
	if api == "" {
		api = "https://api.github.com"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	gh, err := newHTTPGitHub(api, repository, token, &http.Client{Timeout: 30 * time.Second})
	if err != nil {
		return err
	}
	git, err := newExecGit(ctx, "")
	if err != nil {
		return err
	}
	result, err := Run(ctx, Config{Commit: commit, Issue: certificationIssue}, git, gh)
	if err != nil {
		return err
	}
	return emit(os.Stdout, os.Getenv, result)
}

// emit reports the decision to stdout and writes the values for later jobs.
// Under GitHub Actions the output file is required, because a missing value
// would make the release job fall back to another build time. Elsewhere the
// values go to stdout.
func emit(stdout io.Writer, getenv func(string) string, result *Result) error {
	if err := report(stdout, result); err != nil {
		return err
	}
	if path := getenv("GITHUB_OUTPUT"); path != "" {
		return writeOutputs(path, result)
	}
	if getenv("GITHUB_ACTIONS") == "true" {
		return errors.New("GITHUB_OUTPUT is not set")
	}
	if _, err := fmt.Fprintf(stdout, "certified_commit=%s\nsource_date_epoch=%d\n", result.CertifiedCommit, result.SourceDateEpoch); err != nil {
		return fmt.Errorf("write the values: %w", err)
	}
	return nil
}
