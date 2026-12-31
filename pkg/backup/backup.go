// Package backup exports the database to one file and merges such a file back.
//
// A backup is a stripped SQLite copy of the live database. PRAGMA user_version
// holds SchemaVersion, PRAGMA application_id marks the file as a Miru backup.
package backup

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/ent"
	_ "github.com/miru-project/miru-core/ent/runtime"
	_ "modernc.org/sqlite"
)

// SchemaVersion of ent/schema as written into backups.
//
// ent adds missing tables and columns by itself. Raise this when an older app
// must not read the new backups (renamed field, changed meaning), and convert
// the older ones in openStaged, before Schema.Create.
const SchemaVersion = 1

const applicationID = 0x4D495255 // "MIRU"

var (
	ErrNotBackup = errors.New("not a Miru backup, or the file is damaged")
	ErrNewer     = errors.New("the backup was made by a newer version of Miru")
	ErrNoUndo    = errors.New("no restore to undo")
)

// one at a time: they share the working files
var mu sync.Mutex

type Info struct {
	CreatedAt time.Time
	Favorites int
	Groups    int
	History   int
	Trackers  int
	Repos     int
	Settings  int
	HasLogins bool
	Packages  []string
}

func livePath() string { return config.Global.Database.DBName }

func workDir() (string, error) {
	dir := filepath.Join(filepath.Dir(livePath()), "backups")
	return dir, os.MkdirAll(dir, 0o700)
}

// open uses the "sqlite" driver, which has the functions of merge.go.
func open(path string) (*sql.DB, error) {
	// temp_store: Android has no temp directory SQLite could use
	return sql.Open("sqlite", "file:"+filepath.ToSlash(path)+
		"?_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&_pragma=temp_store(memory)")
}

func execAll(ctx context.Context, x interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, queries ...string) error {
	for _, q := range queries {
		if _, err := x.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("%w in %q", err, q)
		}
	}
	return nil
}

// snapshot copies the live database to path as a full, unstripped backup.
func snapshot(ctx context.Context, path string, logins bool) (err error) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(path)
		}
	}()
	live, err := open(livePath())
	if err != nil {
		return err
	}
	defer live.Close()
	if _, err := live.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return err
	}
	dst, err := open(path)
	if err != nil {
		return err
	}
	defer dst.Close()
	if err := execAll(ctx, dst,
		fmt.Sprintf("PRAGMA application_id = %d", applicationID),
		fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion),
		"CREATE TABLE backup_info (created_at INTEGER NOT NULL, has_logins INTEGER NOT NULL)",
	); err != nil {
		return err
	}
	_, err = dst.ExecContext(ctx, "INSERT INTO backup_info VALUES (?, ?)", time.Now().Unix(), logins)
	return err
}

// Create writes a backup and returns its path. Only the app settings in keys
// are kept, so a setting nobody listed never leaves the device.
func Create(ctx context.Context, keys []string, logins bool) (string, *Info, error) {
	mu.Lock()
	defer mu.Unlock()
	dir, err := workDir()
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(dir, "export.mirubackup")
	if err := snapshot(ctx, path, logins); err != nil {
		return "", nil, err
	}
	info, err := strip(ctx, path, keys, logins)
	if err != nil {
		os.Remove(path)
		return "", nil, err
	}
	return path, info, nil
}

func strip(ctx context.Context, path string, keys []string, logins bool) (*Info, error) {
	db, err := open(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	allowed, err := json.Marshal(append([]string{}, keys...))
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx,
		"DELETE FROM app_settings WHERE key NOT IN (SELECT value FROM json_each(?))", string(allowed)); err != nil {
		return nil, err
	}
	if !logins {
		// any text field may hold a password
		if err := execAll(ctx, db, "DELETE FROM extension_settings WHERE db_type = 'input'"); err != nil {
			return nil, err
		}
	}
	if err := execAll(ctx, db,
		"DELETE FROM downloads",
		"DELETE FROM tracks",
		// cached pages of titles that are in no list
		`DELETE FROM details
		 WHERE id NOT IN (SELECT detail_id FROM detail_trackers)
		   AND (package, detail_url) NOT IN (SELECT package, url FROM favorites)
		   AND (package, detail_url) NOT IN (SELECT package, detail_url FROM histories WHERE detail_url IS NOT NULL)`,
		// headers may hold cookies
		"UPDATE details SET headers = NULL, downloaded = NULL",
		// deleted rows stay in the file until then
		"VACUUM",
	); err != nil {
		return nil, err
	}
	return readInfo(ctx, db)
}

// Inspect tells what a backup holds. An empty path is the undo copy.
func Inspect(ctx context.Context, path string) (*Info, error) {
	mu.Lock()
	defer mu.Unlock()
	staged, err := stage(ctx, path)
	if err != nil {
		return nil, err
	}
	defer os.Remove(staged)
	db, err := open(staged)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	return readInfo(ctx, db)
}

// stage copies the backup into the work directory, checks it and brings the
// copy to the current schema. The user's own file is only ever read.
func stage(ctx context.Context, path string) (string, error) {
	dir, err := workDir()
	if err != nil {
		return "", err
	}
	if path == "" {
		path = filepath.Join(dir, undoName)
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return "", ErrNoUndo
		}
	}
	staged := filepath.Join(dir, "staged.db")
	if err := copyFile(path, staged); err != nil {
		return "", err
	}
	if err := openStaged(ctx, staged); err != nil {
		os.Remove(staged)
		return "", err
	}
	return staged, nil
}

func openStaged(ctx context.Context, staged string) error {
	db, err := open(staged)
	if err != nil {
		return err
	}
	defer db.Close()

	var app, version, code int
	var check string
	if db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&app) != nil || app != applicationID {
		return ErrNotBackup
	}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return ErrNotBackup
	}
	if version > SchemaVersion {
		return ErrNewer
	}
	if db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&check) != nil || check != "ok" {
		return ErrNotBackup
	}
	// The app makes neither; in a file from elsewhere they could run SQL.
	if db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type IN ('trigger', 'view')").Scan(&code) != nil || code != 0 {
		return ErrNotBackup
	}
	client := ent.NewClient(ent.Driver(entsql.OpenDB("sqlite3", db)))
	if err := client.Schema.Create(ctx); err != nil {
		return fmt.Errorf("upgrading the backup: %w", err)
	}
	return nil
}

func readInfo(ctx context.Context, db *sql.DB) (*Info, error) {
	info := &Info{}
	var created int64
	if err := db.QueryRowContext(ctx, `SELECT created_at, has_logins,
		(SELECT count(*) FROM favorites),
		(SELECT count(*) FROM favorite_groups),
		(SELECT count(*) FROM histories),
		(SELECT count(*) FROM detail_trackers),
		(SELECT count(*) FROM extension_repo_settings),
		(SELECT count(*) FROM app_settings) + (SELECT count(*) FROM extension_settings)
		FROM backup_info`).Scan(&created, &info.HasLogins, &info.Favorites, &info.Groups,
		&info.History, &info.Trackers, &info.Repos, &info.Settings); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotBackup, err)
	}
	info.CreatedAt = time.Unix(created, 0)
	rows, err := db.QueryContext(ctx, "SELECT package FROM favorites UNION SELECT package FROM histories")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var pkg string
		if err := rows.Scan(&pkg); err != nil {
			return nil, err
		}
		info.Packages = append(info.Packages, pkg)
	}
	return info, rows.Err()
}

func copyFile(from, to string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}
