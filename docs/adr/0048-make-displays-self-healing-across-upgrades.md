# Make Displays self-healing across upgrades

Status: amended by ADR-0064

Displays never require a manual browser refresh for an ordinary server restart, upgrade, transport interruption, or recoverable rendering failure.
They keep their last rendered frame, show the disconnection indicator, reconnect with bounded backoff and jitter, obtain an authoritative snapshot, and resume live updates.
Asset URLs are content-addressed so cached files from different builds cannot be mixed.
One asset version covers every Display asset the renderer depends on, including its stylesheet, so markup, styles, and page code can never disagree.
A stylesheet change therefore invalidates a Display exactly as a page-code change does, which is how a presentation fix reaches a kiosk that has been running for days.

During Maintenance Mode, an output Display remains connected to the maintenance shell, retains its last committed frame, and shows a discreet accessible Stale marker distinct from Disconnected.
Interactive Crew Clients instead show the maintenance state and return to their requested page when readiness returns.

The Display state protocol remains backward-compatible within version one where practical.
Every connection and snapshot identifies its protocol version.
If a new server cannot serve the running client, the Display first verifies that the new entry document is reachable, then performs a controlled reload of its server-hosted assets automatically.
Failed preflight or reload attempts retain the old frame where the browser permits and retry without forming a reload loop.

Crew pages identify their server build as well.
A stale page may continue to read compatible information, but the server rejects its mutations with a reload-required result rather than interpreting an obsolete command shape.
The page then reloads automatically while preserving any safe unsent input when possible.

Page code handles transport, snapshot-gap, protocol, asset, and recoverable renderer failures.
A kiosk process supervisor handles browser-process exit.
Revoked Enrollment credentials, unsupported browser behavior, operating-system failure, and hardware failure remain explicit intervention cases; self-healing does not weaken authentication or conceal an unrecoverable fault.
