# Workflow

This document tells an agent how to check, prove, and review a change in this repository.

## The gate

Run `mise run check` before each commit.
It runs the browser tests, the linters, the migration check, the race tests, the vulnerability check, and the build.
Each commit must pass the gate on its own.

The gate takes about 80 seconds when its steps run at the same time.
The race tests are the longest step.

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

## Review

A stage of planned work gets one independent review of its design before code, when the stage changes a contract, a protocol, concurrency, or security behavior.
Each pull request gets one independent review of the finished change before it merges.
Check each finding against the code before you act on it.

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
