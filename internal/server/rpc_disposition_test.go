package server

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The disposition record of ADR 0062. The test goes away with the generated
// Connect code (issue #261).
const rpcDispositionPath = "../../docs/research/connect-rpc-disposition.md"

var (
	connectProcedurePattern = regexp.MustCompile(
		`Procedure = "/beamers\.[a-z]+\.v1\.([A-Za-z]+)/([A-Za-z]+)"`,
	)
	dispositionRowPattern = regexp.MustCompile(
		`^\| (\d+) \| ([A-Za-z]+\.[A-Za-z]+) \| ([^|]*) \|`,
	)
)

func TestEveryConnectProcedureHasOneDisposition(t *testing.T) {
	t.Parallel()
	procedures := connectProcedures(t, "../../gen")
	if len(procedures) == 0 {
		t.Fatal("found no Connect procedure constants")
	}
	content, err := os.ReadFile(rpcDispositionPath)
	if err != nil {
		t.Fatalf("read disposition record: %v", err)
	}
	if problems := checkDispositions(procedures, string(content)); len(problems) != 0 {
		t.Fatalf("disposition record:\n%s", strings.Join(problems, "\n"))
	}
}

func TestDispositionCheckRefusesMissingAndUnknownRows(t *testing.T) {
	t.Parallel()
	procedures := map[string]bool{"Service.First": true, "Service.Second": true}
	table := "| 1 | Service.First | html | - | x |\n| 2 | Service.Second | json | - | x |\n"
	if problems := checkDispositions(procedures, table); len(problems) != 0 {
		t.Fatalf("complete table: %v", problems)
	}
	cases := map[string]string{
		"missing row":   "| 1 | Service.First | html | - | x |\n",
		"unknown row":   table + "| 3 | Service.Third | html | - | x |\n",
		"duplicate row": table + "| 3 | Service.First | html | - | x |\n",
		"two kinds":     "| 1 | Service.First | json + control | - | x |\n| 2 | Service.Second | json | - | x |\n",
		"dropped":       "| 1 | Service.First | drop | - | x |\n| 2 | Service.Second | json | - | x |\n",
		"reused number": "| 1 | Service.First | html | - | x |\n| 1 | Service.Second | json | - | x |\n",
	}
	for name, content := range cases {
		if problems := checkDispositions(procedures, content); len(problems) == 0 {
			t.Errorf("%s: check found no problem", name)
		}
	}
}

// connectProcedures returns Service.Method for each procedure constant of
// the generated Connect code under root.
func connectProcedures(t *testing.T, root string) map[string]bool {
	t.Helper()
	procedures := make(map[string]bool)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() || !strings.HasSuffix(path, ".connect.go") {
			return walkErr
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, match := range connectProcedurePattern.FindAllStringSubmatch(string(content), -1) {
			procedures[match[1]+"."+match[2]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("read generated Connect code: %v", err)
	}
	return procedures
}

// checkDispositions returns one problem for each procedure without exactly
// one row, each row without a procedure, and each row that does not name
// exactly one of the dispositions html, control and json.
func checkDispositions(procedures map[string]bool, content string) []string {
	var problems []string
	rows := make(map[string]int)
	numbers := make(map[string]bool)
	for line := range strings.SplitSeq(content, "\n") {
		match := dispositionRowPattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		number, procedure, disposition := match[1], match[2], strings.TrimSpace(match[3])
		rows[procedure]++
		if numbers[number] {
			problems = append(problems, "row number "+number+" is used twice")
		}
		numbers[number] = true
		switch disposition {
		case "html", "control", "json":
		default:
			problems = append(problems, procedure+" has disposition "+disposition)
		}
		if !procedures[procedure] {
			problems = append(problems, procedure+" names no Connect procedure")
		}
	}
	for procedure := range procedures {
		if rows[procedure] != 1 {
			problems = append(problems, procedure+" has no single row")
		}
	}
	return problems
}
