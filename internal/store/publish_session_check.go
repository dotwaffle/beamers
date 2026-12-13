package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/dotwaffle/beamers/ent"
	"github.com/dotwaffle/beamers/ent/lane"
	"github.com/dotwaffle/beamers/ent/session"
	"github.com/dotwaffle/beamers/ent/sessionpublishedversion"
)

// publishSessionBaseline is what a Publish check needs to know about one
// Session that has Effective changes.
type publishSessionBaseline struct {
	title     string
	published *sessionShape
}

// sessionShape is the part of a Session that the Session rules constrain.
type sessionShape struct {
	configuration sessionDraftConfiguration
	laneIDs       []int
}

func sessionDraftConfigurationOfCreation(input SessionDraftCreate) sessionDraftConfiguration {
	return sessionDraftConfiguration{
		sessionType:    input.Type,
		uploadDeadline: input.UploadDeadline, submissionDeadline: input.SubmissionDeadline,
		entryDefaultDisposition: input.EntryDefaultDisposition,
	}
}

func sessionDraftConfigurationOfPublished(version *ent.SessionPublishedVersion) sessionDraftConfiguration {
	return sessionDraftConfiguration{
		sessionType:    string(version.Type),
		uploadDeadline: version.UploadDeadline, submissionDeadline: version.SubmissionDeadline,
		entryDefaultDisposition: string(version.EntryDefaultDisposition),
	}
}

// sessionConfigurationFact reports whether the Session type constrains the
// fact.
func sessionConfigurationFact(factKey string) bool {
	switch factKey {
	case draftFactType, "upload_deadline", "submission_deadline", "entry_default_disposition":
		return true
	default:
		return false
	}
}

// applyConfigurationAfter sets the fact that the change records, if the
// Session type constrains it. Publish and its check both use it.
func applyConfigurationAfter(change *ent.DraftChange, configuration *sessionDraftConfiguration) (bool, error) {
	var destination any
	switch change.FactKey {
	case draftFactType:
		destination = &configuration.sessionType
	case "upload_deadline":
		destination = &configuration.uploadDeadline
	case "submission_deadline":
		destination = &configuration.submissionDeadline
	case "entry_default_disposition":
		destination = &configuration.entryDefaultDisposition
	default:
		return false, nil
	}
	return true, changeAfter(change, destination)
}

// apply sets the fact that the change records, as Publish does, and
// reports whether the fact is part of the shape.
func (shape *sessionShape) apply(change *ent.DraftChange) (bool, error) {
	if handled, err := applyConfigurationAfter(change, &shape.configuration); handled {
		return true, err
	}
	var locationIDs, trackIDs []int
	handled, err := applyMembershipAfter(change, &shape.laneIDs, &locationIDs, &trackIDs)
	return handled && strings.HasPrefix(change.FactKey, "lanes:"), err
}

// loadPublishSessionBaselines loads the Draft title and the Published
// shape of each Session with an Effective change, and the Draft name of
// each Lane that an Effective change adds or removes.
func loadPublishSessionBaselines(
	ctx context.Context,
	sessions *ent.SessionClient,
	lanes *ent.LaneClient,
	changes []*ent.DraftChange,
) (map[int]publishSessionBaseline, map[int]string, error) {
	var sessionIDs, laneIDs []int
	for _, change := range changes {
		if change.Status.String() != "Effective" || change.TargetType != draftTargetSession {
			continue
		}
		sessionIDs = append(sessionIDs, change.TargetID)
		if family, encodedID, found := strings.Cut(change.FactKey, ":"); found && family == "lanes" {
			if id, err := strconv.Atoi(encodedID); err == nil {
				laneIDs = append(laneIDs, id)
			}
		}
	}
	baselines := make(map[int]publishSessionBaseline)
	found, err := sessions.Query().Where(session.IDIn(uniqueInts(sessionIDs)...)).WithDraft().All(ctx)
	if err != nil {
		return nil, nil, opaqueError("load Sessions for Publish check", err)
	}
	for _, identity := range found {
		baseline := publishSessionBaseline{}
		if identity.Edges.Draft != nil {
			baseline.title = identity.Edges.Draft.Title
		}
		version, versionErr := identity.QueryPublishedVersions().
			Order(ent.Desc(sessionpublishedversion.FieldPublishedRevision)).First(ctx)
		switch {
		case ent.IsNotFound(versionErr):
		case versionErr != nil:
			return nil, nil, opaqueError("load Published Session for Publish check", versionErr)
		default:
			publishedLanes, lanesErr := version.QueryLanes().IDs(ctx)
			if lanesErr != nil {
				return nil, nil, opaqueError("load Published Session Lanes for Publish check", lanesErr)
			}
			baseline.published = &sessionShape{
				configuration: sessionDraftConfigurationOfPublished(version), laneIDs: publishedLanes,
			}
		}
		baselines[identity.ID] = baseline
	}
	names := make(map[int]string)
	named, err := lanes.Query().Where(lane.IDIn(uniqueInts(laneIDs)...)).WithDraft().All(ctx)
	if err != nil {
		return nil, nil, opaqueError("load Lanes for Publish check", err)
	}
	for _, identity := range named {
		if identity.Edges.Draft != nil {
			names[identity.ID] = identity.Edges.Draft.Name
		}
	}
	return baselines, names, nil
}

// SessionFailures builds each Session that a Publish of the changes would
// publish and checks it with the rules of a Draft edit. Each failure names
// the Session and the Effective changes that the selection leaves out.
func (state PublishState) SessionFailures(changeIDs []int) ([]string, error) {
	byID := make(map[int]PendingDraftChange, len(state.Changes))
	for _, change := range state.Changes {
		byID[change.ID] = change
	}
	selected := make(map[int]bool, len(changeIDs))
	creations := make(map[int]*ent.DraftChange)
	updates := make(map[int][]*ent.DraftChange)
	var sessionIDs []int
	for _, id := range changeIDs {
		change, exists := byID[id]
		if !exists || change.TargetType != draftTargetSession {
			continue
		}
		selected[id] = true
		evidence := &ent.DraftChange{FactKey: change.FactKey, PayloadJSON: change.PayloadJSON}
		if change.FactKey == draftFactEntity {
			creations[change.TargetID] = evidence
		} else {
			updates[change.TargetID] = append(updates[change.TargetID], evidence)
		}
		sessionIDs = append(sessionIDs, change.TargetID)
	}
	var failures []string
	for _, sessionID := range uniqueInts(sessionIDs) {
		shape, changed, err := state.publishedShape(sessionID, creations[sessionID], updates[sessionID])
		if err != nil {
			return nil, err
		}
		if !changed {
			continue
		}
		if failure := state.sessionFailure(sessionID, shape, selected); failure != "" {
			failures = append(failures, failure)
		}
	}
	return failures, nil
}

// publishedShape returns the shape that Publish would give the Session,
// and whether the selection creates it or changes its shape.
func (state PublishState) publishedShape(
	sessionID int, creation *ent.DraftChange, updates []*ent.DraftChange,
) (sessionShape, bool, error) {
	var shape sessionShape
	changed := creation != nil
	switch {
	case creation != nil:
		var input SessionDraftCreate
		if err := changeAfter(creation, &input); err != nil {
			return sessionShape{}, false, errors.New("decode Session creation evidence")
		}
		shape = sessionShape{configuration: sessionDraftConfigurationOfCreation(input), laneIDs: targetIDs(input.Lanes)}
	case state.sessions[sessionID].published != nil:
		published := state.sessions[sessionID].published
		shape = sessionShape{configuration: published.configuration, laneIDs: slices.Clone(published.laneIDs)}
	}
	for _, update := range updates {
		handled, err := shape.apply(update)
		if err != nil {
			return sessionShape{}, false, errors.New("decode Session fact change")
		}
		changed = changed || handled
	}
	if changed && creation == nil && state.sessions[sessionID].published == nil {
		return sessionShape{}, false, fmt.Errorf("no Published Session %d to check", sessionID)
	}
	return shape, changed, nil
}

// sessionFailure returns the failure of a shape that the Session rules
// refuse, or "" for a valid shape.
func (state PublishState) sessionFailure(sessionID int, shape sessionShape, selected map[int]bool) string {
	configurationErr := shape.configuration.validate()
	if configurationErr == nil && requireSessionDraftLane(len(shape.laneIDs)) == nil {
		return ""
	}
	var missing []string
	for _, change := range state.Changes {
		if change.Status != "Effective" || selected[change.ID] ||
			change.TargetType != draftTargetSession || change.TargetID != sessionID {
			continue
		}
		family, encodedID, membership := strings.Cut(change.FactKey, ":")
		switch {
		case configurationErr != nil && sessionConfigurationFact(change.FactKey):
			missing = append(missing, change.FactKey)
		case configurationErr == nil && membership && family == "lanes":
			label := "Lane " + encodedID
			if id, err := strconv.Atoi(encodedID); err == nil {
				if name, known := state.laneNames[id]; known {
					label = "Lane " + strconv.Quote(name)
				}
			}
			missing = append(missing, label)
		}
	}
	title := strconv.Quote(state.sessions[sessionID].title)
	if len(missing) == 0 {
		if configurationErr != nil {
			return "Session " + title + " would be published in a configuration that its type does not allow."
		}
		return "Session " + title + " would be published without a Lane."
	}
	slices.Sort(missing)
	return "Session " + title + " also needs these changes in this Publish: " + strings.Join(missing, ", ") + "."
}
