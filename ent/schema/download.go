package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/dialect"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// Download holds the schema definition for the Download entity.
type Download struct {
	ent.Schema
}

// Fields of the Download.
func (Download) Fields() []ent.Field {
	return []ent.Field{
		field.Int("id").
			Positive().
			Immutable().
			Comment("The ID of the download record").
			StorageKey("id"),
		field.Strings("url").
			Comment("List of download URLs"),
		field.String("watchUrl").
			NotEmpty().
			Comment("The source watch URL"),
		field.String("detailUrl").
			NotEmpty().
			Comment("The Detail URL of the content"),
		field.JSON("headers", map[string]string{}).
			Optional().
			Default(map[string]string{}).
			Comment("Download URL headers"),
		field.String("package").
			NotEmpty().
			Comment("The extension package identifier"),
		field.Ints("progress").
			Optional().
			Comment("List of segment progress"),
		field.String("key").
			Unique().
			NotEmpty().
			Comment("Unique identifier (info hash for torrent, initial URL for others)"),
		field.String("title").
			NotEmpty().
			Comment("Title of the content"),
		// Transport/media type of the download. Stored as an enum string
		// (unspecified / hls / mp4 / torrent / magnet); \"unspecified\" is the
		// default and lets the backend infer the type from the URL.
		field.Enum("media_type").
			Values("unspecified", "hls", "mp4", "torrent", "magnet", "manga", "novel").
			Optional().
			Default("unspecified").
			Comment("Media type for the downloading source"),
		// Content category used for storage grouping. Stored as an enum string
		// (unspecified / video / manga / novel); "unspecified" is the default.
		field.Enum("category").
			Values("unspecified", "video", "manga", "novel").
			Optional().
			Default("unspecified").
			Comment("Content category (video, manga, novel) used for storage grouping"),
		field.String("status").
			NotEmpty().
			Comment("Current status of the download"),
		field.String("save_path").
			Optional().
			Comment("Final save path of the content"),
		field.Time("date").
			Default(time.Now).SchemaType(map[string]string{
			dialect.SQLite:   "DATETIME",
			dialect.Postgres: "timestamp",
		}).
			Comment("Date when the download entry was created/updated"),
		field.Int("priority").
			Default(0).
			Comment("Queue priority for the concurrency-limited scheduler. Higher runs first"),
	}
}

// Edges of the Download.
func (Download) Edges() []ent.Edge {
	return nil
}

// Indexes of the Download.
func (Download) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("package", "watchUrl", "detailUrl").
			Unique(),
	}
}
