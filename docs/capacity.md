# Capacity verification

Beamers certifies representative and rated Event profiles.
It retains a larger stress profile to expose scaling failures without promising the rated latency objective.

## Workload profiles

The named profiles are reproducible planning models, not claims about the exact infrastructure or staffing of the example Events.
[NetUK3](https://www.netuk.org/netuk3) and its [timetable](https://indico.netuk.org/event/3/timetable/) calibrate the small-conference profile.
[Nova 2026](https://2026.novaparty.org/) calibrates the small-demoparty profile.
The [FOSDEM 2026 schedule](https://fosdem.org/2026/schedule/) contributes 1,079 Events across 37 rooms to the large-conference profile.
The [EMF Camp 2026 schedule](https://www.emfcamp.org/schedule/2026) contributes 550 items with 583 occurrences across 66 venues and peaks at 37 concurrent occurrences.
Together, the sources support 40 concurrent lanes with headroom; the combined profile allows 70 locations for EMF Camp and retains FOSDEM's larger content bound.
[Revision 2026 results](https://www.pouet.net/party_results.php?which=1550&when=2026) calibrate the large-demoparty profile.

| Profile | Locations | Concurrent Lanes | Sessions + Entries | Displays | Active Crew | Downstream public readers |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Small conference | 6 | 3 | 75 | 20 | 10 | 500 |
| Small demoparty | 4 | 2 | 250 | 15 | 5 | 250 |
| Large conference | 70 | 40 | 1,500 | 150 | 75 | 10,000 |
| Large demoparty | 4 | 4 | 750 | 30 | 40 | 2,000 |
| Rated ceiling | 64 | 64 | 5,000 | 250 | 100 | 10,000 |
| Diagnostic stress | 64 | 64 | 25,000 | 500 | 200 | 10,000 |

Each public reader holds one Schedule event stream to the origin, so 10,000 readers hold 10,000 origin connections.
Schedule snapshot fetches do not go to the origin directly: one reader in 100 refetches the snapshot after an invalidation, through a coalescing conditional cache that sends one revalidation to the origin for each invalidation.
Display counts describe connected protocol clients that receive and decode committed Snapshots, not 500 Chromium rendering processes.

Representative profiles and the rated ceiling carry the latency objective.
The diagnostic stress profile must preserve correctness, progress, and bounded resource use while reporting the same measurements, but its latency is diagnostic.

## Certification topology

Certification runs on GitHub's standard `ubuntu-24.04` hosted runners.
Each profile records the runner environment, name, operating system, architecture, workflow run, commit, CPU count and model, memory, filesystem, storage source, and storage type so results retain their provenance.
Server and workload generator share the runner; the generator still uses fixed-rate arrivals with jitter after warmup rather than a response-dependent synchronized loop.

Each rated run samples at least 200 independent live commands.
Percentiles use the nearest-rank method.
Each command first produces p50, p95, p99, and maximum Display fanout latency; those per-command results are then summarized across commands rather than pooling every command-Display observation.
Certification compares the p50 of command p50s, p95 of command p95s, p99 of command p99s, and maximum of command maxima with the objectives below.
The commit-to boundary uses the server's command decision timestamp immediately before the durable transaction, conservatively including commit time rather than understating delivery latency.
The workload sends each live command through the Operations page form, as crew do, and ends the acknowledgment measurement at the form's redirect.
It then reads the decision timestamp at full precision from the Run history: the Actual Start of a Start, and the Target adjustment time of an Adjust Target.

The rated objectives are:

| Measurement | p50 | p95 | p99 | Maximum |
| --- | ---: | ---: | ---: | ---: |
| Durable live-command acknowledgment | 100 ms | 250 ms | 500 ms | 2 s |
| Commit to decoded Display Snapshot | 250 ms | 500 ms | 1 s | 2 s |
| Operator command to decoded Display Snapshot | - | 750 ms | - | - |
| Public freshness after commit | 7 s | 13 s | - | 15 s |

Online Stage Timer skew must remain at or below 250 milliseconds.
Public freshness timing begins after the mutation commits.

### Run a certification

The manual `Capacity` workflow certifies every representative and rated profile and runs the diagnostic stress profile:

```sh
gh workflow run Capacity --ref main -f profile=all
```

The default dispatch certifies only the rated profile.
With `profile=all`, the rated profile runs first; only a pass starts the other representative profiles and stress in parallel.
Certification fails when a representative or rated run is shorter than five minutes, collects fewer than 200 live commands, or misses a latency objective.
The stress profile remains diagnostic and cannot certify.
It fails if peak process memory exceeds 80 percent of runner memory or if goroutine or open-file maxima exceed the workload-derived bounds.
The bounds count each connection that a public reader, Display, or Crew console opens; in the combined topology, they count both ends of the connection.
The combined goroutine bound also allows Crew requests from five overlapping two-second console cycles, as an engineering allowance for a slow origin; it is not a measured percentile.
The workflow requires one `capacity.json` artifact per profile with runner facts, workload counts, sample counts, resource maxima, and latency percentiles.
Pass `-f profile=stress` or another profile name to rerun only one failed profile.

## Local diagnostics

For a non-certifying local correctness run:

```sh
BEAMERS_CAPACITY_SOAK=1 \
BEAMERS_CAPACITY_ROLE=combined \
BEAMERS_CAPACITY_PROFILE=small-conference \
BEAMERS_CAPACITY_DURATION=1m \
go test ./internal/server -run '^TestCapacityEnvelope$' -count=1 -timeout 15m
```

`GET /diagnostics` and authenticated `GET /admin/diagnostics` expose bounded capacity counts.
Crossing the tested Location or Lane, Session, Entry, or Display count changes capacity status to `warning`; Beamers still commits valid data.
The Session and Entry tested maxima are reported separately (`sessions` and `entries` warning codes) because the certified profiles above represent nearly all of their `SessionsAndEntries` envelope as Competition Entries under two real Sessions; a combined figure would otherwise imply Sessions themselves were exercised at Entry scale.
The Session tested maximum instead reflects the realistic Session fixture below.
Crew and downstream public-reader concurrency are delivery-topology measurements verified by the workload, not installation counts the origin can infer through a coalescing cache.

## Realistic Session soak fixture

The profiles above calibrate Locations, Lanes, Displays, Crew, and public-reader concurrency, but represent almost their entire `SessionsAndEntries` envelope as Competition Entries under two Sessions, so no soak scenario measured the read paths that scale with the number of *Sessions*: public Schedule build, Display Snapshot fan-out after a Publish, and Crew Rundown load.

`internal/server/capacity_realistic_test.go` adds a Session-heavy fixture instead: 200 individually published Sessions across 20 Lanes (20 Locations, one Lane apiece), grouped into 8 Tracks, moved through mixed lifecycles (Ended, Live, Canceled, and Scheduled) via the same `sessioncontrol` commands crew issue live, with a captured Public Schedule Baseline and 30 connected Displays.

```sh
go test ./internal/server -run '^TestRealisticCapacityFixtureBuildsMixedLifecycleSessions$' -v
go test ./internal/server -run '^$' \
  -bench 'BenchmarkCapacityRealistic' -benchtime=1x -benchmem -count=8
```

These benchmarks exercise this fixture:

- `BenchmarkCapacityRealisticPublicScheduleDirect` fetches the public Schedule route directly from the origin, bypassing the load generator's `capacityScheduleCache` front, so batching work in the Schedule build itself is what gets measured.
- `BenchmarkCapacityRealisticSessionsPageLoad` loads the crew Sessions page over HTTP, as the soak's crew consoles do: authentication, a cold Crew Rundown build, and the HTML render.
- `BenchmarkCapacityRealisticCrewRundownBuild` calls the cold Crew Rundown build in process.
  The Planning, Sessions, Control, and Entries pages share this build.
- `BenchmarkCapacityRealisticDisplaySnapshotFanoutAfterPublish` re-Publishes one incremental change each iteration and fans a Display Snapshot fetch out to every connected Display, measuring the batched Session Run lookups the rebuilt Snapshot depends on.

`internal/server/testdata/capacity_realistic_baseline.txt` records a `benchstat`-comparable baseline from before any of these paths were optimized; a later optimization ticket re-runs the same command and compares with `benchstat` rather than reasoning about the change from memory.
`internal/server/testdata/capacity_realistic_crew_baseline.txt` is the baseline of the two Crew Rundown benchmarks.
They replace `BenchmarkCapacityRealisticCrewRundownLoad`, which called the Crew Rundown RPC that issue #261 removed, so its rows in the earlier files have no successor.
