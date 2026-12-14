package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Each artifact that the evidence needs is needed. The lists are in the
// fixture, apart from the gate.
func TestEveryExpectedArtifactIsRequired(t *testing.T) {
	for _, name := range wantBrowserArtifacts {
		t.Run("browser "+name, func(t *testing.T) {
			r := newRepo(t)
			g := newGitHub(r.head())
			g.missing = name
			refuse(t, r, g, "Browser evidence")
		})
	}
	for _, name := range wantCapacityArtifacts {
		t.Run("capacity "+name, func(t *testing.T) {
			r := newRepo(t)
			g := newGitHub(r.head())
			g.missing = name
			refuse(t, r, g, "Capacity evidence")
		})
	}
	// The gate asks for no other artifact than the fixture lists.
	if !slices.Equal(browserArtifacts, wantBrowserArtifacts) || !slices.Equal(capacityArtifacts, wantCapacityArtifacts) {
		t.Fatal("the gate's artifact lists differ from the expected lists")
	}
}

// The gate asks for Browser runs of a push and for Capacity runs of a
// workflow dispatch, for the certified commit.
func TestWorkflowAndEventPairs(t *testing.T) {
	r := newRepo(t)
	certified := r.head()
	r.change("docs/guide.md")
	g := newGitHub(certified)
	accept(t, r, g)
	want := []string{
		"runs browsers.yml push " + certified,
		"artifacts 101",
		"runs capacity.yml workflow_dispatch " + certified,
		"artifacts 202",
	}
	if !slices.Equal(g.calls, want) {
		t.Fatalf("calls = %q, want %q", g.calls, want)
	}
}

// The epoch is the commit time of the certified commit, not of the tag.
func TestEpochIsTheCertifiedCommitTime(t *testing.T) {
	r := newRepo(t)
	certified := r.head()
	r.change("docs/guide.md")
	tagged := r.head()
	certifiedTime := r.git("log", "-1", "--format=%ct", certified)
	taggedTime := r.git("log", "-1", "--format=%ct", tagged)
	if certifiedTime == taggedTime {
		t.Fatal("test setup: the commit times are equal")
	}
	result := accept(t, r, newGitHub(certified))
	if got := strconv.FormatInt(result.SourceDateEpoch, 10); got != certifiedTime {
		t.Fatalf("epoch = %s, want %s", got, certifiedTime)
	}
}

// A newer certified commit that fails qualification does not stop an older
// one that qualifies: a code change after the older commit is reverted at
// the tag, so the older commit differs from the tag in docs only.
func TestNewerCandidateFailsQualification(t *testing.T) {
	r := newRepo(t)
	older := r.head()
	newer := r.change("main.go")
	r.git("checkout", "-q", older, "--", "main.go")
	r.git("commit", "-q", "-m", "revert")
	r.change("docs/guide.md")
	g := newGitHub(newer, older)
	g.evidence = map[string]bool{older: true}
	if got := accept(t, r, g).CertifiedCommit; got != older {
		t.Fatalf("certified = %s, want %s", got, older)
	}
}

// A real git subprocess that exits nonzero after it prints plausible output
// is an error, and the output is dropped.
func TestExecGitFailureWithPlausibleOutput(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\necho 1234567890123456789012345678901234567890\nexit 3\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := execGit{Dir: t.TempDir()}.Output(context.Background(), "rev-list", "HEAD")
	if err == nil || out != nil {
		t.Fatalf("out = %q, err = %v", out, err)
	}
	if !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v", err)
	}
}

// An artifact lookup that fails for the first run ends the search. The gate
// does not look at the next run.
func TestArtifactErrorEndsTheSearch(t *testing.T) {
	r := newRepo(t)
	g := newGitHub(r.head())
	g.staleFirst = true
	g.artifactErrRun = 100
	refuse(t, r, g, "list the artifacts of run 100")
	for _, call := range g.calls {
		if call == "artifacts 101" {
			t.Fatalf("the gate looked up run 101 after run 100 failed: %q", g.calls)
		}
	}
}

func TestParseCertifications(t *testing.T) {
	sha := strings.Repeat("a", 40)
	upper := strings.Repeat("A", 40)
	other := strings.Repeat("b", 40)
	tests := []struct {
		name     string
		comments []Comment
		want     []string
	}{
		{"none", nil, nil},
		{"one", []Comment{{"Certified commit: " + sha, "OWNER"}}, []string{sha}},
		{"upper case is lowered", []Comment{{"Certified commit: " + upper, "MEMBER"}}, []string{sha}},
		{"repeats are dropped", []Comment{{"Certified commit: " + sha + "\nCertified commit: " + upper, "OWNER"}}, []string{sha}},
		{"order is kept", []Comment{
			{"Certified commit: " + other, "OWNER"},
			{"Certified commit: " + sha, "COLLABORATOR"},
		}, []string{other, sha}},
		{"untrusted is dropped", []Comment{{"Certified commit: " + sha, "NONE"}}, nil},
		{"short and long are dropped", []Comment{{"Certified commit: " + sha[:39] + "\nCertified commit: " + sha + "0", "OWNER"}}, nil},
		{"non-hex is dropped", []Comment{{"Certified commit: " + strings.Repeat("g", 40), "OWNER"}}, nil},
		{"carriage return", []Comment{{"Certified commit: " + sha + "\r\nnext", "OWNER"}}, []string{sha}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseCertifications(tc.comments); !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDocsOnly(t *testing.T) {
	for path, want := range map[string]bool{
		"docs/a.txt": true, "docs/x/y": true, "a.md": true, "x/y/z.md": true, ".md": true,
		"docs": false, "docsx/a": false, "a.md.txt": false, "sub/docs/a": false, "a.mdx": false, "main.go": false,
	} {
		if got := docsOnly([]string{path}); got != want {
			t.Errorf("docsOnly(%q) = %v", path, got)
		}
	}
	if !docsOnly(nil) {
		t.Error("an empty change is not docs only")
	}
	if docsOnly([]string{"docs/a", "main.go"}) {
		t.Error("a mixed change is docs only")
	}
}

// countingGit and countingGitHub fail the test on any call.
type countingGit struct{ calls int }

func (g *countingGit) Output(context.Context, ...string) ([]byte, error) {
	g.calls++
	return nil, errors.New("unexpected git call")
}

type countingGitHub struct{ calls int }

func (g *countingGitHub) IssueState(context.Context, int) (string, error) {
	g.calls++
	return "", errors.New("unexpected call")
}

func (g *countingGitHub) IssueComments(context.Context, int) ([]Comment, error) {
	g.calls++
	return nil, errors.New("unexpected call")
}

func (g *countingGitHub) WorkflowRuns(context.Context, string, string, string) ([]WorkflowRun, error) {
	g.calls++
	return nil, errors.New("unexpected call")
}

func (g *countingGitHub) RunArtifacts(context.Context, int64) ([]Artifact, error) {
	g.calls++
	return nil, errors.New("unexpected call")
}

func TestInvalidReleaseCommitMakesNoCalls(t *testing.T) {
	good := strings.Repeat("a", 40)
	for _, commit := range []string{
		"", "HEAD", good[:39], good + "a", strings.ToUpper(good), strings.Repeat("g", 40),
		good[:39] + "\n", " " + good[:39], "--help" + good[6:],
	} {
		git, gh := &countingGit{}, &countingGitHub{}
		if _, err := Run(context.Background(), Config{Commit: commit, Issue: 51}, git, gh); err == nil {
			t.Errorf("commit %q accepted", commit)
		}
		if git.calls+gh.calls != 0 {
			t.Errorf("commit %q made %d calls", commit, git.calls+gh.calls)
		}
	}
}
