# Disposition of each Connect RPC

Recorded 2026-12-12 for ADR 0062 and issue #260.
ADR 0062 requires a recorded disposition for each of the 70 RPCs before any RPC is deleted.

Each row names exactly one disposition:

- `html`: a server-rendered HTML page already covers the RPC.
- `control`: a browser control covers the RPC.
  The control is a server-rendered form, or a button of the Program control page.
- `json`: a JSON handler serves the RPC to a first-party browser module.

Counts: 51 `html`, 10 `control`, 9 `json`, 0 dropped; total 70.
No action is dropped.
Until issue #261, the test `internal/server/rpc_disposition_test.go` failed when a Connect procedure had no row, or when a row named no procedure.
Issue #261 removed the RPCs, the generated code, and that test.
This record stays as history.

The Owner column names the issue that builds the interface: #260 is this work, #259 is the Display work of ADR 0064, and "-" means that nothing is built.
File and line references are to commit f10b763.

## Rows that need work

| # | RPC | Disposition | Owner | Interface |
| --- | --- | --- | --- | --- |
| 4 | CompetitionService.GetCompetition | json | #260 | No route of its own. `GET /crew/program/{sessionID}/channel` gives `entry_revision` on each Entry item, from the read transaction of the channel. |
| 13 | CompetitionService.PreviewEntryOrder | json | #260 | No route of its own. The channel response carries `entry_order` with `revision` and `fingerprint` for a Competition channel, from the read transaction of the channel. |
| 18 | DisplayService.GetSnapshot | json | #259 | `GET /display/frame` (ADR 0064). |
| 19 | DisplayService.Acknowledge | json | #259 | `POST /display/acknowledgment` (ADR 0064). |
| 20 | ProgramControlService.GetProgramChannel | json | #260 | `GET /crew/program/{sessionID}/channel?event_id=N`. The read commits elapsed progressive publication, so it requires the current client build and a first-party request. |
| 21 | ProgramControlService.ChangeControl | json | #260 | `POST /crew/program/{sessionID}/control`. A Disconnect button on the Program control page also uses this route. |
| 22 | ProgramControlService.SelectPreview | json | #260 | `POST /crew/program/{sessionID}/select-preview`. |
| 23 | ProgramControlService.Take | json | #260 | `POST /crew/program/{sessionID}/take`. |
| 24 | ProgramControlService.DeferEntry | json | #260 | `POST /crew/program/{sessionID}/defer-entry`. The Entries page form (`internal/server/entries.go:630`) stays. |
| 25 | ProgramControlService.ActOnResult | control | #260 | Program control page: buttons Reveal, Replay reveal, Skip to final and Skip from stage. They call `POST /crew/program/{sessionID}/result-action`. Store command `programcontrol.Service.ActOnResult` (`internal/programcontrol/programcontrol.go:1303`), Capability Table rows `ActOnPrizegivingResult*` (`internal/authz/table.go:135-138`). |
| 48 | RundownService.DeleteDraftSession | control | #260 | Planning page, Materialized Draft, per Session: `action=delete-draft-session`. Store command `rundown.Commands.DeleteDraftSession` (`internal/rundown/delete_session.go:42`), row `DeleteDraftSession` (`internal/authz/table.go:110`). |
| 49 | RundownService.DiscardDraftChanges | control | #260 | Planning page, Draft review: `action=discard-draft-changes`. Store command `rundown.Commands.DiscardDraftChanges` (`internal/rundown/history.go:24`), row `DiscardDraftChanges` (`internal/authz/table.go:111`). |
| 50 | RundownService.RevertDraftChange | control | #260 | Planning page, Draft change history: `action=revert-draft-change`. Store command `rundown.Commands.RevertDraftChange` (`internal/rundown/history.go:29`), row `RevertDraftChange` (`internal/authz/table.go:112`). |
| 58 | ScheduleBaselineService.Preview | control | #260 | Operations page, Public Schedule Baseline section: `action=preview-schedule-baseline`. Read `schedulebaseline.Queries.Preview` (`internal/schedulebaseline/schedulebaseline.go:95`). |
| 59 | ScheduleBaselineService.Capture | control | #260 | Operations page, same section: `action=capture-schedule-baseline`. Store command `schedulebaseline.Commands.Capture` (`internal/schedulebaseline/schedulebaseline.go:141`), row `CapturePublicScheduleBaseline` (`internal/authz/table.go:105`). |
| 67 | SessionControlService.PreviewPullForward | control | #260 | Operations page, Ended Session row: `action=preview-pull-forward`. Read `sessioncontrol.Service.PreviewPullForward` (`internal/sessioncontrol/sessioncontrol.go:591`). |
| 68 | SessionControlService.PullForward | control | #260 | Operations page, Pull Forward Preview section: `action=pull-forward`. Store command `sessioncontrol.Service.PullForward` (`internal/sessioncontrol/sessioncontrol.go:609`), row `PullForward` (`internal/authz/table.go:123`). |
| 69 | SessionControlService.CorrectLiveDetails | control | #260 | Operations page, Live Session row, own route `POST /backstage/events/{eventID}/operations/live-details`. Store command `sessioncontrol.Service.CorrectLiveDetails` (`internal/sessioncontrol/sessioncontrol.go:765`), row `CorrectLiveDetails` (`internal/authz/table.go:124`). |
| 70 | SessionControlService.GetSessionHistory | control | #260 | Sessions and Competitions page, a Run history panel opened with `?history={sessionID}`. Read `sessioncontrol.Service.History` (`internal/sessioncontrol/sessioncontrol.go:837`). |

## Rows that an HTML page covers

| # | RPC | Disposition | Owner | Interface |
| --- | --- | --- | --- | --- |
| 1 | ActivationService.Preflight | html | - | `POST /backstage/administration` `action=preflight`, `internal/server/administration.go:287`. |
| 2 | ActivationService.Activate | html | - | `POST /backstage/administration` `action=activate`, `internal/server/administration.go:314`. |
| 3 | ActivationService.GetActiveEvent | html | - | `GET /backstage/administration`, `internal/server/administration.go:373`; also `internal/server/operations.go:118`. |
| 5 | CompetitionService.ConfigureReadiness | html | - | `POST /backstage/events/{eventID}/competitions/{sessionID}/entries` `action=configure-readiness`, `internal/server/entries.go:252`. |
| 6 | CompetitionService.CreateEntry | html | - | Same route, `action=create-entry`, `internal/server/entries.go:194`. |
| 7 | CompetitionService.UpdateEntry | html | - | Same route, `action=update-entry`, `internal/server/entries.go:206`. |
| 8 | CompetitionService.ChangeEntryDisposition | html | - | Same route, `action=change-disposition`, `internal/server/entries.go:222`. |
| 9 | CompetitionService.ReviewEntry | html | - | Same route, `action=review-entry`, `internal/server/entries.go:238`. |
| 10 | CompetitionService.SetEntryAttachmentReadiness | html | - | Same route, `action=attachment-readiness`, `internal/server/entries.go:385`. |
| 11 | CompetitionService.PreflightStart | html | - | `GET` of the same route, `internal/server/entries.go:909`; `action=start-session` on the Operations page, `internal/server/operations.go:202`. |
| 12 | CompetitionService.ConfigureEntryOrder | html | - | Same route, `action=configure-order`, `internal/server/entries.go:268`. |
| 14 | CompetitionService.RecordTechnicalFailure | html | - | Same route, `action=record-technical-failure`, `internal/server/entries.go:567`. |
| 15 | CompetitionService.ResolveEntry | html | - | Same route, `action=resolve-entry`, `internal/server/entries.go:582`. |
| 16 | CompetitionService.PreflightEnd | html | - | `POST /backstage/events/{eventID}/operations` `action=preview-end-session`, `internal/server/operations.go:218`. |
| 17 | CompetitionService.SetEntryReleaseHold | html | - | Entries route, `action=entry-release-hold`, `internal/server/entries.go:599`. |
| 26 | ResultsService.GetCompetitionResultsDraft | html | - | `GET /backstage/events/{eventID}/results`, `internal/server/results_backstage.go:915`. |
| 27 | ResultsService.SaveCompetitionResultsDraft | html | - | `POST /backstage/events/{eventID}/results` `action=save-results-draft`, `internal/server/results_backstage.go:91`. |
| 28 | ResultsService.SaveCompetitionAwards | html | - | Same route, `action=save-competition-awards`, `internal/server/results_backstage.go:119`. |
| 29 | ResultsService.MarkCompetitionResultsReady | html | - | Same route, `action=mark-results-ready`, `internal/server/results_backstage.go:101`. |
| 30 | ResultsService.DesignatePrizegiving | html | - | Same route, `action=designate-prizegiving`, `internal/server/results_backstage.go:141`. |
| 31 | ResultsService.GetEventAwardsDraft | html | - | `GET /backstage/events/{eventID}/results`, `internal/server/results_backstage.go:915`. |
| 32 | ResultsService.SaveEventAwardsDraft | html | - | Same route, `action=save-event-awards`, `internal/server/results_backstage.go:229`. |
| 33 | ResultsService.MarkEventAwardsReady | html | - | Same route, `action=mark-event-awards-ready`, `internal/server/results_backstage.go:246`. |
| 34 | ResultsService.GetPrizegivingPlan | html | - | `GET /backstage/events/{eventID}/results`, `internal/server/results_backstage.go:915`. |
| 35 | ResultsService.SavePrizegivingPlan | html | - | Same route, `action=save-prizegiving-plan`, `internal/server/results_backstage.go:154`. |
| 36 | ResultsService.RunPrizegivingPreflight | html | - | Same route, `action=run-prizegiving-preflight`, `internal/server/results_backstage.go:160`. |
| 37 | ResultsService.PreviewPrizegiving | html | - | `GET /backstage/events/{eventID}/results?ceremony_id=N&preview=Preview` or `Rehearsal`, `internal/server/results_backstage.go:975-990`. |
| 38 | ResultsService.FirePrizegivingResultsCue | html | - | Same route, `action=fire-prizegiving-cue`, `internal/server/results_backstage.go:185`. |
| 39 | ResultsService.ReleaseStandaloneResults | html | - | Same route, `action=release-standalone-results`, `internal/server/results_backstage.go:198`. |
| 40 | ResultsService.PreflightStandaloneEventAwards | html | - | `GET /backstage/events/{eventID}/results?event_awards_preflight=true`, `internal/server/results_backstage.go:979`. |
| 41 | ResultsService.ReleaseStandaloneEventAwards | html | - | Same route, `action=release-standalone-event-awards`, `internal/server/results_backstage.go:270`. |
| 42 | ResultsService.GetResultsCorrection | html | - | `GET /backstage/events/{eventID}/results`, `internal/server/results_backstage.go:915`. |
| 43 | ResultsService.SaveResultsCorrection | html | - | Same route, `action=save-results-correction`, `internal/server/results_backstage.go:211`. |
| 44 | ResultsService.ReviewResultsCorrection | html | - | Same route, `action=review-results-correction`, `internal/server/results_backstage.go:217`. |
| 45 | ResultsService.PublishResultsCorrection | html | - | Same route, `action=publish-results-correction`, `internal/server/results_backstage.go:223`. |
| 46 | ResultsService.GetResultsCorrectionHistory | html | - | `GET /backstage/events/{eventID}/results`, `internal/server/results_backstage.go:512`. |
| 47 | RundownService.EditDraft | html | - | `POST /backstage/events/{eventID}/planning` `action=draft`, `internal/server/planning.go:945`. |
| 51 | RundownService.PublishPreview | html | - | Same route, `action=publish-preview`, `internal/server/planning.go:960`. |
| 52 | RundownService.Publish | html | - | Same route, `action=publish`, `internal/server/planning.go:970`. |
| 53 | RundownService.GetCrewRundown | html | - | `GET /backstage/events/{eventID}/planning`, `internal/server/planning.go:96`. |
| 54 | RundownService.PreviewCSVImport | html | - | Same route, `action=csv-preview`, `internal/server/planning.go:990`. |
| 55 | RundownService.ImportCSV | html | - | Same route, `action=csv-import`, `internal/server/planning.go:1011`. |
| 56 | RundownService.PreviewICalendarImport | html | - | Same route, `action=icalendar-preview`, `internal/server/planning.go:1031`. |
| 57 | RundownService.ImportICalendar | html | - | Same route, `action=icalendar-import`, `internal/server/planning.go:1052`. |
| 60 | SessionControlService.StartSession | html | - | `POST /backstage/events/{eventID}/operations` `action=start-session`, `internal/server/operations.go:202`. |
| 61 | SessionControlService.EndSession | html | - | Same route, `action=end-session`, `internal/server/operations.go:209`. |
| 62 | SessionControlService.CancelSession | html | - | Same route, `action=cancel-session`, `internal/server/operations.go:224`. |
| 63 | SessionControlService.PreviewReinstateSession | html | - | Same route, `action=preview-reinstate`, `internal/server/operations.go:238`. |
| 64 | SessionControlService.ReinstateSession | html | - | Same route, `action=reinstate-session`, `internal/server/operations.go:240`. |
| 65 | SessionControlService.PreviewAdjustTarget | html | - | Same route, `action=preview-adjust-target`, `internal/server/operations.go:234`. |
| 66 | SessionControlService.AdjustTarget | html | - | Same route, `action=adjust-target`, `internal/server/operations.go:236`. |
