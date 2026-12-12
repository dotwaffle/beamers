package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// LanePublishedVersion stores immutable Lane state from one Publish.
type LanePublishedVersion struct {
	ent.Schema
}

// Mixin applies the fail-closed authorization tripwire and the append-only
// invariant to LanePublishedVersion.
func (LanePublishedVersion) Mixin() []ent.Mixin {
	return []ent.Mixin{AuthorizationTripwire{}, AppendOnly{}}
}

// Hooks enforce Event ownership across the immutable Lane placement.
func (LanePublishedVersion) Hooks() []ent.Hook {
	return []ent.Hook{validateLaneLocationOwnership}
}

// Fields defines Published Lane version persistence.
func (LanePublishedVersion) Fields() []ent.Field {
	return []ent.Field{
		field.Int("lane_id").Immutable(),
		field.Int("location_id").Immutable(),
		field.Int("published_revision").NonNegative().Immutable(),
		field.String("name").NotEmpty().MaxRuneLen(200).Immutable(),
		field.Bool("retired").Default(false).Immutable(),
		field.Time("created_at").Default(time.Now).Immutable(),
	}
}

// Edges defines Published Lane version relationships.
func (LanePublishedVersion) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("lane", Lane.Type).
			Ref("published_versions").
			Field("lane_id").
			Unique().
			Immutable().
			Required(),
		edge.From("location", Location.Type).
			Ref("lane_published_versions").
			Field("location_id").
			Unique().
			Immutable().
			Required(),
	}
}

// Indexes prevents two Published versions for one Lane at one revision.
func (LanePublishedVersion) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("lane_id", "published_revision").Unique(),
	}
}
