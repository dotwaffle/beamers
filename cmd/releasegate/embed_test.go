package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// listedPackage holds the fields of go list -json that name embedded files.
type listedPackage struct {
	Dir             string   `json:"Dir"`
	EmbedFiles      []string `json:"EmbedFiles"`
	TestEmbedFiles  []string `json:"TestEmbedFiles"`
	XTestEmbedFiles []string `json:"XTestEmbedFiles"`
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test directory")
		}
		dir = parent
	}
}

// embeddedFiles runs go list -deps -json for the patterns in the module
// root with extra environment, and returns the absolute path of every
// embedded file.
func embeddedFiles(t *testing.T, root string, env, flags, patterns []string) []string {
	t.Helper()
	args := append([]string{"list", "-deps"}, flags...)
	args = append(append(args, "-json"), patterns...)
	cmd := exec.CommandContext(t.Context(), "go", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v: %s", err, stderr.String())
	}
	var files []string
	decoder := json.NewDecoder(bytes.NewReader(out))
	for {
		var pkg listedPackage
		if err := decoder.Decode(&pkg); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode go list output: %v", err)
		}
		for _, list := range [][]string{pkg.EmbedFiles, pkg.TestEmbedFiles, pkg.XTestEmbedFiles} {
			for _, name := range list {
				files = append(files, filepath.Join(pkg.Dir, name))
			}
		}
	}
	return files
}

// A documentation-only change after certification relies on the fact that
// the binary embeds nothing under docs/ and no Markdown file. This test
// lists the embedded files of the host build and of the release build of
// cmd/beamers, with the environment that scripts/build-release.sh uses, and
// fails when one of them is a documentation file.
func TestNoDocumentationIsEmbedded(t *testing.T) {
	root := moduleRoot(t)
	builds := []struct {
		name     string
		env      []string
		flags    []string
		patterns []string
		// required is an embedded file that the inspection must list, so
		// that an inspection that misses a kind of embed fails.
		required string
	}{
		// The host build includes the test packages, which can embed files.
		{"host", nil, []string{"-test"}, []string{"./..."}, "cmd/releasegate/testdata/embedded.txt"},
		{
			"release",
			[]string{"CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64", "GOFLAGS=", "GOWORK=off"},
			nil,
			[]string{"./cmd/beamers"},
			"internal/frontend/css/",
		},
	}
	for _, build := range builds {
		t.Run(build.name, func(t *testing.T) {
			files := embeddedFiles(t, root, build.env, build.flags, build.patterns)
			inModule := 0
			found := false
			for _, file := range files {
				rel, inside, err := moduleRelative(root, file)
				if err != nil {
					t.Fatal(err)
				}
				// A dependency outside the module has no link to docs/.
				if !inside {
					continue
				}
				inModule++
				found = found || strings.HasPrefix(rel, build.required)
				if isDocumentation(rel) {
					t.Errorf("embedded file %s is documentation", rel)
				}
			}
			if !found {
				t.Fatalf("the inspection did not list %s", build.required)
			}
			if inModule == 0 {
				t.Fatal("go list found no embedded file in the module")
			}
		})
	}
}

// moduleRelative returns the slash-separated path of file below root, and
// whether file is inside root. A name that only starts with two dots, such
// as ..x, is inside.
func moduleRelative(root, file string) (rel string, inside bool, err error) {
	rel, err = filepath.Rel(root, file)
	if err != nil {
		return "", false, err
	}
	rel = filepath.ToSlash(rel)
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return rel, false, nil
	}
	return rel, true, nil
}

// isDocumentation reports whether a slash-separated path in the module is
// under docs/ or ends in .md.
func isDocumentation(rel string) bool {
	return strings.HasPrefix(rel, "docs/") || strings.HasSuffix(rel, ".md")
}

func TestModuleRelative(t *testing.T) {
	root := filepath.FromSlash("/repo")
	for file, want := range map[string]bool{
		"/repo/a": true, "/repo/..x/a.md": true, "/repo/docs/a": true,
		"/other/a": false, "/": false, "/repo/../x": false,
	} {
		_, inside, err := moduleRelative(root, filepath.FromSlash(file))
		if err != nil || inside != want {
			t.Errorf("%s: inside = %v, %v", file, inside, err)
		}
	}
	if _, _, err := moduleRelative("relative", "/abs"); err == nil {
		t.Error("a relative root and an absolute file passed")
	}
	for rel, want := range map[string]bool{
		"docs/a": true, "a.md": true, "x/y.md": true, "..x/a.md": true,
		"docsx/a": false, "a.md.txt": false, "..x/a": false, "docs": false,
	} {
		if isDocumentation(rel) != want {
			t.Errorf("isDocumentation(%q) = %v", rel, !want)
		}
	}
}
