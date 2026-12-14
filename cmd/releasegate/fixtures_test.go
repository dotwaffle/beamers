package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// repo is a temporary git repository.
type repo struct {
	t    *testing.T
	dir  string
	tick int // Commit number, for distinct fixed commit times.
}

// fixtureTime is the commit time of call number n. Each commit has its own
// time, so a test can tell which commit the gate read.
func fixtureTime(n int) int64 { return 1_700_000_000 + int64(n)*1000 }

func newRepo(t *testing.T) *repo {
	t.Helper()
	r := &repo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	r.write("docs/guide.md", "a\n")
	r.write("docs/old.txt", "a\n")
	r.write("README.md", "a\n")
	r.write("main.go", "a\n")
	r.git("add", "docs", "README.md", "main.go")
	r.git("commit", "-q", "-m", "base")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
	cmd.Dir = r.dir
	r.tick++
	date := time.Unix(fixtureTime(r.tick), 0).UTC().Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

func (r *repo) write(path, text string) {
	r.t.Helper()
	full := filepath.Join(r.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		r.t.Fatal(err)
	}
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := f.WriteString(text); err != nil {
		r.t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		r.t.Fatal(err)
	}
}

func (r *repo) head() string { return r.git("rev-parse", "HEAD") }

// change appends a line to each file and commits the result.
func (r *repo) change(paths ...string) string {
	r.t.Helper()
	for _, path := range paths {
		r.write(path, "b\n")
		r.git("add", "--", path)
	}
	r.git("commit", "-q", "-m", "change")
	return r.head()
}

func (r *repo) move(from, to string) {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(r.dir, to)), 0o755); err != nil {
		r.t.Fatal(err)
	}
	r.git("mv", from, to)
	r.git("commit", "-q", "-m", "move")
}

func (r *repo) remove(path string) {
	r.t.Helper()
	r.git("rm", "-q", path)
	r.git("commit", "-q", "-m", "remove")
}

// The artifacts that each kind of evidence must hold. The lists are written
// out here, apart from the gate, so a name that the gate drops is found.
var (
	wantBrowserArtifacts = []string{
		"browser-chromium-current", "browser-chromium-previous",
		"browser-firefox-current", "browser-firefox-previous",
	}
	wantCapacityArtifacts = []string{
		"capacity-rated", "capacity-small-conference", "capacity-small-demoparty",
		"capacity-large-conference", "capacity-large-demoparty", "capacity-stress",
	}
)

// fakeGitHub serves canned evidence. Runs and artifacts exist for the
// commits in evidence. A field that names an error makes that call fail
// after it returns its data, to test that partial data is never used.
type fakeGitHub struct {
	state       string
	comments    []Comment
	evidence    map[string]bool
	staleFirst  bool
	expired     string // Name of an artifact to report as expired.
	missing     string // Name of an artifact to leave out.
	stateErr    error
	commentsErr error
	runsErr     error
	artifactErr error
	// artifactErrRun makes the artifact lookup of one run fail, with an
	// otherwise complete answer.
	artifactErrRun int64
	calls          []string
}

var errInjected = errors.New("injected failure")

func trustedComment(shas ...string) []Comment {
	var comments []Comment
	for _, sha := range shas {
		comments = append(comments, Comment{Body: "Certified commit: " + sha, AuthorAssociation: "OWNER"})
	}
	return comments
}

// newGitHub returns a client for a closed issue whose comments certify
// shas. The first sha has complete evidence.
func newGitHub(shas ...string) *fakeGitHub {
	g := &fakeGitHub{state: "closed", comments: trustedComment(shas...), evidence: map[string]bool{}}
	if len(shas) > 0 {
		g.evidence[shas[0]] = true
	}
	return g
}

func (g *fakeGitHub) IssueState(context.Context, int) (string, error) {
	return g.state, g.stateErr
}

func (g *fakeGitHub) IssueComments(context.Context, int) ([]Comment, error) {
	return g.comments, g.commentsErr
}

const (
	browserRunID  = 101
	capacityRunID = 202
)

func (g *fakeGitHub) WorkflowRuns(_ context.Context, workflow, headSHA, event string) ([]WorkflowRun, error) {
	g.calls = append(g.calls, "runs "+workflow+" "+event+" "+headSHA)
	// Evidence exists only for these two pairs of workflow and event.
	var id int64
	switch {
	case workflow == "browsers.yml" && event == "push":
		id = browserRunID
	case workflow == "capacity.yml" && event == "workflow_dispatch":
		id = capacityRunID
	}
	var runs []WorkflowRun
	if g.staleFirst {
		runs = append(runs, WorkflowRun{ID: 100, HeadSHA: headSHA, Event: event, Conclusion: "success"})
	}
	if id != 0 && g.evidence[headSHA] {
		runs = append(runs,
			// A decoy run, listed before the genuine one, has complete
			// artifacts but is not evidence: it is for another commit, for
			// another event, or it did not succeed. A gate that ignored
			// those fields would pick it.
			WorkflowRun{ID: 900, HeadSHA: strings.Repeat("0", 40), Event: event, Conclusion: "success"},
			WorkflowRun{ID: 901, HeadSHA: headSHA, Event: "other", Conclusion: "success"},
			WorkflowRun{ID: 902, HeadSHA: headSHA, Event: event, Conclusion: "failure"},
			WorkflowRun{ID: id, HeadSHA: headSHA, Event: event, Conclusion: "success"},
		)
	}
	return runs, g.runsErr
}

func (g *fakeGitHub) RunArtifacts(_ context.Context, runID int64) ([]Artifact, error) {
	g.calls = append(g.calls, "artifacts "+strconv.FormatInt(runID, 10))
	var names []string
	switch runID {
	case browserRunID:
		names = wantBrowserArtifacts
	case capacityRunID:
		names = wantCapacityArtifacts
	case 900, 901, 902: // Decoys have complete artifacts of both kinds.
		names = append(append(names, wantBrowserArtifacts...), wantCapacityArtifacts...)
	}
	var artifacts []Artifact
	for _, name := range names {
		if name == g.missing {
			continue
		}
		artifacts = append(artifacts, Artifact{Name: name + "-" + strconv.FormatInt(runID, 10), Expired: name == g.expired})
	}
	if runID == g.artifactErrRun {
		return artifacts, errInjected
	}
	return artifacts, g.artifactErr
}

// faultGit wraps a Git. A rule matches a call whose arguments, joined by
// spaces, contain match. The call then returns out and err in place of the
// real result.
type faultGit struct {
	inner Git
	rules []faultRule
}

type faultRule struct {
	match string
	out   string
	err   error
}

func (g faultGit) Output(ctx context.Context, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	for _, rule := range g.rules {
		if strings.Contains(joined, rule.match) {
			return []byte(rule.out), rule.err
		}
	}
	return g.inner.Output(ctx, args...)
}

// run runs the gate for the repository head with the client.
func (r *repo) run(gh GitHub, rules ...faultRule) (*Result, error) {
	r.t.Helper()
	return Run(context.Background(), Config{Commit: r.head(), Issue: 51}, faultGit{inner: execGit{Dir: r.dir}, rules: rules}, gh)
}

// diffPrefix starts the arguments of the diff that lists changed paths.
const diffPrefix = "diff --name-only -z --no-renames --no-relative --ignore-submodules=none "
