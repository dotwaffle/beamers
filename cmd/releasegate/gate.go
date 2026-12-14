package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Git runs one git command and returns its standard output. It returns an
// error for a nonzero exit status. The gate never reads partial output
// together with an error.
type Git interface {
	Output(ctx context.Context, args ...string) ([]byte, error)
}

// Comment is an issue comment as the GitHub API returns it.
type Comment struct {
	Body              string
	AuthorAssociation string
}

// WorkflowRun is a workflow run as the GitHub API returns it.
type WorkflowRun struct {
	ID         int64
	HeadSHA    string
	Event      string
	Conclusion string
}

// Artifact is a run artifact as the GitHub API returns it.
type Artifact struct {
	Name    string
	Expired bool
}

// GitHub reads the release evidence. Each method returns every page of its
// result, or an error. The gate applies every filter itself.
type GitHub interface {
	IssueState(ctx context.Context, issue int) (string, error)
	IssueComments(ctx context.Context, issue int) ([]Comment, error)
	WorkflowRuns(ctx context.Context, workflow, headSHA, event string) ([]WorkflowRun, error)
	RunArtifacts(ctx context.Context, runID int64) ([]Artifact, error)
}

// Config selects the release commit and the certification issue.
type Config struct {
	Commit string
	Issue  int
}

// Result is the outcome of an accepted release gate.
type Result struct {
	Commit          string
	CertifiedCommit string
	// ChangedPaths lists the paths that differ between the certified
	// commit and Commit. Each one is under docs/ or ends in .md.
	ChangedPaths    []string
	BrowserRun      int64
	CapacityRun     int64
	SourceDateEpoch int64
}

var (
	browserArtifacts = []string{
		"browser-chromium-current",
		"browser-chromium-previous",
		"browser-firefox-current",
		"browser-firefox-previous",
	}
	capacityArtifacts = []string{
		"capacity-rated",
		"capacity-small-conference",
		"capacity-small-demoparty",
		"capacity-large-conference",
		"capacity-large-demoparty",
		"capacity-stress",
	}

	commitPattern        = regexp.MustCompile(`^[0-9a-f]{40}$`)
	certificationPattern = regexp.MustCompile(`^Certified commit: ([0-9a-fA-F]{40})$`)
)

// trusted lists the author associations whose certifications count.
var trusted = map[string]bool{
	"OWNER":        true,
	"MEMBER":       true,
	"COLLABORATOR": true,
}

// Run decides whether the release commit has release evidence.
//
// A certified commit C qualifies when C is an ancestor of the release commit
// T, or equal to it, and every path that differs between C and T is under
// docs/ or ends in .md. Those two rejections are the only outcomes that skip
// a candidate. Every other failure returns an error, so no failure can
// select an older certified commit.
//
// The nearest qualifying commit is the one with the fewest commits that T
// has and C does not, the count that git rev-list --count C..T prints. It
// counts commits that T reaches and C does not, not parent links. Of two
// qualifying commits where one descends from the other, the descendant has
// fewer. A tie goes to the commit listed first on the issue.
func Run(ctx context.Context, cfg Config, git Git, gh GitHub) (*Result, error) {
	if !commitPattern.MatchString(cfg.Commit) {
		return nil, fmt.Errorf("release commit %q is not 40 lower-case hexadecimal digits", cfg.Commit)
	}

	state, err := gh.IssueState(ctx, cfg.Issue)
	if err != nil {
		return nil, fmt.Errorf("read certification issue #%d: %w", cfg.Issue, err)
	}
	if state != "closed" {
		return nil, fmt.Errorf("certification issue #%d is %s", cfg.Issue, state)
	}

	comments, err := gh.IssueComments(ctx, cfg.Issue)
	if err != nil {
		return nil, fmt.Errorf("read the comments of certification issue #%d: %w", cfg.Issue, err)
	}
	certified := parseCertifications(comments)

	if repoErr := checkRepository(ctx, git); repoErr != nil {
		return nil, repoErr
	}
	history, err := reachableCommits(ctx, git, cfg.Commit)
	if err != nil {
		return nil, err
	}

	result := &Result{Commit: cfg.Commit}
	nearest := -1
	for _, candidate := range certified {
		if !history[candidate] {
			continue // Not an ancestor of the release commit, or unknown.
		}
		paths, pathsErr := changedPaths(ctx, git, candidate, cfg.Commit)
		if pathsErr != nil {
			return nil, pathsErr
		}
		if !docsOnly(paths) {
			continue
		}
		distance, distanceErr := commitDistance(ctx, git, candidate, cfg.Commit)
		if distanceErr != nil {
			return nil, distanceErr
		}
		if nearest < 0 || distance < nearest {
			nearest = distance
			result.CertifiedCommit = candidate
			result.ChangedPaths = paths
		}
	}
	if result.CertifiedCommit == "" {
		return nil, fmt.Errorf("certification issue #%d does not certify %s or an ancestor with only docs changes", cfg.Issue, cfg.Commit)
	}

	result.BrowserRun, err = findCompleteRun(ctx, gh, "browsers.yml", "push", result.CertifiedCommit, browserArtifacts)
	if err != nil {
		return nil, fmt.Errorf("find complete Browser evidence for %s: %w", result.CertifiedCommit, err)
	}
	result.CapacityRun, err = findCompleteRun(ctx, gh, "capacity.yml", "workflow_dispatch", result.CertifiedCommit, capacityArtifacts)
	if err != nil {
		return nil, fmt.Errorf("find complete full Capacity evidence for %s: %w", result.CertifiedCommit, err)
	}

	result.SourceDateEpoch, err = commitTime(ctx, git, result.CertifiedCommit)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// parseCertifications returns the certified commits in the comments of
// trusted authors, in order and without repeats. A certification is a line
// "Certified commit: " and 40 hexadecimal digits. Trailing white space,
// which includes a carriage return, is ignored. Upper-case digits are read
// as lower case.
func parseCertifications(comments []Comment) []string {
	var found []string
	seen := make(map[string]bool)
	for _, comment := range comments {
		if !trusted[comment.AuthorAssociation] {
			continue
		}
		for line := range strings.SplitSeq(comment.Body, "\n") {
			line = strings.TrimRightFunc(line, unicode.IsSpace)
			match := certificationPattern.FindStringSubmatch(line)
			if match == nil {
				continue
			}
			sha := strings.ToLower(match[1])
			if !seen[sha] {
				seen[sha] = true
				found = append(found, sha)
			}
		}
	}
	return found
}

// checkRepository refuses a repository whose history git can show in a
// changed form: a shallow repository, and a repository with a graft file.
// The gate requires a full, unmodified checkout. A shallow boundary can hide
// an ancestor, and a graft can make an unrelated commit look like one.
func checkRepository(ctx context.Context, git Git) error {
	out, err := git.Output(ctx, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return fmt.Errorf("test whether the repository is shallow: %w", err)
	}
	switch strings.TrimSpace(string(out)) {
	case "false":
	case "true":
		return errors.New("the repository is shallow; the gate needs a full checkout")
	default:
		return fmt.Errorf("test whether the repository is shallow: unexpected output %q", out)
	}
	out, err = git.Output(ctx, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("find the git directory: %w", err)
	}
	grafts := filepath.Join(strings.TrimSuffix(string(out), "\n"), "info", "grafts")
	data, err := os.ReadFile(grafts) //nolint:gosec // git printed the path.
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("read %s: %w", grafts, err)
	case len(bytes.TrimSpace(data)) > 0:
		return fmt.Errorf("%s is not empty; the gate needs an unmodified checkout", grafts)
	}
	return nil
}

// reachableCommits returns the set of commits that the release commit
// reaches, itself included. It runs git rev-list once and checks its status.
func reachableCommits(ctx context.Context, git Git, commit string) (map[string]bool, error) {
	out, err := git.Output(ctx, "rev-list", commit)
	if err != nil {
		return nil, fmt.Errorf("list the history of %s: %w", commit, err)
	}
	history := make(map[string]bool)
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "" {
			continue
		}
		if !commitPattern.MatchString(line) {
			return nil, fmt.Errorf("list the history of %s: unexpected line %q", commit, line)
		}
		history[line] = true
	}
	if !history[commit] {
		return nil, fmt.Errorf("list the history of %s: the list does not hold the commit", commit)
	}
	return history, nil
}

// changedPaths returns every path that differs between two commits. Rename
// detection is off, so a rename lists both its old and its new path. The
// NUL-delimited form gives the raw path, never a quoted one. The options
// after --no-renames keep a user or repository setting such as
// diff.relative and diff.ignoreSubmodules from hiding a path.
func changedPaths(ctx context.Context, git Git, from, to string) ([]string, error) {
	out, err := git.Output(ctx, "diff", "--name-only", "-z", "--no-renames", "--no-relative", "--ignore-submodules=none", from, to)
	if err != nil {
		return nil, fmt.Errorf("list the changes from %s to %s: %w", from, to, err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	if out[len(out)-1] != 0 {
		return nil, fmt.Errorf("list the changes from %s to %s: output ends inside a path", from, to)
	}
	paths := strings.Split(string(out[:len(out)-1]), "\x00")
	if slices.Contains(paths, "") {
		return nil, fmt.Errorf("list the changes from %s to %s: empty path", from, to)
	}
	return paths, nil
}

// docsOnly reports whether every path is under docs/ or ends in .md.
func docsOnly(paths []string) bool {
	for _, path := range paths {
		if !strings.HasPrefix(path, "docs/") && !strings.HasSuffix(path, ".md") {
			return false
		}
	}
	return true
}

// commitDistance counts the commits that to reaches and from does not.
func commitDistance(ctx context.Context, git Git, from, to string) (int, error) {
	out, err := git.Output(ctx, "rev-list", "--count", from+".."+to)
	if err != nil {
		return 0, fmt.Errorf("count the commits from %s to %s: %w", from, to, err)
	}
	distance, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || distance < 0 {
		return 0, fmt.Errorf("count the commits from %s to %s: unexpected output %q", from, to, out)
	}
	return distance, nil
}

// commitTime returns the commit time of a commit in Unix seconds.
func commitTime(ctx context.Context, git Git, commit string) (int64, error) {
	out, err := git.Output(ctx, "log", "-1", "--format=%ct", commit)
	if err != nil {
		return 0, fmt.Errorf("read the commit time of %s: %w", commit, err)
	}
	seconds, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil || seconds < 0 {
		return 0, fmt.Errorf("read the commit time of %s: unexpected output %q", commit, out)
	}
	return seconds, nil
}

// findCompleteRun returns the first successful run of the workflow for the
// commit and event whose unexpired artifacts include every named artifact,
// each suffixed with the run ID. It returns an error when no run is
// complete.
func findCompleteRun(ctx context.Context, gh GitHub, workflow, event, commit string, names []string) (int64, error) {
	runs, err := gh.WorkflowRuns(ctx, workflow, commit, event)
	if err != nil {
		return 0, fmt.Errorf("list %s runs: %w", workflow, err)
	}
	for _, run := range runs {
		if run.HeadSHA != commit || run.Event != event || run.Conclusion != "success" {
			continue
		}
		artifacts, err := gh.RunArtifacts(ctx, run.ID)
		if err != nil {
			return 0, fmt.Errorf("list the artifacts of run %d: %w", run.ID, err)
		}
		present := make(map[string]bool)
		for _, artifact := range artifacts {
			if !artifact.Expired {
				present[artifact.Name] = true
			}
		}
		complete := true
		for _, name := range names {
			if !present[name+"-"+strconv.FormatInt(run.ID, 10)] {
				complete = false
				break
			}
		}
		if complete {
			return run.ID, nil
		}
	}
	return 0, errors.New("no complete run")
}

// report writes the decision to w with one write.
func report(w io.Writer, result *Result) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Certified commit %s is %s or an ancestor of it\n", result.CertifiedCommit, result.Commit)
	if len(result.ChangedPaths) == 0 {
		b.WriteString("No paths changed after certification\n")
	} else {
		b.WriteString("Paths changed after certification, all under docs/ or in .md files:\n")
		for _, path := range result.ChangedPaths {
			fmt.Fprintf(&b, "  %s\n", printable(path))
		}
	}
	fmt.Fprintf(&b, "Browser run %d and Capacity run %d certify %s for release commit %s\n",
		result.BrowserRun, result.CapacityRun, result.CertifiedCommit, result.Commit)
	if _, err := io.WriteString(w, b.String()); err != nil {
		return fmt.Errorf("write the report: %w", err)
	}
	return nil
}

// printable quotes a path that holds a character that a log cannot show
// plainly. The quoted form is for the log only. The gate never classifies it.
func printable(path string) string {
	if !utf8.ValidString(path) || strings.ContainsFunc(path, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.Quote(path)
	}
	return path
}

// writeOutputs appends the values for later workflow jobs to the file that
// GITHUB_OUTPUT names.
func writeOutputs(path string, result *Result) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // The workflow supplies the path.
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	return writeOutputsTo(f, path, result)
}

// writeOutputsTo writes both values with one write and closes the file. A
// failed write or a failed close is an error.
func writeOutputsTo(f io.WriteCloser, name string, result *Result) (err error) {
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", name, closeErr)
		}
	}()
	text := fmt.Sprintf("certified_commit=%s\nsource_date_epoch=%d\n", result.CertifiedCommit, result.SourceDateEpoch)
	if _, writeErr := io.WriteString(f, text); writeErr != nil {
		return fmt.Errorf("write %s: %w", name, writeErr)
	}
	return nil
}
