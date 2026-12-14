package displays

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"

	"github.com/dotwaffle/beamers/internal/displayviews"
	"github.com/dotwaffle/beamers/internal/events"
	"github.com/dotwaffle/beamers/internal/publictime"
	"github.com/dotwaffle/beamers/internal/stagetimer"
	"github.com/dotwaffle/beamers/internal/themevalue"
)

func displayPageClass(snapshot Snapshot) string {
	theme := snapshot.Composition.Theme
	return strings.Join([]string{
		"display-view",
		"display-layout-" + snapshot.Composition.Layout.Key,
		"display-font-" + theme.Font,
		"display-background-" + theme.Background,
		"display-transition-" + theme.Transition,
	}, " ")
}

func displayBranding(snapshot Snapshot) string {
	prefix := ""
	if snapshot.Composition.Theme.BrandAsset == themevalue.BrandAssetSignal {
		prefix = "◆ "
	}
	if snapshot.Composition.Theme.Branding != "" {
		return prefix + snapshot.Composition.Theme.Branding
	}
	if snapshot.EventName != "" {
		return prefix + snapshot.EventName
	}
	return prefix + "Beamers"
}

func displayPageTitle(snapshot Snapshot) string {
	switch {
	case snapshot.Standby:
		return snapshot.Display.Name + " · Standby"
	case snapshot.ViewKey == "location-signage":
		return snapshot.LocationName + " · Location Signage"
	case snapshot.ViewKey == "event-overview":
		return snapshot.Display.Name + " · Event Overview"
	default:
		return snapshot.Display.Name + " · " + snapshot.EventName
	}
}

func displayPersistent(persistent bool) string {
	return strconv.FormatBool(persistent)
}

func stageMessageLabel(emphasis string) string {
	switch emphasis {
	case "Attention":
		return "Attention:"
	case "Urgent":
		return "Urgent:"
	default:
		return "Stage message:"
	}
}

// bindTimeLayout is the time format of every bind attribute. Some engines
// refuse more than three fraction digits in Date.parse.
const bindTimeLayout = "2006-01-02T15:04:05.000Z"

// bindTime formats an instant for a bind attribute. It converts to UTC
// first, because the layout writes a literal Z.
func bindTime(instant time.Time) string {
	return instant.UTC().Format(bindTimeLayout)
}

// frameMainAttributes carries evidence about the frame on main. The client
// does not bind these attributes. The browser certification test reads them.
func frameMainAttributes(snapshot Snapshot) templ.Attributes {
	attributes := templ.Attributes{
		"data-layout":                  snapshot.Composition.Layout.Key,
		"data-display-id":              strconv.Itoa(snapshot.Display.ID),
		"data-program-output-kind":     "",
		"data-program-output-entry-id": "",
		"data-program-output-revision": "",
	}
	if snapshot.ProgramOutput != nil {
		attributes["data-program-output-kind"] = snapshot.ProgramOutput.Kind
		if snapshot.ProgramOutput.EntryID > 0 {
			attributes["data-program-output-entry-id"] = strconv.Itoa(snapshot.ProgramOutput.EntryID)
		}
	}
	if snapshot.ProgramOutputRevision > 0 {
		attributes["data-program-output-revision"] = strconv.Itoa(snapshot.ProgramOutputRevision)
	}
	return attributes
}

// displayRegionAttributes adds the Region attributes of a Widget.
//
// A rotation Region names its interval. A Stage Timer Region with one Live
// Session carries the attributes of displayStageTimerAttributes.
func displayRegionAttributes(snapshot Snapshot, widget string, bindAt time.Time) templ.Attributes {
	switch widget {
	case displayviews.WidgetRotation:
		return templ.Attributes{
			"data-rotation-seconds": strconv.Itoa(snapshot.Composition.Layout.RotationSeconds),
		}
	case displayviews.WidgetStageTimer:
		timers := displayStageTimers(snapshot, bindAt)
		if len(timers) == 0 {
			return nil
		}
		return displayStageTimerAttributes(timers[0], bindAt)
	default:
		return nil
	}
}

// displayStageTimerAttributes are the attributes of the element that holds
// one Stage Timer. They name the Session and its Live State Revision as
// evidence for the capacity generator. When the frame is bound, they also
// carry the emphasis and the overtime state at the bind instant. The client
// sets these on the same element, so the emphasis rules frame the same
// element on first paint and after a frame.
func displayStageTimerAttributes(timer stageTimerPresentation, bindAt time.Time) templ.Attributes {
	attributes := templ.Attributes{
		"data-session-id":          strconv.Itoa(timer.SessionID),
		"data-live-state-revision": strconv.Itoa(timer.LiveStateRevision),
	}
	if !bindAt.IsZero() {
		attributes["data-timer-emphasis"] = timer.Emphasis
		attributes["data-timer-overtime"] = displayPersistent(timer.Overtime)
	}
	return attributes
}

// displayStageTimerGroup reports whether a Region shows more than one Stage
// Timer. Such a Region holds one section for each Live Session, and the
// client binds each section as it binds a Stage Timer Region. The Region
// itself is then not a section, so the client does not bind it.
func displayStageTimerGroup(snapshot Snapshot, widget string) bool {
	return widget == displayviews.WidgetStageTimer && len(snapshot.StageTimers) > 1
}

// displayStageTimerGroupStyle gives the stylesheet the number of Stage
// Timers, which sizes each clock.
func displayStageTimerGroupStyle(snapshot Snapshot) templ.SafeCSS {
	return templ.SafeCSS("--display-timer-count:" + strconv.Itoa(len(snapshot.StageTimers)))
}

// projectTimeline positions Sessions on their Event-day axes. Geometry is
// projected once so the entry document and browser renderer cannot disagree.
func projectTimeline(sessions []Session, now time.Time, zone *time.Location, boundary string) error {
	if zone == nil {
		zone = time.UTC
	}
	type dayProjection struct {
		laneEnds []time.Time
		indices  []int
		start    time.Time
		end      time.Time
	}
	days := make(map[string]*dayProjection)
	for index := range sessions {
		session := &sessions[index]
		if session.ForecastStart.IsZero() || session.ForecastEnd.IsZero() {
			return errors.New("timeline Session span is required")
		}
		localStart := session.ForecastStart.In(zone)
		dayDate := localStart
		dayStart, err := events.ResolveDayBoundary(dayDate, zone, boundary)
		if err != nil {
			return err
		}
		if localStart.Before(dayStart) {
			dayDate = dayDate.AddDate(0, 0, -1)
			dayStart, err = events.ResolveDayBoundary(dayDate, zone, boundary)
			if err != nil {
				return err
			}
		}
		dayEnd, err := events.ResolveDayBoundary(dayDate.AddDate(0, 0, 1), zone, boundary)
		if err != nil {
			return err
		}
		spanStart := maxTime(session.ForecastStart, dayStart)
		spanEnd := minTime(session.ForecastEnd, dayEnd)
		if !spanEnd.After(spanStart) {
			spanEnd = spanStart.Add(time.Minute)
		}
		dayDuration := dayEnd.Sub(dayStart)
		session.Timeline.Day = dayStart.Format(time.DateOnly)
		session.Timeline.DayStart = dayStart
		session.Timeline.DayEnd = dayEnd
		session.Timeline.Offset = timelineBasisPoints(spanStart.Sub(dayStart), dayDuration, 0)
		session.Timeline.Width = timelineBasisPoints(spanEnd.Sub(spanStart), dayDuration, 1)
		if session.Timeline.Offset+session.Timeline.Width > 10000 {
			session.Timeline.Width = 10000 - session.Timeline.Offset
		}
		day := days[session.Timeline.Day]
		if day == nil {
			day = &dayProjection{start: dayStart, end: dayEnd}
			days[session.Timeline.Day] = day
		}
		session.Timeline.Lane = len(day.laneEnds)
		for lane, laneEnd := range day.laneEnds {
			if !spanStart.Before(laneEnd) {
				session.Timeline.Lane = lane
				day.laneEnds[lane] = spanEnd
				break
			}
		}
		if session.Timeline.Lane == len(day.laneEnds) {
			day.laneEnds = append(day.laneEnds, spanEnd)
		}
		day.indices = append(day.indices, index)
	}
	for _, day := range days {
		var nowOffset *int
		if !now.Before(day.start) && now.Before(day.end) {
			offset := timelineBasisPoints(now.Sub(day.start), day.end.Sub(day.start), 0)
			nowOffset = &offset
		}
		gridlines := timelineGridlines(day.start, day.end, zone)
		for _, index := range day.indices {
			sessions[index].Timeline.LaneCount = len(day.laneEnds)
			sessions[index].Timeline.NowOffset = nowOffset
			sessions[index].Timeline.Gridlines = gridlines
		}
	}
	return nil
}

// timelineGridlines lists the whole local hours strictly between dayStart
// and dayEnd, excluding dayStart itself: a mark exactly at the Event day
// boundary would sit on the Timeline's own edge and add nothing.
func timelineGridlines(dayStart, dayEnd time.Time, zone *time.Location) []TimelineGridline {
	local := dayStart.In(zone)
	cursor := time.Date(
		local.Year(), local.Month(), local.Day(), local.Hour(), 0, 0, 0, zone,
	).Add(time.Hour)
	var gridlines []TimelineGridline
	// An Event day is roughly 24 hours (DST adjusts it by one), so 30 is a
	// generous bound that only guards against an unexpected boundary.
	for i := 0; i < 30 && cursor.Before(dayEnd); i++ {
		gridlines = append(gridlines, TimelineGridline{
			Offset: timelineBasisPoints(cursor.Sub(dayStart), dayEnd.Sub(dayStart), 0),
			Label:  cursor.Format("15:04"),
		})
		cursor = cursor.Add(time.Hour)
	}
	return gridlines
}

func timelineBasisPoints(duration, dayDuration time.Duration, minimum int) int {
	if dayDuration <= 0 {
		return minimum
	}
	result := int(math.Round(float64(duration) / float64(dayDuration) * 10000))
	return max(minimum, min(result, 10000))
}

func minTime(first, second time.Time) time.Time {
	if first.Before(second) {
		return first
	}
	return second
}

func maxTime(first, second time.Time) time.Time {
	if first.After(second) {
		return first
	}
	return second
}

// displayTimelineStyle carries only bounded projected integers, never Event
// content, into CSS custom properties.
func displayTimelineStyle(session Session) templ.SafeCSS {
	return templ.SafeCSS(strings.Join([]string{
		"--display-offset:" + strconv.Itoa(session.Timeline.Offset),
		"--display-width:" + strconv.Itoa(session.Timeline.Width),
		"--display-lane:" + strconv.Itoa(session.Timeline.Lane),
		"--display-lanes:" + strconv.Itoa(max(1, session.Timeline.LaneCount)),
	}, ";"))
}

type displayTimelineDay struct {
	Label     string
	LaneCount int
	NowOffset *int
	DayStart  time.Time
	DayEnd    time.Time
	Gridlines []TimelineGridline
	Sessions  []Session
}

func displayTimelineDays(sessions []Session) []displayTimelineDay {
	var days []displayTimelineDay
	for _, session := range sessions {
		if len(days) == 0 || days[len(days)-1].Label != session.Timeline.Day {
			days = append(days, displayTimelineDay{
				Label:     session.Timeline.Day,
				NowOffset: session.Timeline.NowOffset,
				DayStart:  session.Timeline.DayStart,
				DayEnd:    session.Timeline.DayEnd,
				Gridlines: session.Timeline.Gridlines,
			})
		}
		days[len(days)-1].LaneCount = max(
			days[len(days)-1].LaneCount,
			session.Timeline.LaneCount,
		)
		days[len(days)-1].Sessions = append(days[len(days)-1].Sessions, session)
	}
	return days
}

func displayTimelineDayStyle(day displayTimelineDay) templ.SafeCSS {
	return templ.SafeCSS("--display-lanes:" + strconv.Itoa(max(1, day.LaneCount)))
}

func displayTimelineLaneLabels(day displayTimelineDay) []int {
	lanes := make([]int, max(1, day.LaneCount))
	for lane := range lanes {
		lanes[lane] = lane
	}
	return lanes
}

func displayTimelineLaneLabel(lane int) string {
	return "Lane " + strconv.Itoa(lane+1)
}

func displayTimelineLaneStyle(lane int) templ.SafeCSS {
	return templ.SafeCSS("--display-lane:" + strconv.Itoa(lane))
}

func displayTimelineGridlineStyle(gridline TimelineGridline) templ.SafeCSS {
	return templ.SafeCSS("--display-offset:" + strconv.Itoa(gridline.Offset))
}

// displayTimelineNowAttributes positions the now-line at the bind instant.
// An unbound frame leaves the position to the client, which computes it from
// data-day-start and data-day-end.
func displayTimelineNowAttributes(day displayTimelineDay, bindAt time.Time) templ.Attributes {
	if bindAt.IsZero() {
		return nil
	}
	offset := timelineBasisPoints(bindAt.Sub(day.DayStart), day.DayEnd.Sub(day.DayStart), 0)
	return templ.Attributes{
		"style": templ.SafeCSS("--display-offset:" + strconv.Itoa(offset)),
	}
}

func displayTimeZone(snapshot Snapshot) string {
	if snapshot.EventTimezone == "" {
		return "UTC"
	}
	return snapshot.EventTimezone
}

func displayClockAttributes(bindAt time.Time) templ.Attributes {
	if bindAt.IsZero() {
		return nil
	}
	return templ.Attributes{"datetime": bindTime(bindAt)}
}

// displayClockText is the wall clock at the bind instant in the Event
// timezone. An unbound frame has no clock text.
func displayClockText(snapshot Snapshot, bindAt time.Time) string {
	if bindAt.IsZero() {
		return ""
	}
	zone := time.UTC
	if snapshot.EventTimezone != "" {
		if found, err := time.LoadLocation(snapshot.EventTimezone); err == nil {
			zone = found
		}
	}
	return bindAt.In(zone).Format("15:04")
}

// displayProgressMeasurable reports whether a span can carry an elapsed bar. An
// unmeasurable span renders no bar at all rather than an empty one, which would
// claim the Session had not started.
func displayProgressMeasurable(start, end time.Time) bool {
	return !start.IsZero() && !end.IsZero() && end.After(start)
}

// displayProgressFraction is how far now sits between two instants, clamped.
func displayProgressFraction(start, end, now time.Time) float64 {
	if !displayProgressMeasurable(start, end) {
		return 0
	}
	elapsed := now.Sub(start).Seconds() / end.Sub(start).Seconds()
	return math.Min(1, math.Max(0, elapsed))
}

// displayProgressAttributes fills the elapsed fraction at the bind instant.
// An unbound frame leaves it to the client.
func displayProgressAttributes(start, end, bindAt time.Time) templ.Attributes {
	if bindAt.IsZero() {
		return nil
	}
	fraction := displayProgressFraction(start, end, bindAt)
	return templ.Attributes{
		"style": templ.SafeCSS(
			"--display-progress:" + strconv.FormatFloat(fraction, 'f', 4, 64),
		),
		"aria-valuenow": strconv.Itoa(int(math.Round(fraction * 100))),
	}
}

// displaySessionKicker labels a Now / Next card the same way client.js did:
// NOW only claims a Session that is actually Live, otherwise the card names
// when the Session is expected instead of implying it is already running.
func displaySessionKicker(session Session) string {
	if session.Lifecycle == "Live" {
		return "NOW"
	}
	return "UP NEXT · " + session.DisplayPresentedStart
}

// displaySessionID carries a Session's identity into the entry document so
// the client renderer can match it against the outgoing DOM on reconnect,
// preserving rotation position across a repaint.
func displaySessionID(session Session) string {
	return SessionRotationKey(session)
}

// displayRotationKeyAttributes gives each rotation page its stable identity,
// so a client keeps the visible page and its remaining time across frames.
func displayRotationKeyAttributes(session Session, rotationPage bool) templ.Attributes {
	if !rotationPage {
		return nil
	}
	return templ.Attributes{"data-rotation-key": SessionRotationKey(session)}
}

// SessionRotationKey is a Session's identity for the client's
// rotation-carry-over, distinct across every Session a rotation-widget View
// presents even when Unavailable. A suppressed Session's real ID is
// redacted along with its title and speaker, so this falls back to its
// ForecastStart, which the suppressed span already sends unredacted to size
// itself: keying on it reveals nothing new. Two suppressed Sessions with
// the exact same ForecastStart on the same View, an edge case the shared
// Location must itself prevent by not double-booking, are the only
// remaining collision.
func SessionRotationKey(session Session) string {
	if session.Unavailable {
		return "unavailable-" + strconv.FormatInt(session.ForecastStart.Unix(), 10)
	}
	return strconv.Itoa(session.ID)
}

// displayLifecycleBadge reports whether a Session earns a lifecycle badge.
// Scheduled and Ended are the unmarked default state and would only add noise.
func displayLifecycleBadge(session Session) bool {
	return session.Lifecycle == "Live" || session.Lifecycle == "Canceled"
}

// nowNextCard is one card of a Now / Next Region. Lane is set only when
// more than one Session in the Location is Live, to tell the cards apart.
type nowNextCard struct {
	Session Session
	Slot    string
	Lane    string
}

// displayNowNextCards picks the cards of a Now / Next Region. The slot ranks
// the cards. It drives presentation only: read from across a room, two
// equally weighted Sessions leave the viewer working out which one is
// actually running.
//
// Usually the Region shows the first two Sessions, as Now and Next. Lanes in
// one Location share it, so during an overrun more than one Session there
// can be Live. A View that follows its Location then shows each Live Session
// as Now, in the order of liveOrder and with its Lane name, and then the
// next Session that is not Live. A suppressed Session counts as Live by
// its private state, and shows only its notice. Timeline is an Event-wide
// View, so its Region keeps the first two Sessions.
func displayNowNextCards(snapshot Snapshot) []nowNextCard {
	candidates := displayNowNext(snapshot.Sessions, snapshot.At)
	var live []Session
	if snapshot.ViewKey == displayviews.LocationSignage || snapshot.ViewKey == displayviews.CrewOverview {
		for _, session := range candidates {
			if session.live {
				live = append(live, session)
			}
		}
	}
	if len(live) < 2 {
		cards := make([]nowNextCard, 0, 2)
		for index, session := range candidates[:min(2, len(candidates))] {
			slot := "next"
			if index == 0 {
				slot = "now"
			}
			cards = append(cards, nowNextCard{Session: session, Slot: slot})
		}
		return cards
	}
	slices.SortFunc(live, func(first, second Session) int {
		return liveOrder(first.liveStart, first.liveID, second.liveStart, second.liveID)
	})
	cards := make([]nowNextCard, 0, len(live)+1)
	for _, session := range live {
		cards = append(cards, nowNextCard{
			Session: session, Slot: "now", Lane: strings.Join(session.LaneNames, ", "),
		})
	}
	for _, session := range candidates {
		if !session.live {
			cards = append(cards, nowNextCard{Session: session, Slot: "next"})
			break
		}
	}
	return cards
}

func displayNowNext(sessions []Session, now time.Time) []Session {
	result := make([]Session, 0, len(sessions))
	for _, session := range sessions {
		if session.Lifecycle == "Canceled" || session.Lifecycle == "Ended" {
			continue
		}
		if !session.live &&
			!session.ForecastEnd.IsZero() &&
			!session.ForecastEnd.After(now) {
			continue
		}
		result = append(result, session)
	}
	return result
}

type stageTimerPresentation struct {
	SessionID                 int
	LiveStateRevision         int
	Title                     string
	LaneName                  string
	Mode                      stagetimer.Mode
	Direction                 string
	Text                      string
	Emphasis                  string
	EmphasisLabel             string
	Anchor                    time.Time
	Thresholds                []thresholdPresentation
	ForecastEnd               time.Time
	DisplayForecastEnd        string
	AdjustmentNotice          string
	AdjustmentNoticeExpiresAt time.Time
	AdjustmentNoticeHidden    bool
	Overtime                  bool
	// SpanStart and SpanEnd carry the span projectStageTimerSpan bounded, so
	// the elapsed bar can report progress.
	SpanStart time.Time
	SpanEnd   time.Time
}

// thresholdPresentation is one countdown threshold as an absolute instant.
type thresholdPresentation struct {
	At       time.Time
	Emphasis string
}

// displayStageTimers presents each Stage Timer, in the order of the
// Snapshot.
func displayStageTimers(snapshot Snapshot, bindAt time.Time) []stageTimerPresentation {
	result := make([]stageTimerPresentation, 0, len(snapshot.StageTimers))
	for _, timer := range snapshot.StageTimers {
		result = append(result, displayStageTimer(snapshot, timer, bindAt))
	}
	return result
}

// displayStageTimer presents one Stage Timer. The values that change with
// time (text, direction, emphasis, overtime and the expiry of the
// adjustment notice) are filled only when the frame is bound.
func displayStageTimer(snapshot Snapshot, timer StageTimer, bindAt time.Time) stageTimerPresentation {
	title := timer.Title
	if title == "" {
		title = "Live Session"
	}
	result := stageTimerPresentation{
		SessionID: timer.SessionID, LiveStateRevision: timer.LiveStateRevision,
		SpanStart: timer.SpanStart, SpanEnd: timer.SpanEnd,
		Title: title, LaneName: timer.LaneName, Mode: timer.Mode, Anchor: timer.Anchor,
		AdjustmentNotice:          timerAdjustmentNotice(timer.AdjustmentSeconds),
		AdjustmentNoticeExpiresAt: timer.AdjustmentNoticeExpiresAt,
	}
	if timer.Mode == stagetimer.Countdown {
		for _, threshold := range timer.Thresholds {
			result.Thresholds = append(result.Thresholds, thresholdPresentation{
				At:       timer.Anchor.Add(-threshold.Remaining),
				Emphasis: string(threshold.Emphasis),
			})
		}
	}
	if timer.Mode == stagetimer.Elapsed && !timer.ForecastEnd.IsZero() {
		result.ForecastEnd = timer.ForecastEnd
		zone := time.UTC
		if snapshot.EventTimezone != "" {
			if found, err := time.LoadLocation(snapshot.EventTimezone); err == nil {
				zone = found
			}
		}
		result.DisplayForecastEnd = timer.ForecastEnd.In(zone).Format(publictime.TimeLayout)
	}
	if bindAt.IsZero() {
		return result
	}
	frame := stagetimer.FrameAt(stagetimer.Timer{
		SessionID:  timer.SessionID,
		Mode:       timer.Mode,
		Anchor:     timer.Anchor,
		Thresholds: timer.Thresholds,
	}, bindAt)
	result.Direction = "Remaining"
	if timer.Mode == stagetimer.Elapsed {
		result.Direction = "Elapsed"
	} else if frame.Overtime {
		result.Direction = "Overtime"
	}
	result.Emphasis = string(frame.Emphasis)
	if result.Emphasis != string(stagetimer.Normal) {
		result.EmphasisLabel = strings.ToUpper(result.Emphasis[:1]) + result.Emphasis[1:]
	}
	result.Text = frame.Text
	result.Overtime = frame.Overtime
	result.AdjustmentNoticeHidden = !bindAt.Before(timer.AdjustmentNoticeExpiresAt)
	return result
}

// displayProgramOutputTitle names the Program Output, as the client did.
func displayProgramOutputTitle(item ProgramItem) string {
	if item.Title == "" {
		return "Program Output"
	}
	return item.Title
}

// displayProgramOutputKind is the readable Program Output kind, as the
// client showed it: lower case with a capital first letter.
func displayProgramOutputKind(item ProgramItem) string {
	kind := strings.ToLower(item.Kind)
	if kind == "" {
		return "Standby"
	}
	return strings.ToUpper(kind[:1]) + kind[1:]
}

func timerAdjustmentNotice(seconds int) string {
	if seconds == 0 {
		return ""
	}
	sign := "+"
	if seconds < 0 {
		sign = "-"
		seconds = -seconds
	}
	return fmt.Sprintf("Time adjusted: %s%d:%02d", sign, seconds/60, seconds%60)
}

func displayThemeStyle(snapshot Snapshot) templ.SafeCSS {
	theme := snapshot.Composition.Theme
	alpha := int(math.Round(float64(theme.ScrimOpacity) * 255 / 100))
	// Every interpolated value passed displayviews validation before the
	// Snapshot was created. Keeping the complete declaration here prevents
	// Event content from becoming CSS syntax.
	return templ.SafeCSS(fmt.Sprintf(
		"--display-foreground:%s;--display-background:%s;--display-surface:%s;"+
			"--display-signal:%s;--display-live:%s;--display-danger:%s;"+
			"--display-scrim:%s;--display-scrim-opacity:%s;"+
			"--display-scrim-layer:%s%02x",
		theme.ForegroundColor,
		theme.BackgroundColor,
		theme.SurfaceColor,
		theme.SignalColor,
		theme.LiveColor,
		theme.DangerColor,
		theme.ScrimColor,
		strconv.FormatFloat(float64(theme.ScrimOpacity)/100, 'f', -1, 64),
		theme.ScrimColor,
		alpha,
	))
}

func eventDisplayTheme(config themevalue.Config, branding string) displayviews.Theme {
	background := displayviews.BackgroundSolid
	if config.Background == themevalue.BackgroundNebula {
		background = displayviews.BackgroundNebula
	}
	font := displayviews.FontSans
	if config.Typeface == themevalue.TypefaceDemoscene {
		font = displayviews.FontDemoscene
	}
	transition := config.Transition
	if config.Motion == themevalue.MotionStill {
		transition = displayviews.TransitionNone
	}
	return displayviews.Theme{
		Branding: branding, BrandAsset: config.BrandAsset,
		ForegroundColor: config.TextColor, BackgroundColor: config.BackgroundColor,
		SurfaceColor: config.SurfaceColor, Background: background,
		SignalColor: config.AccentColor,
		LiveColor:   config.LiveColor, DangerColor: config.DangerColor,
		ScrimColor: "#000000", ScrimOpacity: 85,
		Font: font, Transition: transition,
	}
}

func displayThemeVariant(viewKey string, standby bool) string {
	if standby {
		return themevalue.VariantStandby
	}
	switch viewKey {
	case displayviews.CompetitionOutput,
		displayviews.EventOverview,
		displayviews.LocationSignage,
		displayviews.Timeline,
		displayviews.CrewOverview:
		return viewKey
	default:
		return ""
	}
}
