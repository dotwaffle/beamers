# Beamers

Beamers is a venue-local application that operates a live event and shows its actual state.
It runs at conferences and demoparties as one server process with one SQLite database.

- Crew Members publish a Schedule, start and end Sessions, adjust live timing, control Competition output, and issue temporary Overrides.
- Displays are browsers on screens with no keyboard.
  They enroll with a code, show the Views that the crew assigns, and recover after a lost connection.
- Attendees browse the public Schedule without an Account.
  With an Account they can save Favorite Sessions, submit Competition Entries, and vote.

A Session becomes Live or Ended when a Crew Member says so, not when its planned time passes.
Each screen then shows that state.
The server needs no internet access at the venue.

## Status

Beamers is before its first release.
The database schema can change without a migration path until version one.
No license has been chosen yet, so the code is public to read but carries no permission to use or redistribute it.

## Try the demo

You need Go 1.27 or later.
[mise](https://mise.jdx.dev) installs the exact tools that `mise.lock` names.

```sh
mise install
go run ./cmd/beamers demo
```

Open <http://localhost:8080>.
The demo holds two Event days of sample data, and each sample Account has the password `demo`.

The demo listens on all network interfaces and uses plain HTTP, so that you can open it from a phone or a second screen.
Run it only on a network that you trust.
Without `--data-dir` it keeps its data in a temporary directory and deletes that directory on a clean stop.

## Run the checks

```sh
mise run check
```

This runs the linters, the migration check, the tests with the race detector, the JavaScript tests, and the vulnerability scan.

## Documents

- [Design](docs/design.md): the product, the architecture, and an index of the decision records.
- [Glossary](GLOSSARY.md): the terms that the code, the interface, and the documents use.
- [Deployment](docs/deployment.md): systemd and Compose installations, Backup, Restore, and upgrades.
- [Capacity](docs/capacity.md): the rated Event sizes and how they are measured.
- [Browser certification](docs/browser-certification.md): the supported browsers and how they are tested.
- [Decision records](docs/adr/): one file for each architecture decision.
