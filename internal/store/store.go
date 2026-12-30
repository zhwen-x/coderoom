// Package store owns all persistence: the SQLite database plus the on-disk
// layout for test data and submitted code.
//
// Concurrency model: SQLite in WAL mode handles concurrent readers natively,
// but only one writer at a time. Rather than serialising everything onto a
// single connection (which would make a slow read block all writes), reads run
// concurrently and writes are serialised with a mutex. At the 50-client scale
// this project targets, writes are a trickle (~2/s from snapshots), so this is
// ample; the mutex is also the natural seam to replace if the judge is ever
// split onto its own machine.
package store

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaFS embed.FS

// Store is the handle to all persistent state.
type Store struct {
	db      *sql.DB
	dataDir string
	wmu     sync.Mutex // serialises write transactions
}

// NowMS returns the current time as unix milliseconds, the unit used for every
// timestamp in the schema and on the wire.
func NowMS() int64 { return time.Now().UnixMilli() }

// Open prepares dataDir and opens (creating if needed) the database inside it.
func Open(dataDir string) (*Store, error) {
	for _, sub := range []string{"", "problems", "submissions", "exports"} {
		if err := os.MkdirAll(filepath.Join(dataDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("create data dir: %w", err)
		}
	}

	dbPath := filepath.Join(dataDir, "coderoom.db")
	dsn := "file:" + dbPath + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)" +
		"&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(8)
	db.SetConnMaxIdleTime(5 * time.Minute)

	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	s := &Store{db: db, dataDir: dataDir}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	// After the schema, before anything reads a path: a data directory copied
	// from another machine is repaired here or not at all.
	if err := s.repairPaths(); err != nil {
		db.Close()
		return nil, fmt.Errorf("repair stored paths: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// DataDir is the root of the on-disk layout (test data, code, exports).
func (s *Store) DataDir() string { return s.dataDir }

func (s *Store) migrate() error {
	schema, err := schemaFS.ReadFile("schema.sql")
	if err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if _, err := s.db.Exec(string(schema)); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	_, err = s.db.Exec(
		`INSERT INTO meta(key, value) VALUES('schema_version','1')
		 ON CONFLICT(key) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("stamp schema version: %w", err)
	}
	return s.addColumns()
}

// addedColumn is a column introduced after the initial schema. schema.sql
// carries the current shape for a fresh database; this list brings an existing
// one up to date. Keeping both means a teacher who already ran an exam does
// not lose their data on an upgrade.
type addedColumn struct {
	table, column, ddl string
}

var addedColumns = []addedColumn{
	// M2: a submission the teacher promoted from a timed snapshot, because the
	// student wrote code but never pressed submit. Records which snapshot it
	// came from so the gradebook can show it was not a normal hand-in.
	{"submissions", "promoted_from", "INTEGER"},

	// M3: invigilation state carried on the session row. focused/foreground
	// are the live view the dashboard shows; offline_alerted is the latch that
	// keeps one lost-heartbeat episode from alerting on every sweep.
	{"sessions", "focused", "INTEGER NOT NULL DEFAULT 1"},
	{"sessions", "foreground", "TEXT NOT NULL DEFAULT ''"},
	{"sessions", "offline_alerted", "INTEGER NOT NULL DEFAULT 0"},

	// M4: the client's own account of what it is enforcing on its machine.
	{"sessions", "guard_json", "TEXT NOT NULL DEFAULT '{}'"},

	// M5: per-problem tolerance for numeric output.
	{"problems", "float_eps", "REAL NOT NULL DEFAULT 0"},

	// Auto hand-in: the exam's own rule for submitting unsent code when it
	// ends, and who a promoted submission was promoted by.
	{"exams", "auto_submit_on_end", "INTEGER NOT NULL DEFAULT 0"},
	{"submissions", "promoted_by", "TEXT NOT NULL DEFAULT ''"},

	// Answering languages moved from the problem to the exam. The problems
	// table keeps its now-unused languages column: dropping it buys nothing
	// and an old database would have to be rewritten for it.
	{"exams", "languages", "TEXT NOT NULL DEFAULT ''"},

	// A ceiling on the final mark, so a paper can carry more than the exam is
	// worth: 120 分的题目、100 分封顶 lets a student make up a lost question
	// elsewhere. 0 means no ceiling, which is what every existing exam reads
	// as - the feature cannot change a mark that has already been published.
	{"exams", "score_cap", "INTEGER NOT NULL DEFAULT 0"},

	// 考试说明: the page shown before the first problem and while the paper is
	// still locked. Empty is what every existing exam reads as, and an empty
	// notice means no such page at all - so an upgrade adds nothing to a
	// session that was built without one.
	{"exams", "notice_md", "TEXT NOT NULL DEFAULT ''"},
}

func (s *Store) addColumns() error {
	for _, c := range addedColumns {
		has, err := s.hasColumn(c.table, c.column)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		stmt := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", c.table, c.column, c.ddl)
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("add column %s.%s: %w", c.table, c.column, err)
		}
	}
	return nil
}

func (s *Store) hasColumn(table, column string) (bool, error) {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// write runs fn inside a serialised write transaction.
func (s *Store) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// exec runs a single serialised write statement.
func (s *Store) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return s.db.ExecContext(ctx, query, args...)
}

// repairPaths rewrites paths left behind by builds that stored them absolute.
//
// This is what makes an existing data directory survive being copied: the rows
// name a folder that does not exist on this machine, but the part that matters
// - submissions/<exam>/<student>/<problem>/<file> - is still in there, and the
// files are still sitting at exactly that place under the new data directory.
// So the prefix is thrown away and the tail kept.
//
// Deliberately conservative. A path that is already relative is left alone, so
// this is idempotent; one with no recognisable tail is left alone too, because
// a wrong guess would point at nothing and lose the only record of where the
// file came from. It runs at startup, where a few hundred UPDATEs cost
// milliseconds.
func (s *Store) repairPaths() error {
	for _, c := range []struct{ table, column, marker string }{
		{"submissions", "code_path", "submissions"},
		{"testcases", "input_path", "problems"},
		{"testcases", "output_path", "problems"},
	} {
		rows, err := s.db.Query(
			`SELECT rowid, ` + c.column + ` FROM ` + c.table)
		if err != nil {
			return err
		}
		type fix struct {
			rowid int64
			path  string
		}
		var fixes []fix
		for rows.Next() {
			var id int64
			var p string
			if err := rows.Scan(&id, &p); err != nil {
				rows.Close()
				return err
			}
			if rel, ok := tailFrom(p, c.marker); ok {
				fixes = append(fixes, fix{id, rel})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, f := range fixes {
			if _, err := s.db.Exec(
				`UPDATE `+c.table+` SET `+c.column+`=? WHERE rowid=?`,
				f.path, f.rowid); err != nil {
				return err
			}
		}
		if len(fixes) > 0 {
			log.Printf("数据目录路径修复：%s.%s 有 %d 行是旧版写入的绝对路径，已改为相对路径",
				c.table, c.column, len(fixes))
		}
	}
	return nil
}

// tailFrom finds the part of an old absolute path that is still meaningful
// under a new data directory: everything from the last marker segment on.
// Reports false when the path needs no repair or cannot be recognised.
//
// The *last* occurrence, because a data directory may itself sit inside a
// folder of the same name - D:\submissions\coderoom-data\submissions\... is
// not a contrivance, it is what happens when someone tidies up.
func tailFrom(stored, marker string) (string, bool) {
	if stored == "" {
		return "", false
	}
	parts := strings.Split(strings.ReplaceAll(stored, `\`, "/"), "/")
	if parts[0] == marker {
		return "", false // already in stored form: nothing to do
	}
	// Deliberately not asking "is this absolute": filepath.IsAbs answers that
	// about the platform running now, not the one that wrote the row, so a
	// Unix path read on Windows would be called relative and left broken.
	// Whether the path starts with the marker is the same question, and it has
	// the same answer everywhere.
	for i := len(parts) - 1; i > 0; i-- {
		if parts[i] == marker {
			return strings.Join(parts[i:], "/"), true
		}
	}
	return "", false
}

// Paths to files under the data directory are stored in the database relative
// to that directory, and resolved back to absolute on the way out.
//
// They used to be stored absolute, which quietly tied a data directory to the
// machine and folder it was created in. Copy 考场数据 to another teacher's PC -
// or just move the folder - and the database still pointed at the old
// location: 考试、题库、成绩 all looked fine, because those live in the
// database, while every path to a *file* broke at once. Submitted code could
// not be opened, 查重 and 回放 had nothing to read, and re-judging would have
// failed on missing test data.
//
// relPath stores, absPath reads. Slashes are normalised on the way in so a
// database written on Windows can be read on anything.

func (s *Store) relPath(abs string) string {
	rel, err := filepath.Rel(s.dataDir, abs)
	if err != nil || strings.HasPrefix(rel, "..") {
		// Outside the data directory: not ours to make relative, and storing
		// it as-is is more honest than storing something wrong.
		return abs
	}
	return filepath.ToSlash(rel)
}

// absPath turns a stored path back into one that can be opened. A stored
// absolute path is from before this change, or from outside the data
// directory, and is handed back unchanged - repairPaths rewrites the ones it
// can recognise at startup.
func (s *Store) absPath(stored string) string {
	if stored == "" {
		return ""
	}
	if looksAbsolute(stored) {
		return stored
	}
	return filepath.Join(s.dataDir, filepath.FromSlash(stored))
}

// looksAbsolute answers "was this written as an absolute path", for any
// platform rather than only the one running now.
//
// filepath.IsAbs alone gets this wrong in both directions: on Windows it calls
// "/srv/coderoom-data/..." relative, and everywhere else it calls
// "D:\\lab\\coderoom-data\\..." relative. Either mistake ends with this
// machine's data directory glued onto the front of a path from another one.
func looksAbsolute(p string) bool {
	switch {
	case p == "":
		return false
	case filepath.IsAbs(p):
		return true
	case strings.HasPrefix(p, "/"), strings.HasPrefix(p, `\\`):
		return true // Unix root, or a UNC share
	default:
		return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
			((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z'))
	}
}

// ProblemDir is where a problem's test data lives.
func (s *Store) ProblemDir(problemID int64) string {
	return filepath.Join(s.dataDir, "problems", fmt.Sprint(problemID))
}

// SubmissionDir is where one student's code for one problem is archived. Every
// snapshot and final submission is kept, which is what makes the editing
// timeline (and the anti-plagiarism evidence trail) possible.
func (s *Store) SubmissionDir(examID int64, studentNo string, problemID int64) string {
	return filepath.Join(s.dataDir, "submissions",
		fmt.Sprint(examID), sanitize(studentNo), fmt.Sprint(problemID))
}

// sanitize makes a student-supplied identifier safe to use as a path element.
// Student numbers come from an untrusted client, so this is a security
// boundary, not a cosmetic one.
func sanitize(s string) string {
	if s == "" {
		return "_"
	}
	out := make([]rune, 0, len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			out = append(out, r)
		case r == '-', r == '_':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return string(out)
}

// LogAudit records a teacher-side action for after-the-fact review.
func (s *Store) LogAudit(ctx context.Context, actor, action, target string, payload map[string]any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = s.exec(ctx, `
		INSERT INTO audit_logs(actor, action, target, payload_json, created_at)
		VALUES(?,?,?,?,?)`, actor, action, target, string(b), NowMS())
	return err
}
