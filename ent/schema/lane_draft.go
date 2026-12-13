package schema

import (
	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// LaneDraft stores the current editable state of one Lane.
type LaneDraft struct {
	ent.Schema
}

// Mixin applies the fail-closed authorization tripwire to LaneDraft.
func (LaneDraft) Mixin() []ent.Mixin {
	return []ent.Mixin{AuthorizationTripwire{}}
}

// Hooks enforce Event ownership across the editable Lane placement.
func (LaneDraft) Hooks() []ent.Hook {
	return []ent.Hook{validateLaneLocationOwnership}
}

// Fields defines Lane Draft persistence.
func (LaneDraft) Fields() []ent.Field {
	return []ent.Field{
		field.Int("lane_id").Unique().Immutable(),
		field.Int("location_id"),
		field.String("name").NotEmpty().MaxRuneLen(200),
		field.Bool("retired").Default(false),
	}
}

// Edges defines Lane Draft relationships.
func (LaneDraft) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("lane", Lane.Type).
			Ref("draft").
			Field("lane_id").
			Unique().
			Immutable().
			Required(),
		edge.From("location", Location.Type).
			Ref("lane_drafts").
			Field("location_id").
			Unique().
			Required(),
	}
}
