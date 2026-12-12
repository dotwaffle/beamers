package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
)

// HostSetupToken is a single-use secret that a host recovery issues for one
// Account. Its redemption replaces the credentials of that Account.
type HostSetupToken struct {
	ent.Schema
}

// Mixin applies the fail-closed authorization tripwire to HostSetupToken.
func (HostSetupToken) Mixin() []ent.Mixin {
	return []ent.Mixin{AuthorizationTripwire{}}
}

// Fields defines Host Setup Token persistence. Only the digest is stored.
func (HostSetupToken) Fields() []ent.Field {
	return []ent.Field{
		field.Int("account_id").Immutable(),
		field.String("token_hash").MinLen(64).MaxLen(64).Unique().Immutable().Sensitive(),
		field.Time("created_at").Default(time.Now).Immutable(),
		field.Time("expires_at").Immutable(),
		field.Time("used_at").Optional().Nillable(),
	}
}

// Edges defines Host Setup Token relationships.
func (HostSetupToken) Edges() []ent.Edge {
	return []ent.Edge{
		edge.From("account", Account.Type).
			Ref("host_setup_tokens").
			Field("account_id").
			Unique().
			Immutable().
			Required(),
	}
}
