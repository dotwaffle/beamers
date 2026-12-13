# Workflow

This document tells an agent how to check, prove, and review a change in this repository.

## The gate

Before each commit, run `go build ./...` and `go vet ./...`.
Each commit must build on its own, so that the history stays bisectable.
Make a few large logical commits, not many small ones.

Run `mise run check` once at the tip of a pull request, before you push.
Also run `go test -race -count=1 ./acceptance` at the tip.
It runs the browser tests, the linters, the migration check, the race tests, the vulnerability check, and the build.
CI runs the full gate again on each push.

The gate takes about 100 to 140 seconds when its steps run at the same time.
The race tests are the longest step.

CI also checks that `go generate ./...` changes no file, and the gate does not.
Run `go generate ./...` and `git status --short` before you push.

## Tests that need a Unix socket

Some tests in `internal/server`, `internal/hostsocket`, `cmd/beamers`, and `acceptance` open a Unix socket.
A command sandbox that forbids Unix sockets makes them fail with "operation not permitted".
Report those tests as not run.
Run them where sockets are permitted before a pull request merges.

## Prove each guard

A test that covers a refusal, a validation rule, or a fix must be able to fail.
Break the production line that the test covers, run the test, and confirm that it fails.
Then restore the line.
A mutation that does not compile proves nothing.

Give a test that starts the server a context with a time limit.
A mutation that removes a refusal can make the server run until the test times out.

## Traps

These mistakes passed a local test run in past changes.

- A command that records a refusal commits it in the same transaction as every write before it.
  Run each store check before the first write of a command.
  An error that `Apply` returns rolls the command back and records no receipt.
- Generate templ code with `go generate ./<package>`.
  A `templ generate -f` from the repository root writes another source path into the generated file, and the CI check then fails.
- Schema text limits count characters (`MaxRuneLen`), not bytes.
  A route body limit allows `maxEncodedCharacterBytes` (12) bytes for each character of its text fields.
- In JavaScript tests, do not pass fake DOM nodes to `assert.equal` or `assert.deepEqual`.
  A failure prints the whole linked graph of nodes and can use all memory.
  Compare one field, such as the ID, and run `node --test` under a memory limit (`ulimit -v`).
- `t.Context()` is canceled before the functions of `t.Cleanup` run.
  Roll back a transaction of a test in the test body, not in a cleanup.
- The acceptance tests run a binary that `go build` makes in a child process.
  Their cached result depends on the size and time stamp of each module file, not on its content.
  Do not edit the tree while they run, and run `go test -count=1 ./acceptance` to get a result that does not come from the cache.

## Review

A stage of planned work gets one independent review of its design before code, when the stage changes a contract, a protocol, concurrency, or security behavior.
A pull request that changes a contract, a protocol, concurrency, or security behavior gets one independent review of the finished change before it merges.
A mechanical pull request, such as a deletion or a docs change, needs no review.
Check each finding against the code before you act on it.
Fix each finding that causes real harm in the same pull request.
File a finding that holds only under a stricter reading as an issue.

A design states its guarantee, what it does not promise, and its accepted limits.
Ask the maintainer where a contract line is drawn.

## Prose

Use American spelling.
Write one sentence per line in Markdown, also inside list items.
Do not use an em dash.

## Commits

Use the subject form `subsystem: Summary phrase`.
Stage files by explicit path.
Write commit bodies as plain text without links.

## Security

This repository is public.
Do not file a security finding as a public issue.
A commit message or a pull request describes the fix and gives no exploit recipe.
Do not print key material, tokens, or passwords in logs, errors, or test output.
