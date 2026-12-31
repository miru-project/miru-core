package backup

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/miru-project/miru-core/pkg/db"
	"modernc.org/sqlite"
)

// undoName is the full copy of the database made before a restore.
const undoName = "before-restore.db"

type Options struct {
	Replace  bool // drop what the backup does not have
	Library  bool // favorites, groups, tracking
	History  bool
	Sources  bool // repositories, extension settings
	Settings bool
	Keys     []string // app settings that may be written
}

// commaLists are app settings merged item by item instead of overwritten.
var commaLists = []string{"MangaBookmarks", "NovelBookmarks"}

func init() {
	// Dates are stored as local time plus zone, so they do not sort as text.
	sqlite.MustRegisterDeterministicScalarFunction("miru_time", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			return parseTime(args[0]), nil
		})
}

func parseTime(v driver.Value) int64 {
	var s string
	switch v := v.(type) {
	case string:
		s = v
	case []byte:
		s = string(v)
	case time.Time:
		return v.UnixMicro()
	}
	// time.Time.String(): the zone name and the m=+ suffix say nothing new
	if f := strings.Fields(s); len(f) >= 3 {
		if t, err := time.Parse("2006-01-02 15:04:05.999999999 -0700", strings.Join(f[:3], " ")); err == nil {
			return t.UnixMicro()
		}
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999-07:00", time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999", "2006-01-02",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMicro()
		}
	}
	return 0
}

// Restore merges a backup into the live database in one transaction, after
// saving the current state for undo. An empty path undoes the last restore.
func Restore(ctx context.Context, path string, o Options) error {
	mu.Lock()
	defer mu.Unlock()
	staged, err := stage(ctx, path)
	if err != nil {
		return err
	}
	defer os.Remove(staged)

	dir, err := workDir()
	if err != nil {
		return err
	}
	undo := filepath.Join(dir, undoName)
	if err := snapshot(ctx, undo+".new", true); err != nil {
		return err
	}
	if err := merge(ctx, staged, o); err != nil {
		os.Remove(undo + ".new")
		return err
	}
	db.ReloadAppSettings()
	return os.Rename(undo+".new", undo)
}

func merge(ctx context.Context, staged string, o Options) (err error) {
	live, err := open(livePath())
	if err != nil {
		return err
	}
	defer live.Close()
	// ATTACH and the transaction belong to one connection
	conn, err := live.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "ATTACH ? AS src", staged); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// not ctx: it may be what failed
			conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	var steps []string
	add := func(on bool, wipe, fill []string) {
		if on && o.Replace {
			steps = append(steps, wipe...)
		}
		if on {
			steps = append(steps, fill...)
		}
	}
	add(o.Library, wipeLibrary, fillLibrary)
	add(o.History, []string{"DELETE FROM main.histories"}, fillHistory)
	add(o.Sources, []string{"DELETE FROM main.extension_repo_settings"}, fillSources)
	if err := execAll(ctx, conn, steps...); err != nil {
		return err
	}
	if o.Settings {
		if err := mergeSettings(ctx, conn, o); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, "COMMIT")
	return err
}

// Row ids differ between databases: rows are matched by their natural key.

// details stay, they also serve the downloads
var wipeLibrary = []string{
	"DELETE FROM main.favorites",
	"DELETE FROM main.favorite_groups",
	"DELETE FROM main.trackers",
	"UPDATE main.details SET track_ids = NULL",
}

var fillLibrary = []string{
	`INSERT INTO main.favorites (package, url, type, title, cover, date)
	 SELECT package, url, type, title, cover, date FROM src.favorites WHERE true
	 ON CONFLICT DO NOTHING`,
	`INSERT INTO main.favorite_groups (name, date)
	 SELECT name, date FROM src.favorite_groups WHERE true
	 ON CONFLICT DO NOTHING`,
	`INSERT OR IGNORE INTO main.favorite_group_favorites (favorite_group_id, favorite_id)
	 SELECT mg.id, mf.id
	 FROM src.favorite_group_favorites l
	 JOIN src.favorite_groups sg ON sg.id = l.favorite_group_id
	 JOIN src.favorites sf ON sf.id = l.favorite_id
	 JOIN main.favorite_groups mg ON mg.name = sg.name
	 JOIN main.favorites mf ON mf.package = sf.package AND mf.url = sf.url`,
	// the title's own page data is a cache: only the links are merged
	`INSERT INTO main.details (title, cover, desc, detail_url, package, episodes, track_ids, tags)
	 SELECT title, cover, desc, detail_url, package, episodes, track_ids, tags FROM src.details WHERE true
	 ON CONFLICT DO UPDATE SET track_ids = json_patch(
	   coalesce(nullif(CAST(excluded.track_ids AS TEXT), 'null'), '{}'),
	   coalesce(nullif(CAST(details.track_ids AS TEXT), 'null'), '{}'))`,
	`INSERT INTO main.trackers (tracker_id, provider, status, score, score_exact, lists, progress, total_progress, start_date, finish_date)
	 SELECT tracker_id, provider, status, score, score_exact, lists, progress, total_progress, start_date, finish_date FROM src.trackers WHERE true
	 ON CONFLICT DO NOTHING`,
	// one per provider and title: the link already here stays
	`INSERT OR IGNORE INTO main.detail_trackers (detail_id, tracker_id)
	 SELECT md.id, mt.id
	 FROM src.detail_trackers l
	 JOIN src.details sd ON sd.id = l.detail_id
	 JOIN src.trackers st ON st.id = l.tracker_id
	 JOIN main.details md ON md.package = sd.package AND md.detail_url = sd.detail_url
	 JOIN main.trackers mt ON mt.tracker_id = st.tracker_id AND mt.provider = st.provider
	 WHERE NOT EXISTS (
	   SELECT 1 FROM main.detail_trackers x JOIN main.trackers t ON t.id = x.tracker_id
	   WHERE x.detail_id = md.id AND t.provider = st.provider)`,
	"DELETE FROM main.trackers WHERE id NOT IN (SELECT tracker_id FROM main.detail_trackers)",
}

// the most recently watched side wins
var fillHistory = []string{
	`INSERT INTO main.histories (package, url, detail_url, cover, type, episode_group_id, episode_id, title, episode_title, progress, total_progress, date)
	 SELECT package, url, detail_url, cover, type, episode_group_id, episode_id, title, episode_title, progress, total_progress, date FROM src.histories WHERE true
	 ON CONFLICT DO UPDATE SET
	   cover = excluded.cover, type = excluded.type,
	   episode_group_id = excluded.episode_group_id, episode_id = excluded.episode_id,
	   title = excluded.title, episode_title = excluded.episode_title,
	   progress = excluded.progress, total_progress = excluded.total_progress, date = excluded.date
	 WHERE miru_time(excluded.date) > miru_time(histories.date)`,
}

// Settings are never wiped: a backup leaves some out on purpose, and an
// installed extension needs its rows.
var fillSources = []string{
	`INSERT INTO main.extension_repo_settings (link, name)
	 SELECT link, name FROM src.extension_repo_settings WHERE true
	 ON CONFLICT DO NOTHING`,
	`INSERT INTO main.extension_settings (package, title, key, value, default_value, db_type, description, options)
	 SELECT package, title, key, value, default_value, db_type, description, options FROM src.extension_settings WHERE true
	 ON CONFLICT DO UPDATE SET value = excluded.value
	 WHERE excluded.value IS NOT NULL AND excluded.db_type = extension_settings.db_type`,
}

func mergeSettings(ctx context.Context, conn *sql.Conn, o Options) error {
	src, err := readSettings(ctx, conn, "SELECT key, value FROM src.app_settings")
	if err != nil {
		return err
	}
	cur, err := readSettings(ctx, conn, "SELECT key, value FROM main.app_settings")
	if err != nil {
		return err
	}
	for key, value := range src {
		if !slices.Contains(o.Keys, key) {
			continue
		}
		if !o.Replace && slices.Contains(commaLists, key) {
			value = unionList(cur[key], value)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO main.app_settings (key, value) VALUES (?, ?)
			ON CONFLICT DO UPDATE SET value = excluded.value`, key, value); err != nil {
			return err
		}
	}
	return nil
}

func readSettings(ctx context.Context, conn *sql.Conn, query string) (map[string]string, error) {
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	return out, rows.Err()
}

func unionList(a, b string) string {
	var out []string
	for _, item := range strings.Split(a+","+b, ",") {
		if item != "" && !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return strings.Join(out, ",")
}
