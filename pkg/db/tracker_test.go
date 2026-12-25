package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/miru-project/miru-core/ent"
	"github.com/miru-project/miru-core/ent/enttest"
	"github.com/miru-project/miru-core/ent/tracker"
	"github.com/miru-project/miru-core/ext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func trackerClient(t *testing.T) *ent.Client {
	client := enttest.Open(t, "sqlite3", "file:"+filepath.ToSlash(filepath.Join(t.TempDir(), "t.db"))+"?_pragma=foreign_keys(1)")
	ext.SetEntClientForTest(client)
	t.Cleanup(func() {
		ext.SetEntClientForTest(nil)
		client.Close()
	})
	return client
}

func trackersOf(t *testing.T, url string) map[tracker.Provider]*ent.Tracker {
	d, err := GetDetailByPackageAndUrl("p", url)
	require.NoError(t, err)
	out := map[tracker.Provider]*ent.Tracker{}
	for _, tr := range d.Edges.Trackers {
		assert.NotContains(t, out, tr.Provider, "one per provider")
		out[tr.Provider] = tr
	}
	return out
}

func TestTrackerKindsSideBySide(t *testing.T) {
	client := trackerClient(t)
	ctx := context.Background()
	for _, url := range []string{"a", "b"} {
		client.Detail.Create().SetPackage("p").SetDetailUrl(url).SaveX(ctx)
	}
	score := 8.5
	put := func(url string, tr *ent.Tracker) {
		_, err := UpsertTracker(url, "p", tr)
		require.NoError(t, err)
	}
	ani := &ent.Tracker{TrackerID: "21", Provider: tracker.ProviderAnilist, Status: "CURRENT", Progress: 3, ScoreExact: &score}
	tmdb := &ent.Tracker{TrackerID: "tv/21", Provider: tracker.ProviderTmdb, Lists: []string{"watchlist"}, ScoreExact: &score}
	put("a", ani)
	put("a", ani)
	put("a", tmdb)
	put("b", tmdb)

	got := trackersOf(t, "a")
	require.Len(t, got, 2)
	assert.Equal(t, 8.5, *got[tracker.ProviderAnilist].ScoreExact)
	assert.Equal(t, []string{"watchlist"}, got[tracker.ProviderTmdb].Lists)

	// Taken back there: gone here too
	put("a", &ent.Tracker{TrackerID: "tv/21", Provider: tracker.ProviderTmdb, Lists: []string{}})
	got = trackersOf(t, "a")
	assert.Nil(t, got[tracker.ProviderTmdb].ScoreExact)
	assert.Empty(t, got[tracker.ProviderTmdb].Lists)

	// Another title there replaces the link of this detail alone
	put("a", &ent.Tracker{TrackerID: "movie/21", Provider: tracker.ProviderTmdb})
	assert.Equal(t, "movie/21", trackersOf(t, "a")[tracker.ProviderTmdb].TrackerID)
	assert.Equal(t, "tv/21", trackersOf(t, "b")[tracker.ProviderTmdb].TrackerID)

	require.NoError(t, DeleteTracker("b", "p", "tmdb"))
	assert.Empty(t, trackersOf(t, "b"))
	assert.Equal(t, 2, client.Tracker.Query().CountX(ctx), "no orphans")
	d, _ := GetDetailByPackageAndUrl("p", "b")
	assert.NotContains(t, d.TrackIds, "tmdb")
}

// A database from before score_exact and lists opens with its rows.
func TestTrackerMigration(t *testing.T) {
	dsn := "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "old.db")) + "?_pragma=foreign_keys(1)"
	old, err := sql.Open("sqlite3", dsn)
	require.NoError(t, err)
	defer old.Close()
	for _, q := range []string{
		"CREATE TABLE `details` (`id` integer NOT NULL PRIMARY KEY AUTOINCREMENT, `title` text NULL, `cover` text NULL, `desc` text NULL, `detail_url` text NOT NULL, `package` text NOT NULL, `downloaded` json NULL, `episodes` text NULL, `headers` text NULL, `track_ids` json NULL, `tags` json NULL)",
		"CREATE UNIQUE INDEX `detail_package_detail_url` ON `details` (`package`, `detail_url`)",
		"CREATE TABLE `trackers` (`id` integer NOT NULL PRIMARY KEY AUTOINCREMENT, `tracker_id` text NOT NULL, `provider` text NOT NULL, `status` text NOT NULL, `score` integer NULL, `progress` integer NOT NULL, `total_progress` integer NULL, `start_date` integer NULL, `finish_date` integer NULL)",
		"CREATE UNIQUE INDEX `tracker_tracker_id_provider` ON `trackers` (`tracker_id`, `provider`)",
		"CREATE TABLE `detail_trackers` (`detail_id` integer NOT NULL, `tracker_id` integer NOT NULL, PRIMARY KEY (`detail_id`, `tracker_id`), CONSTRAINT `detail_trackers_detail_id` FOREIGN KEY (`detail_id`) REFERENCES `details` (`id`) ON DELETE CASCADE, CONSTRAINT `detail_trackers_tracker_id` FOREIGN KEY (`tracker_id`) REFERENCES `trackers` (`id`) ON DELETE CASCADE)",
		"INSERT INTO `details` (`id`, `detail_url`, `package`) VALUES (1, 'a', 'p')",
		"INSERT INTO `trackers` (`id`, `tracker_id`, `provider`, `status`, `score`, `progress`) VALUES (1, '21', 'anilist', 'CURRENT', 8, 3)",
		"INSERT INTO `detail_trackers` VALUES (1, 1)",
	} {
		_, err := old.Exec(q)
		require.NoError(t, err, q)
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", old)))
	require.NoError(t, client.Schema.Create(context.Background()))
	ext.SetEntClientForTest(client)
	defer ext.SetEntClientForTest(nil)
	got := trackersOf(t, "a")[tracker.ProviderAnilist]
	require.NotNil(t, got)
	assert.Equal(t, 8, *got.Score)
	assert.Equal(t, 3, got.Progress)
}
