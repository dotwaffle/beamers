package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// countingWriter counts calls, and keeps the text.
type countingWriter struct {
	writes int
	text   strings.Builder
	err    error
	closed int
	closeE error
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.err != nil {
		return 0, w.err
	}
	return w.text.Write(p)
}

func (w *countingWriter) Close() error {
	w.closed++
	return w.closeE
}

var sampleResult = &Result{
	Commit: strings.Repeat("a", 40), CertifiedCommit: strings.Repeat("b", 40),
	ChangedPaths: []string{"docs/a.md"}, BrowserRun: 1, CapacityRun: 2, SourceDateEpoch: 1700000000,
}

func TestReportIsOneWrite(t *testing.T) {
	var w countingWriter
	if err := report(&w, sampleResult); err != nil {
		t.Fatal(err)
	}
	if w.writes != 1 {
		t.Fatalf("report used %d writes", w.writes)
	}
}

func TestOutputsAreOneWriteAndAClose(t *testing.T) {
	var w countingWriter
	if err := writeOutputsTo(&w, "out", sampleResult); err != nil {
		t.Fatal(err)
	}
	want := "certified_commit=" + sampleResult.CertifiedCommit + "\nsource_date_epoch=1700000000\n"
	if w.writes != 1 || w.closed != 1 || w.text.String() != want {
		t.Fatalf("writes = %d, closes = %d, text = %q", w.writes, w.closed, w.text.String())
	}
}

func TestOutputCloseAndWriteFailures(t *testing.T) {
	closeFails := &countingWriter{closeE: errors.New("close failed")}
	if err := writeOutputsTo(closeFails, "out", sampleResult); err == nil || !strings.Contains(err.Error(), "close failed") {
		t.Fatalf("close failure: %v", err)
	}
	writeFails := &countingWriter{err: errors.New("write failed"), closeE: errors.New("close failed")}
	err := writeOutputsTo(writeFails, "out", sampleResult)
	if err == nil || !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("write failure: %v", err)
	}
	if writeFails.closed != 1 {
		t.Fatalf("the file was closed %d times after a failed write", writeFails.closed)
	}
}

func TestEmit(t *testing.T) {
	env := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	t.Run("output file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "out")
		var w countingWriter
		if err := emit(&w, env(map[string]string{"GITHUB_OUTPUT": path, "GITHUB_ACTIONS": "true"}), sampleResult); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(got), "source_date_epoch=1700000000") {
			t.Fatalf("file = %q, %v", got, err)
		}
		if strings.Contains(w.text.String(), "source_date_epoch=") {
			t.Fatal("values were printed as well")
		}
	})
	t.Run("actions without an output file", func(t *testing.T) {
		var w countingWriter
		err := emit(&w, env(map[string]string{"GITHUB_ACTIONS": "true"}), sampleResult)
		if err == nil || !strings.Contains(err.Error(), "GITHUB_OUTPUT") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("outside actions the values are printed", func(t *testing.T) {
		var w countingWriter
		if err := emit(&w, env(nil), sampleResult); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(w.text.String(), "source_date_epoch=1700000000\n") {
			t.Fatalf("output = %q", w.text.String())
		}
	})
	t.Run("a failed fallback write is an error", func(t *testing.T) {
		// The first write, the report, succeeds. The second fails.
		w := &failSecondWrite{}
		if err := emit(w, env(nil), sampleResult); err == nil {
			t.Fatal("a failed write of the values passed")
		}
	})
}

type failSecondWrite struct{ writes int }

func (w *failSecondWrite) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

// The gate lists paths from the top of the repository with the options that
// it names, whatever the settings of the user or the repository say.
func TestGitIsolation(t *testing.T) {
	t.Run("diff.relative from a subdirectory", func(t *testing.T) {
		r := newRepo(t)
		certified := r.head()
		r.change("docs/guide.md", "main.go")
		r.git("config", "diff.relative", "true")
		// A runner in a subdirectory, without the top-level resolution,
		// lists only the paths below it unless the diff says --no-relative.
		sub := execGit{Dir: filepath.Join(r.dir, "docs")}
		_, err := Run(context.Background(), Config{Commit: r.head(), Issue: 51}, sub, newGitHub(certified))
		if err == nil || !strings.Contains(err.Error(), "does not certify") {
			t.Fatalf("a change to main.go passed from a subdirectory: %v", err)
		}
	})
	t.Run("top level from a subdirectory", func(t *testing.T) {
		r := newRepo(t)
		top, err := newExecGit(context.Background(), filepath.Join(r.dir, "docs"))
		if err != nil {
			t.Fatal(err)
		}
		want, err := filepath.EvalSymlinks(r.dir)
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := filepath.EvalSymlinks(top.Dir); got != want {
			t.Fatalf("top = %q, want %q", top.Dir, want)
		}
	})
	t.Run("a gitlink change with diff.ignoreSubmodules", func(t *testing.T) {
		r := newRepo(t)
		r.git("update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",vendor/sub")
		r.git("commit", "-q", "-m", "gitlink")
		certified := r.head()
		r.git("update-index", "--cacheinfo", "160000,"+strings.Repeat("2", 40)+",vendor/sub")
		r.git("commit", "-q", "-m", "gitlink moves")
		r.git("config", "diff.ignoreSubmodules", "all")
		refuse(t, r, newGitHub(certified), "does not certify")
	})
	t.Run("replacement objects are ignored", func(t *testing.T) {
		r := newRepo(t)
		base := r.head()
		doc := r.change("docs/guide.md")
		// With the replacement the later commit reads as the earlier one,
		// so a count of the commits between them would be zero.
		r.git("replace", doc, base)
		distance, err := commitDistance(context.Background(), execGit{Dir: r.dir}, base, doc)
		if err != nil || distance != 1 {
			t.Fatalf("distance = %d, %v", distance, err)
		}
	})
	t.Run("the environment is an allowlist", func(t *testing.T) {
		inherited := []string{"PATH=/bin", "HOME=/home/x", "TMPDIR=/tmp", "LANG=de_DE", "LC_ALL=de_DE", "PATHX=1", "XHOME=1"}
		for _, name := range testedVariables {
			inherited = append(inherited, name+"=/x")
		}
		want := "PATH=/bin HOME=/home/x TMPDIR=/tmp LC_ALL=C GIT_NO_REPLACE_OBJECTS=1 GIT_CONFIG_NOSYSTEM=1"
		if got := strings.Join(gitEnvironment(inherited), " "); got != want {
			t.Fatalf("env = %s", got)
		}
		if got := strings.Join(gitEnvironment(nil), " "); got != "LC_ALL=C GIT_NO_REPLACE_OBJECTS=1 GIT_CONFIG_NOSYSTEM=1" {
			t.Fatalf("empty env = %s", got)
		}
	})
}

// A variable that changes what git sees must have no effect. Each case sets
// a variable that would change the history or the repository, and the gate
// must still accept a certified ancestor of the tag.
// testedVariables lists every variable that TestGitVariablesHaveNoEffect sets.
var testedVariables = []string{
	"GIT_GRAFT_FILE", "GIT_SHALLOW_FILE", "GIT_COMMON_DIR", "GIT_DIR", "GIT_WORK_TREE",
	"GIT_INDEX_FILE", "GIT_NAMESPACE", "GIT_CONFIG_COUNT", "GIT_CONFIG_GLOBAL",
}

func TestGitVariablesHaveNoEffect(t *testing.T) {
	r := newRepo(t)
	certified := r.head()
	r.change("docs/guide.md")
	tagged := r.head()
	other := newRepo(t)
	graft := filepath.Join(t.TempDir(), "grafts")
	if err := os.WriteFile(graft, []byte(tagged+"\n"), 0o600); err != nil { // The tag becomes a root.
		t.Fatal(err)
	}
	shallow := filepath.Join(t.TempDir(), "shallow")
	if err := os.WriteFile(shallow, []byte(tagged+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string][2]string{
		"graft file":    {"GIT_GRAFT_FILE", graft},
		"shallow file":  {"GIT_SHALLOW_FILE", shallow},
		"common dir":    {"GIT_COMMON_DIR", filepath.Join(other.dir, ".git")},
		"git dir":       {"GIT_DIR", filepath.Join(other.dir, ".git")},
		"work tree":     {"GIT_WORK_TREE", other.dir},
		"index file":    {"GIT_INDEX_FILE", filepath.Join(other.dir, "index")},
		"namespace":     {"GIT_NAMESPACE", "elsewhere"},
		"config count":  {"GIT_CONFIG_COUNT", "bogus"},
		"global config": {"GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "missing")},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(env[0], env[1])
			result, err := Run(context.Background(), Config{Commit: tagged, Issue: 51}, execGit{Dir: r.dir}, newGitHub(certified))
			if err != nil || result.CertifiedCommit != certified {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
		})
	}
	// The same variables do change what plain git sees, so the cases above
	// test the gate and not an inert setting.
	t.Run("the graft file is live", func(t *testing.T) {
		cmd := exec.CommandContext(context.Background(), "git", "-C", r.dir, "rev-list", tagged)
		cmd.Env = append(os.Environ(), "GIT_GRAFT_FILE="+graft, "GIT_NO_REPLACE_OBJECTS=1")
		out, err := cmd.Output()
		if err != nil || strings.Count(string(out), "\n") != 1 {
			t.Fatalf("this git ignores GIT_GRAFT_FILE: %q, %v", out, err)
		}
	})
}

// An invalid GIT_CONFIG_COUNT stops plain git, so the case in the table
// above has an effect that the gate must keep out.
func TestInvalidConfigCountBreaksPlainGit(t *testing.T) {
	r := newRepo(t)
	cmd := exec.CommandContext(context.Background(), "git", "-C", r.dir, "rev-parse", "HEAD")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_COUNT=bogus")
	if out, err := cmd.Output(); err == nil {
		t.Fatalf("plain git accepted the invalid count: %q", out)
	}
}

// A shallow repository and a repository with a graft file are refused before
// the history is listed.
func TestRepositoryState(t *testing.T) {
	t.Run("shallow", func(t *testing.T) {
		r := newRepo(t)
		certified := r.head()
		r.change("docs/guide.md")
		clone := filepath.Join(t.TempDir(), "clone")
		r.git("clone", "-q", "--depth", "1", "file://"+r.dir, clone)
		tagged := r.head()
		_, err := Run(context.Background(), Config{Commit: tagged, Issue: 51}, execGit{Dir: clone}, newGitHub(certified))
		if err == nil || !strings.Contains(err.Error(), "shallow") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("grafts", func(t *testing.T) {
		r := newRepo(t)
		certified := r.head()
		r.change("docs/guide.md")
		if err := os.MkdirAll(filepath.Join(r.dir, ".git", "info"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.dir, ".git", "info", "grafts"), []byte(r.head()+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		refuse(t, r, newGitHub(certified), "grafts")
	})
	t.Run("an empty graft file is fine", func(t *testing.T) {
		r := newRepo(t)
		certified := r.head()
		r.change("docs/guide.md")
		if err := os.MkdirAll(filepath.Join(r.dir, ".git", "info"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(r.dir, ".git", "info", "grafts"), []byte("\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		accept(t, r, newGitHub(certified))
	})
	t.Run("the git commands fail", func(t *testing.T) {
		r := newRepo(t)
		certified := r.head()
		for _, rule := range []faultRule{
			{match: "--is-shallow-repository", err: errInjected},
			{match: "--is-shallow-repository", out: "maybe\n"},
			{match: "--git-common-dir", err: errInjected},
		} {
			refuse(t, r, newGitHub(certified), "", rule)
		}
	})
}
