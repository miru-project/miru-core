package backup

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/ent"
	"github.com/miru-project/miru-core/ent/detail"
	"github.com/miru-project/miru-core/ent/extensionsetting"
	"github.com/miru-project/miru-core/ent/tracker"
	"github.com/miru-project/miru-core/ext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var ctx = context.Background()

var everything = Options{Library: true, History: true, Sources: true, Settings: true, Keys: []string{"Theme", "MangaBookmarks"}}

// device is a fresh database that the package then sees as the live one.
func device(t *testing.T) *ent.Client {
	path := filepath.Join(t.TempDir(), "miru.db")
	db, err := sql.Open("sqlite3", "file:"+filepath.ToSlash(path)+"?cache=shared&_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)")
	require.NoError(t, err)
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", db)))
	require.NoError(t, client.Schema.Create(ctx))
	old := config.Global.Database.DBName
	config.Global.Database.DBName = path
	ext.SetEntClientForTest(client)
	t.Cleanup(func() {
		client.Close()
		config.Global.Database.DBName = old
		ext.SetEntClientForTest(nil)
	})
	return client
}

func history(c *ent.Client, url string, progress int, date time.Time) {
	c.History.Create().SetPackage("p").SetURL(url).SetDetailUrl("a").SetType("bangumi").SetEpisodeGroupID(0).
		SetEpisodeID(1).SetTitle("A").SetEpisodeTitle("E").SetProgress(progress).SetTotalProgress(100).SetDate(date).SaveX(ctx)
}

func seed(c *ent.Client) {
	pad := c.Favorite.Create().SetPackage("p").SetURL("pad").SetType("manga").SetTitle("pad").SaveX(ctx)
	fav := c.Favorite.Create().SetPackage("p").SetURL("a").SetType("bangumi").SetTitle("A").SaveX(ctx)
	c.Favorite.DeleteOne(pad).ExecX(ctx) // ids differ from the other device
	c.FavoriteGroup.Create().SetName("Watching").AddFavorites(fav).SaveX(ctx)
	history(c, "e1", 40, time.Now())
	tr := c.Tracker.Create().SetTrackerID("21").SetProvider(tracker.ProviderAnilist).SetStatus("CURRENT").SetProgress(3).SaveX(ctx)
	c.Detail.Create().SetPackage("p").SetDetailUrl("a").SetTitle("A").SetHeaders(`{"Cookie":"secret-cookie"}`).
		SetDownloaded([]string{"x"}).SetTrackIds(map[string]string{"TMDB": "7"}).AddTrackers(tr).SaveX(ctx)
	c.Detail.Create().SetPackage("p").SetDetailUrl("only-visited").SetTitle("V").SaveX(ctx)
	c.ExtensionRepoSetting.Create().SetName("R").SetLink("https://r/index.json").SaveX(ctx)
	c.ExtensionSetting.Create().SetPackage("p").SetTitle("t").SetKey("pass").SetValue("secret-password").SaveX(ctx)
	c.ExtensionSetting.Create().SetPackage("p").SetTitle("t").SetKey("hd").SetValue("true").SetDbType(extensionsetting.DbTypeToggle).SaveX(ctx)
	c.Download.Create().SetURL([]string{"u"}).SetWatchUrl("w").SetDetailUrl("a").SetPackage("p").SetKey("k").SetTitle("A").SetStatus("Paused").SaveX(ctx)
	c.AppSetting.Create().SetKey("Theme").SetValue("dark").SaveX(ctx)
	c.AppSetting.Create().SetKey("MangaBookmarks").SetValue("1,2").SaveX(ctx)
	c.AppSetting.Create().SetKey("AniListToken").SetValue("secret-token").SaveX(ctx)
}

// export makes a backup and moves it out, as the app does.
func export(t *testing.T, logins bool) (string, *Info) {
	path, info, err := Create(ctx, everything.Keys, logins)
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "b.mirubackup")
	require.NoError(t, os.Rename(path, out))
	return out, info
}

func setting(c *ent.Client, key string) string {
	for _, s := range c.AppSetting.Query().AllX(ctx) {
		if s.Key == key {
			return s.Value
		}
	}
	return ""
}

func TestRoundTrip(t *testing.T) {
	seed(device(t))
	file, info := export(t, false)
	assert.Equal(t, []string{"p"}, info.Packages)

	c := device(t)
	seen, err := Inspect(ctx, file)
	require.NoError(t, err)
	assert.Equal(t, info, seen)
	require.NoError(t, Restore(ctx, file, everything))

	g := c.FavoriteGroup.Query().WithFavorites().OnlyX(ctx)
	assert.Equal(t, "Watching", g.Name)
	require.Len(t, g.Edges.Favorites, 1)
	assert.Equal(t, "a", g.Edges.Favorites[0].URL)
	assert.Equal(t, 40, c.History.Query().OnlyX(ctx).Progress)
	d := c.Detail.Query().WithTrackers().OnlyX(ctx)
	assert.Equal(t, map[string]string{"TMDB": "7"}, d.TrackIds)
	require.Len(t, d.Edges.Trackers, 1)
	assert.Equal(t, 3, d.Edges.Trackers[0].Progress)
	assert.Nil(t, d.Headers)
	assert.Equal(t, "https://r/index.json", c.ExtensionRepoSetting.Query().OnlyX(ctx).Link)
	assert.Equal(t, "hd", c.ExtensionSetting.Query().OnlyX(ctx).Key)
	assert.Zero(t, c.Download.Query().CountX(ctx))
	assert.Equal(t, "dark", setting(c, "Theme"))

	// again changes nothing
	require.NoError(t, Restore(ctx, file, everything))
	assert.Equal(t, 1, c.Favorite.Query().CountX(ctx))
	assert.Equal(t, 1, c.Tracker.Query().CountX(ctx))
}

func TestSecretsStayOut(t *testing.T) {
	c := device(t)
	seed(c)
	file, _ := export(t, false)
	raw, err := os.ReadFile(file)
	require.NoError(t, err)
	for _, s := range []string{"secret-token", "secret-password", "secret-cookie", "only-visited"} {
		assert.NotContains(t, string(raw), s)
	}
	file, info := export(t, true)
	raw, _ = os.ReadFile(file)
	assert.True(t, info.HasLogins)
	assert.Contains(t, string(raw), "secret-password")
	assert.NotContains(t, string(raw), "secret-token", "not in the keys")
	assert.Equal(t, 1, c.Download.Query().CountX(ctx), "live database untouched")
}

func TestMergeKeepsNewestAndLocal(t *testing.T) {
	src := device(t)
	seed(src)
	// 12:00+08:00 is before 05:00Z, though its text sorts after
	early := time.Date(2026, 12, 1, 12, 0, 0, 0, time.FixedZone("", 8*3600))
	late := time.Date(2026, 12, 1, 5, 0, 0, 0, time.UTC)
	history(src, "older-here", 10, early)
	history(src, "newer-here", 90, late)
	file, _ := export(t, false)

	c := device(t)
	history(c, "older-here", 80, late)
	history(c, "newer-here", 20, early)
	c.Favorite.Create().SetPackage("p").SetURL("mine").SetType("manga").SetTitle("M").SaveX(ctx)
	tr := c.Tracker.Create().SetTrackerID("99").SetProvider(tracker.ProviderAnilist).SetStatus("").SetProgress(1).SaveX(ctx)
	c.Detail.Create().SetPackage("p").SetDetailUrl("a").SetTrackIds(map[string]string{"TMDB": "8"}).AddTrackers(tr).SaveX(ctx)
	c.AppSetting.Create().SetKey("MangaBookmarks").SetValue("2,3").SaveX(ctx)
	c.AppSetting.Create().SetKey("AniListToken").SetValue("mine").SaveX(ctx)
	require.NoError(t, Restore(ctx, file, everything))

	got := map[string]int{}
	for _, h := range c.History.Query().AllX(ctx) {
		got[h.URL] = h.Progress
	}
	assert.Equal(t, map[string]int{"older-here": 80, "newer-here": 90, "e1": 40}, got)
	assert.Equal(t, 2, c.Favorite.Query().CountX(ctx))
	d := c.Detail.Query().Where(detail.DetailUrl("a")).WithTrackers().OnlyX(ctx)
	require.Len(t, d.Edges.Trackers, 1, "one per provider")
	assert.Equal(t, "99", d.Edges.Trackers[0].TrackerID)
	assert.Equal(t, "8", d.TrackIds["TMDB"])
	assert.Equal(t, 1, c.Tracker.Query().CountX(ctx), "no orphans")
	assert.Equal(t, "2,3,1", setting(c, "MangaBookmarks"))
	assert.Equal(t, "mine", setting(c, "AniListToken"))
}

func TestReplaceThenUndo(t *testing.T) {
	seed(device(t))
	file, _ := export(t, false)
	c := device(t)
	_, err := Inspect(ctx, "")
	assert.ErrorIs(t, err, ErrNoUndo)
	c.Favorite.Create().SetPackage("p").SetURL("mine").SetType("manga").SetTitle("M").SaveX(ctx)
	c.AppSetting.Create().SetKey("Theme").SetValue("light").SaveX(ctx)

	o := everything
	o.Replace = true
	o.History = false
	require.NoError(t, Restore(ctx, file, o))
	assert.Equal(t, "a", c.Favorite.Query().OnlyX(ctx).URL)
	assert.Zero(t, c.History.Query().CountX(ctx), "part not chosen")

	o.History = true
	require.NoError(t, Restore(ctx, "", o))
	assert.Equal(t, "mine", c.Favorite.Query().OnlyX(ctx).URL)
	assert.Equal(t, "light", setting(c, "Theme"))
	assert.Zero(t, c.FavoriteGroup.Query().CountX(ctx))
}

func TestBadFiles(t *testing.T) {
	c := device(t)
	seed(c)
	file, _ := export(t, false)
	edit := func(q string) string {
		out := filepath.Join(t.TempDir(), "x")
		require.NoError(t, copyFile(file, out))
		db, err := open(out)
		require.NoError(t, err)
		defer db.Close()
		_, err = db.Exec(q)
		require.NoError(t, err)
		return out
	}
	text := filepath.Join(t.TempDir(), "t")
	require.NoError(t, os.WriteFile(text, []byte("not a database, just some text"), 0o600))
	raw, _ := os.ReadFile(file)
	cut := filepath.Join(t.TempDir(), "cut")
	require.NoError(t, os.WriteFile(cut, raw[:len(raw)/2], 0o600))

	for name, tc := range map[string]struct {
		path string
		want error
	}{
		"text":      {text, ErrNotBackup},
		"cut short": {cut, ErrNotBackup},
		"live db":   {livePath(), ErrNotBackup},
		"newer":     {edit("PRAGMA user_version = 99"), ErrNewer},
		"trigger":   {edit("CREATE TRIGGER x AFTER INSERT ON favorites BEGIN DELETE FROM histories; END"), ErrNotBackup},
	} {
		assert.ErrorIs(t, Restore(ctx, tc.path, everything), tc.want, name)
	}
	assert.Equal(t, 1, c.Favorite.Query().CountX(ctx))
}

// A failure halfway leaves the database and the undo copy as they were.
func TestFailedRestoreRollsBack(t *testing.T) {
	seed(device(t))
	file, _ := export(t, false)
	c := device(t)
	c.Favorite.Create().SetPackage("p").SetURL("mine").SetType("manga").SetTitle("M").SaveX(ctx)
	db, err := open(livePath())
	require.NoError(t, err)
	defer db.Close()
	_, err = db.Exec("CREATE TRIGGER fail BEFORE INSERT ON histories BEGIN SELECT RAISE(ABORT, 'no'); END")
	require.NoError(t, err)
	o := everything
	o.Replace = true
	require.Error(t, Restore(ctx, file, o))
	assert.Equal(t, "mine", c.Favorite.Query().OnlyX(ctx).URL)
	_, err = Inspect(ctx, "")
	assert.ErrorIs(t, err, ErrNoUndo)
}

// A backup from before a column existed is brought up to date first.
func TestOldBackup(t *testing.T) {
	seed(device(t))
	file, _ := export(t, false)
	db, err := open(file)
	require.NoError(t, err)
	require.NoError(t, execAll(ctx, db, "ALTER TABLE trackers DROP COLUMN score_exact", "ALTER TABLE details DROP COLUMN tags"))
	require.NoError(t, db.Close())
	before, _ := os.ReadFile(file)

	c := device(t)
	require.NoError(t, Restore(ctx, file, everything))
	assert.Equal(t, 1, c.Tracker.Query().CountX(ctx))
	after, _ := os.ReadFile(file)
	assert.Equal(t, before, after, "the user's file is only read")
}
