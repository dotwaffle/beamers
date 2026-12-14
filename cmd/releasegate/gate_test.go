package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// accept runs the gate and fails the test unless it accepts the commit.
func accept(t *testing.T, r *repo, gh GitHub) *Result {
	t.Helper()
	result, err := r.run(gh)
	if err != nil {
		t.Fatalf("gate refused: %v", err)
	}
	return result
}

// refuse runs the gate and fails the test unless it refuses with an error
// that holds want.
func refuse(t *testing.T, r *repo, gh GitHub, want string, rules ...faultRule) {
	t.Helper()
	result, err := r.run(gh, rules...)
	if err == nil {
		t.Fatalf("gate accepted %+v, want an error with %q", result, want)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not hold %q", err, want)
	}
}

func TestCertifiedCommitIsTaggedCommit(t *testing.T) {
	r := newRepo(t)
	tagged := r.head()
	result := accept(t, r, newGitHub(tagged))
	if result.CertifiedCommit != tagged || len(result.ChangedPaths) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if result.BrowserRun != browserRunID || result.CapacityRun != capacityRunID {
		t.Fatalf("runs = %d and %d", result.BrowserRun, result.CapacityRun)
	}
	var out bytes.Buffer
	if err := report(&out, result); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Browser run 101", "Capacity run 202",
		"certify " + tagged + " for release commit " + tagged,
		"No paths changed after certification",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestIssueAndEvidenceRefusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(g *fakeGitHub, tagged string)
		want  string
	}{
		{"open issue", func(g *fakeGitHub, _ string) { g.state = "open" }, "is open"},
		{"unknown certified commit", func(g *fakeGitHub, _ string) {
			g.comments = trustedComment(strings.Repeat("d", 40))
		}, "does not certify"},
		{"no certification", func(g *fakeGitHub, _ string) { g.comments = nil }, "does not certify"},
		{"incomplete browser", func(g *fakeGitHub, _ string) { g.missing = "browser-firefox-previous" }, "Browser evidence"},
		{"incomplete capacity", func(g *fakeGitHub, _ string) { g.missing = "capacity-stress" }, "Capacity evidence"},
		{"expired browser artifact", func(g *fakeGitHub, _ string) { g.expired = "browser-chromium-current" }, "Browser evidence"},
		{"expired capacity artifact", func(g *fakeGitHub, _ string) { g.expired = "capacity-rated" }, "Capacity evidence"},
		{"no evidence", func(g *fakeGitHub, tagged string) { delete(g.evidence, tagged) }, "Browser evidence"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			tagged := r.head()
			g := newGitHub(tagged)
			tc.setup(g, tagged)
			refuse(t, r, g, tc.want)
		})
	}
}

func TestAuthorAssociation(t *testing.T) {
	for association, accepted := range map[string]bool{
		"OWNER": true, "MEMBER": true, "COLLABORATOR": true,
		"CONTRIBUTOR": false, "FIRST_TIMER": false, "FIRST_TIME_CONTRIBUTOR": false,
		"NONE": false, "MANNEQUIN": false, "": false, "owner": false,
	} {
		t.Run(association, func(t *testing.T) {
			r := newRepo(t)
			tagged := r.head()
			g := newGitHub(tagged)
			g.comments = []Comment{{Body: "Certified commit: " + tagged, AuthorAssociation: association}}
			if accepted {
				accept(t, r, g)
			} else {
				refuse(t, r, g, "does not certify")
			}
		})
	}
}

func TestStaleRunIsSkippedWhenAnotherIsComplete(t *testing.T) {
	r := newRepo(t)
	tagged := r.head()
	g := newGitHub(tagged)
	g.staleFirst = true // Run 100 has no artifacts. Run 101 is complete.
	if got := accept(t, r, g).BrowserRun; got != browserRunID {
		t.Fatalf("browser run = %d", got)
	}
}

func TestDocsOnlyChangeAfterCertification(t *testing.T) {
	r := newRepo(t)
	certified := r.head()
	r.change("docs/guide.md", "docs/new/page.txt")
	g := newGitHub(certified)
	result := accept(t, r, g)
	if result.CertifiedCommit != certified {
		t.Fatalf("certified = %s", result.CertifiedCommit)
	}
	if got := strings.Join(result.ChangedPaths, ","); got != "docs/guide.md,docs/new/page.txt" {
		t.Fatalf("changed paths = %s", got)
	}
	for _, call := range g.calls {
		if strings.HasSuffix(call, r.head()) {
			t.Fatalf("evidence looked up for the tagged commit: %s", call)
		}
	}
	// Evidence for only the tagged commit does not help.
	g = newGitHub(certified)
	g.evidence = map[string]bool{r.head(): true}
	refuse(t, r, g, "Browser evidence")
}

func TestPathClassification(t *testing.T) {
	tests := []struct {
		name     string
		change   func(r *repo)
		accepted bool
	}{
		{"docs file", func(r *repo) { r.change("docs/guide.md") }, true},
		{"markdown outside docs", func(r *repo) { r.change("README.md", "sub/dir/NOTES.md") }, true},
		{"docs with a newline in its name", func(r *repo) { r.change("docs/first\nsecond.txt") }, true},
		{"markdown with a quote in its name", func(r *repo) { r.change("sub/odd\"name.md") }, true},
		{"deleted docs file", func(r *repo) { r.remove("docs/old.txt") }, true},
		{"rename inside docs", func(r *repo) { r.move("docs/old.txt", "docs/new.txt") }, true},
		{"one non-docs file", func(r *repo) { r.change("docs/guide.md", "main.go") }, false},
		{"docsx lookalike", func(r *repo) { r.change("docsx/page.txt") }, false},
		{"md.txt lookalike", func(r *repo) { r.change("notes.md.txt") }, false},
		{"nested docs", func(r *repo) { r.change("sub/docs/page.txt") }, false},
		{"non-docs file with a newline", func(r *repo) { r.change("odd\nname.txt") }, false},
		{"deleted non-docs file", func(r *repo) { r.remove("main.go") }, false},
		{"rename from docs to non-docs", func(r *repo) { r.move("docs/old.txt", "lib/old.txt") }, false},
		{"rename from non-docs into docs", func(r *repo) { r.move("main.go", "docs/main.go") }, false},
		{"rename from markdown to non-markdown", func(r *repo) { r.move("README.md", "README.txt") }, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			certified := r.head()
			tc.change(r)
			if tc.accepted {
				accept(t, r, newGitHub(certified))
			} else {
				refuse(t, r, newGitHub(certified), "does not certify")
			}
		})
	}
}

func TestRenameListsBothPaths(t *testing.T) {
	r := newRepo(t)
	certified := r.head()
	r.move("docs/old.txt", "docs/new.txt")
	got := strings.Join(accept(t, r, newGitHub(certified)).ChangedPaths, ",")
	if got != "docs/new.txt,docs/old.txt" {
		t.Fatalf("changed paths = %s", got)
	}
}

func TestCertifiedCommitMustBeAnAncestor(t *testing.T) {
	r := newRepo(t)
	base := r.head()
	r.git("checkout", "-q", "-b", "side")
	side := r.change("docs/side.md")
	r.git("checkout", "-q", base)
	r.git("checkout", "-q", "-B", "main")
	r.change("docs/main.md")
	// Only docs files differ between the two commits.
	refuse(t, r, newGitHub(side), "does not certify")
}

func TestNewestQualifyingCommit(t *testing.T) {
	t.Run("both qualify", func(t *testing.T) {
		r := newRepo(t)
		older := r.head()
		newer := r.change("docs/guide.md")
		r.change("README.md")
		for _, order := range [][]string{{older, newer}, {newer, older}} {
			g := newGitHub(order...)
			g.evidence = map[string]bool{newer: true}
			if got := accept(t, r, g).CertifiedCommit; got != newer {
				t.Fatalf("order %v: certified = %s, want %s", order, got, newer)
			}
		}
	})
	t.Run("a newer commit that does not qualify is skipped", func(t *testing.T) {
		r := newRepo(t)
		older := r.head()
		r.change("main.go")
		r.change("docs/guide.md")
		g := newGitHub(older)
		if _, err := r.run(g); err == nil {
			t.Fatal("a non-docs change after the older commit passed")
		}
	})
	t.Run("a nearer commit that qualifies wins over one that does not", func(t *testing.T) {
		r := newRepo(t)
		older := r.head()
		r.change("main.go")
		newer := r.change("docs/guide.md")
		r.change("README.md")
		g := newGitHub(older, newer)
		g.evidence = map[string]bool{older: true}
		refuse(t, r, g, "Browser evidence") // Older does not qualify, newer has no evidence.
		g.evidence = map[string]bool{newer: true}
		if got := accept(t, r, g).CertifiedCommit; got != newer {
			t.Fatalf("certified = %s", got)
		}
	})
	t.Run("no fallback to the older commit", func(t *testing.T) {
		r := newRepo(t)
		older := r.head()
		newer := r.change("docs/guide.md")
		r.change("README.md")
		for _, order := range [][]string{{older, newer}, {newer, older}} {
			g := newGitHub(order...)
			g.evidence = map[string]bool{older: true}
			refuse(t, r, g, "Browser evidence")
		}
	})
}

// A merge of a short branch that ends at certified commit A and a long
// branch whose tip is one commit after certified commit B. A is one parent
// link from the tag and B is two, but the tag has fewer commits that B does
// not have, so B is nearer by the reachable-set count.
func TestMergeDistanceIsReachableSetCount(t *testing.T) {
	r := newRepo(t)
	root := r.head()
	r.git("checkout", "-q", "-b", "short")
	short := r.change("docs/short.md")
	r.git("checkout", "-q", root)
	r.git("checkout", "-q", "-b", "long")
	var long string
	for i, name := range []string{"1", "2", "3", "4", "5"} {
		sha := r.change("docs/long" + name + ".md")
		if i == 3 {
			long = sha
		}
	}
	r.git("checkout", "-q", "-B", "main")
	r.git("merge", "-q", "--no-ff", "-m", "merge", "short")
	g := newGitHub(short, long)
	g.evidence = map[string]bool{long: true}
	if got := accept(t, r, g).CertifiedCommit; got != long {
		t.Fatalf("certified = %s, want the commit with the smaller reachable-set count", got)
	}
	g.evidence = map[string]bool{short: true}
	refuse(t, r, g, "Browser evidence")
}

func TestCommentParsing(t *testing.T) {
	r := newRepo(t)
	tagged := r.head()
	upper := strings.ToUpper(tagged)
	tests := []struct {
		name     string
		body     string
		accepted bool
	}{
		{"exact line", "Certified commit: " + tagged, true},
		{"surrounded by text", "Evidence attached.\nCertified commit: " + tagged + "\nThanks.", true},
		{"trailing spaces", "Certified commit: " + tagged + "   ", true},
		{"trailing tab", "Certified commit: " + tagged + "\t", true},
		{"carriage return", "Certified commit: " + tagged + "\r\n", true},
		{"upper case", "Certified commit: " + upper, true},
		{"two lines", "Certified commit: deadbeef\nCertified commit: " + tagged, true},
		{"suffix", "Certified commit: " + tagged + "x", false},
		{"39 digits", "Certified commit: " + tagged[:39], false},
		{"41 digits", "Certified commit: " + tagged + "0", false},
		{"no space", "Certified commit:" + tagged, false},
		{"two spaces", "Certified commit:  " + tagged, false},
		{"prefix", "I certified commit: " + tagged, false},
		{"lower case words", "certified commit: " + tagged, false},
		{"leading space", " Certified commit: " + tagged, false},
		{"non-hex digits", "Certified commit: " + strings.Repeat("g", 40), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := newGitHub(tagged)
			g.comments = []Comment{{Body: tc.body, AuthorAssociation: "OWNER"}}
			if tc.accepted {
				if got := accept(t, r, g).CertifiedCommit; got != tagged {
					t.Fatalf("certified = %s", got)
				}
			} else {
				refuse(t, r, g, "does not certify")
			}
		})
	}
}

func TestReleaseCommitMustBeFullLowerCaseHex(t *testing.T) {
	r := newRepo(t)
	for _, commit := range []string{"", "HEAD", r.head()[:12], strings.ToUpper(r.head())} {
		_, err := Run(context.Background(), Config{Commit: commit, Issue: 51}, execGit{Dir: r.dir}, newGitHub(r.head()))
		if err == nil {
			t.Errorf("commit %q accepted", commit)
		}
	}
}

// Every failure of an external call aborts the gate. The failing call
// returns data as well as the error, and the gate must not use the data.
func TestFailuresAbortTheGate(t *testing.T) {
	// The tree has an older certified commit with evidence and a nearer
	// one without. A failure while the gate examines the nearer one must
	// not select the older one.
	setup := func(t *testing.T) (*repo, string, string) {
		t.Helper()
		r := newRepo(t)
		older := r.head()
		newer := r.change("docs/guide.md")
		r.change("README.md")
		return r, older, newer
	}
	gitFailures := []struct {
		name string
		rule func(newer string) faultRule
		want string
	}{
		{"history list fails after partial output", func(string) faultRule { return faultRule{err: errInjected} }, "list the history"},
		{"object read error on the nearest candidate: diff", func(newer string) faultRule {
			return faultRule{match: diffPrefix + newer, out: "docs/partial.md\x00", err: errInjected}
		}, "list the changes"},
		{"object read error on the nearest candidate: count", func(newer string) faultRule {
			return faultRule{match: "rev-list --count " + newer, out: "1\n", err: errInjected}
		}, "count the commits"},
		{"diff output without a final NUL", func(newer string) faultRule {
			return faultRule{match: diffPrefix + newer, out: "docs/guide.md"}
		}, "ends inside a path"},
		{"diff output with an empty path", func(newer string) faultRule {
			return faultRule{match: diffPrefix + newer, out: "docs/a.md\x00\x00"}
		}, "empty path"},
		{"count is not a number", func(newer string) faultRule {
			return faultRule{match: "rev-list --count " + newer, out: "many\n"}
		}, "unexpected output"},
		{"count is negative", func(newer string) faultRule {
			return faultRule{match: "rev-list --count " + newer, out: "-1\n"}
		}, "unexpected output"},
	}
	for _, tc := range gitFailures {
		t.Run(tc.name, func(t *testing.T) {
			r, older, newer := setup(t)
			g := newGitHub(older, newer)
			g.evidence = map[string]bool{older: true}
			rule := tc.rule(newer)
			if tc.name == "history list fails after partial output" {
				// The partial list holds every commit, so a gate that used it
				// would accept.
				rule.match = "rev-list " + r.head()
				rule.out = r.git("rev-list", "HEAD") + "\n"
			}
			refuse(t, r, g, tc.want, rule)
		})
	}

	t.Run("history lines are malformed", func(t *testing.T) {
		r, older, newer := setup(t)
		g := newGitHub(older, newer)
		refuse(t, r, g, "unexpected line", faultRule{match: "rev-list " + r.head(), out: r.head() + "\nnot a commit\n"})
	})
	t.Run("history lacks the release commit", func(t *testing.T) {
		r, older, newer := setup(t)
		g := newGitHub(older, newer)
		refuse(t, r, g, "does not hold the commit", faultRule{match: "rev-list " + r.head(), out: older + "\n"})
	})
	t.Run("commit time fails", func(t *testing.T) {
		r, older, newer := setup(t)
		g := newGitHub(newer, older)
		refuse(t, r, g, "read the commit time", faultRule{match: "log -1", out: "1700000000\n", err: errInjected})
	})
	t.Run("commit time is not a number", func(t *testing.T) {
		r, older, newer := setup(t)
		g := newGitHub(newer, older)
		refuse(t, r, g, "read the commit time", faultRule{match: "log -1", out: "yesterday\n"})
	})

	githubFailures := []struct {
		name     string
		failWith func(g *fakeGitHub)
		want     string
	}{
		{"issue state", func(g *fakeGitHub) { g.stateErr = errInjected }, "read certification issue"},
		{"comments after partial data", func(g *fakeGitHub) { g.commentsErr = errInjected }, "read the comments"},
		{"workflow runs after partial data", func(g *fakeGitHub) { g.runsErr = errInjected }, "list browsers.yml runs"},
		{"artifacts after partial data", func(g *fakeGitHub) { g.artifactErr = errInjected }, "list the artifacts of run"},
	}
	for _, tc := range githubFailures {
		t.Run(tc.name, func(t *testing.T) {
			r, _, newer := setup(t)
			g := newGitHub(newer)
			tc.failWith(g)
			refuse(t, r, g, tc.want)
		})
	}
}

func TestReportAndOutputFailures(t *testing.T) {
	result := &Result{
		Commit: strings.Repeat("a", 40), CertifiedCommit: strings.Repeat("b", 40),
		ChangedPaths: []string{"docs/a.md", "docs/odd\nname.md"}, BrowserRun: 1, CapacityRun: 2, SourceDateEpoch: 1700000000,
	}
	t.Run("report is written once with quoted odd names", func(t *testing.T) {
		var out bytes.Buffer
		if err := report(&out, result); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "  docs/a.md\n") || !strings.Contains(out.String(), `"docs/odd\nname.md"`) {
			t.Fatalf("report:\n%s", out.String())
		}
	})
	t.Run("report write fails", func(t *testing.T) {
		if err := report(failingWriter{}, result); err == nil {
			t.Fatal("a failed report write passed")
		}
	})
	t.Run("output file holds both values", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "out")
		if err := os.WriteFile(path, []byte("earlier=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := writeOutputs(path, result); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := "earlier=1\ncertified_commit=" + result.CertifiedCommit + "\nsource_date_epoch=1700000000\n"
		if string(got) != want {
			t.Fatalf("output = %q, want %q", got, want)
		}
	})
	t.Run("output path is a directory", func(t *testing.T) {
		if err := writeOutputs(t.TempDir(), result); err == nil {
			t.Fatal("a directory as output passed")
		}
	})
	t.Run("output write fails", func(t *testing.T) {
		if _, err := os.Stat("/dev/full"); err != nil {
			t.Skip("no /dev/full")
		}
		if err := writeOutputs("/dev/full", result); err == nil {
			t.Fatal("a full device passed")
		}
	})
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }
