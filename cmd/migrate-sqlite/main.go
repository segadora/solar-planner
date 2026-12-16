// Command migrate-sqlite copies an installation's SQLite databases (solar.db
// and the recorder's raw.db) into the PostgreSQL database, once, when moving
// from SQLite to PostgreSQL:
//
//	docker compose stop web recorder   # nothing may write the files
//	docker run --rm -v "$PWD/data:/data:ro" -e DATABASE_URL='postgres://...' \
//	    <image> migrate-sqlite -db /data/solar.db -raw /data/raw.db
//
// The target gets the current schema first (the same migrations the app
// applies) and has to be empty: the copy refuses to merge into a database the
// app already wrote to, unless -truncate empties it first. Everything is
// copied in one transaction, so a failed run leaves the target as it was.
// Tables and columns are matched by name; a column the SQLite file lacks gets
// its default, one Postgres lacks is reported and skipped.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log"
	"math"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	_ "modernc.org/sqlite"

	"solar-planner/internal/db"
)

func main() {
	log.SetFlags(0)
	mainPath := flag.String("db", "", "solar.db, the main SQLite database (required)")
	rawPath := flag.String("raw", "", "raw.db, the recorder's SQLite database (optional)")
	truncate := flag.Bool("truncate", false, "empty the Postgres tables first instead of refusing a database with rows")
	flag.Parse()
	if *mainPath == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(context.Background(), db.DSN(), *mainPath, *rawPath, *truncate); err != nil {
		log.Fatalf("migrate-sqlite: %v", err)
	}
}

func run(ctx context.Context, dsn, mainPath, rawPath string, truncate bool) error {
	// The schema, by the app's own migrations.
	d, err := db.Open(dsn)
	if err != nil {
		return err
	}
	_ = d.Close()

	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	target, err := targetTables(ctx, conn)
	if err != nil {
		return err
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	names := make([]string, 0, len(target))
	for name := range target {
		names = append(names, name)
	}
	slices.Sort(names)
	if truncate {
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = pgx.Identifier{n}.Sanitize()
		}
		if _, err := tx.Exec(ctx, `TRUNCATE `+strings.Join(quoted, ", ")+` RESTART IDENTITY`); err != nil {
			return err
		}
	} else {
		for _, n := range names {
			var has bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+pgx.Identifier{n}.Sanitize()+`)`).Scan(&has); err != nil {
				return err
			}
			if has {
				return fmt.Errorf("table %s already has rows: the target must be empty (or run with -truncate)", n)
			}
		}
	}

	copied := map[string]bool{}
	for _, src := range []string{mainPath, rawPath} {
		if src == "" {
			continue
		}
		if err := copyFile(ctx, tx, src, target, copied); err != nil {
			return fmt.Errorf("%s: %w", src, err)
		}
	}
	for _, n := range names {
		if !copied[n] {
			log.Printf("%-20s not in the SQLite files, left empty", n)
		}
	}
	// Identity columns continue after the copied ids.
	for _, n := range names {
		if !slices.Contains(target[n].names(), "id") || target[n].col("id").identity == "" {
			continue
		}
		q := fmt.Sprintf(`SELECT setval(pg_get_serial_sequence('%s', 'id'), COALESCE((SELECT MAX(id) FROM %s), 0) + 1, false)`,
			n, pgx.Identifier{n}.Sanitize())
		if _, err := tx.Exec(ctx, q); err != nil {
			return fmt.Errorf("%s: reset the id sequence: %w", n, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	log.Print("done; run ANALYZE on the database before the first heavy use")
	return nil
}

type column struct {
	name     string
	typ      string // information_schema data_type
	identity string // "" unless an identity column
}

type table []column

func (t table) names() []string {
	out := make([]string, len(t))
	for i, c := range t {
		out[i] = c.name
	}
	return out
}

func (t table) col(name string) column {
	for _, c := range t {
		if c.name == name {
			return c
		}
	}
	return column{}
}

func targetTables(ctx context.Context, conn *pgx.Conn) (map[string]table, error) {
	rows, err := conn.Query(ctx, `SELECT c.table_name, c.column_name, c.data_type, COALESCE(c.identity_generation, '')
		FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE c.table_schema = current_schema() AND t.table_type = 'BASE TABLE' AND c.table_name <> 'schema_migrations'
		ORDER BY c.table_name, c.ordinal_position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]table{}
	for rows.Next() {
		var tbl string
		var c column
		if err := rows.Scan(&tbl, &c.name, &c.typ, &c.identity); err != nil {
			return nil, err
		}
		out[tbl] = append(out[tbl], c)
	}
	return out, rows.Err()
}

func copyFile(ctx context.Context, tx pgx.Tx, path string, target map[string]table, copied map[string]bool) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	// Read-only, but not immutable: a WAL next to the file is read too.
	src, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	if err := src.PingContext(ctx); err != nil {
		return err
	}
	tables, err := sqliteTables(ctx, src)
	if err != nil {
		return err
	}
	for _, name := range tables {
		dst, ok := target[name]
		if !ok {
			log.Printf("%-20s only in %s, skipped", name, path)
			continue
		}
		if copied[name] {
			return fmt.Errorf("table %s is in both SQLite files", name)
		}
		n, err := copyTable(ctx, tx, src, name, dst)
		if err != nil {
			return fmt.Errorf("table %s: %w", name, err)
		}
		copied[name] = true
		log.Printf("%-20s %d rows", name, n)
	}
	return nil
}

func sqliteTables(ctx context.Context, src *sql.DB) ([]string, error) {
	rows, err := src.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func copyTable(ctx context.Context, tx pgx.Tx, src *sql.DB, name string, dst table) (int64, error) {
	rows, err := src.QueryContext(ctx, `SELECT * FROM "`+name+`" LIMIT 0`)
	if err != nil {
		return 0, err
	}
	srcCols, err := rows.Columns()
	_ = rows.Close()
	if err != nil {
		return 0, err
	}
	var cols []column
	for _, c := range srcCols {
		dc := dst.col(c)
		if dc.name == "" {
			log.Printf("%-20s column %s has no counterpart in Postgres, skipped", name, c)
			continue
		}
		cols = append(cols, dc)
	}
	// SQLite's implicit rowid is mode_history's id now; keeping it keeps the
	// tie-break order of its spans.
	selects := make([]string, len(cols))
	for i, c := range cols {
		selects[i] = `"` + c.name + `"`
	}
	if dst.col("id").name != "" && !slices.Contains(srcCols, "id") {
		cols = append(cols, dst.col("id"))
		selects = append(selects, "rowid")
	}
	if len(cols) == 0 {
		return 0, nil
	}
	rows, err = src.QueryContext(ctx, `SELECT `+strings.Join(selects, ", ")+` FROM "`+name+`"`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.name
	}
	source := &rowSource{rows: rows, cols: cols, table: name}
	n, err := tx.CopyFrom(ctx, pgx.Identifier{name}, names, source)
	if err != nil {
		return n, err
	}
	return n, source.err
}

// rowSource feeds the SQLite rows to COPY, converted to the Postgres column
// types (SQLite's column types are only affinities).
type rowSource struct {
	rows  *sql.Rows
	cols  []column
	table string
	vals  []any
	err   error
}

func (r *rowSource) Next() bool {
	if r.err != nil || !r.rows.Next() {
		if r.err == nil {
			r.err = r.rows.Err()
		}
		return false
	}
	raw := make([]any, len(r.cols))
	ptrs := make([]any, len(raw))
	for i := range raw {
		ptrs[i] = &raw[i]
	}
	if err := r.rows.Scan(ptrs...); err != nil {
		r.err = err
		return false
	}
	r.vals = make([]any, len(raw))
	for i, v := range raw {
		c, err := convert(v, r.cols[i].typ)
		if err != nil {
			r.err = fmt.Errorf("column %s: %w", r.cols[i].name, err)
			return false
		}
		r.vals[i] = c
	}
	// A minute row above 60 s of coverage (an old writer's) is capped, as
	// the recorder's own upgrade did.
	if r.table == "minute" {
		for i, c := range r.cols {
			if n, ok := r.vals[i].(int64); c.name == "n" && ok && n > 60 {
				r.vals[i] = int64(60)
			}
		}
	}
	return true
}

func (r *rowSource) Values() ([]any, error) { return r.vals, r.err }
func (r *rowSource) Err() error             { return r.err }

func convert(v any, typ string) (any, error) {
	if v == nil {
		return nil, nil
	}
	switch typ {
	case "bigint", "integer", "smallint":
		switch x := v.(type) {
		case int64:
			return x, nil
		case float64:
			if x != math.Trunc(x) {
				return nil, fmt.Errorf("%v is not an integer", x)
			}
			return int64(x), nil
		case bool:
			if x {
				return int64(1), nil
			}
			return int64(0), nil
		case string:
			return strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		case []byte:
			return strconv.ParseInt(strings.TrimSpace(string(x)), 10, 64)
		case time.Time:
			return x.Unix(), nil
		}
	case "double precision", "real", "numeric":
		switch x := v.(type) {
		case int64:
			return float64(x), nil
		case float64:
			return x, nil
		case string:
			return strconv.ParseFloat(strings.TrimSpace(x), 64)
		case []byte:
			return strconv.ParseFloat(strings.TrimSpace(string(x)), 64)
		}
	case "text":
		switch x := v.(type) {
		case string:
			return x, nil
		case []byte:
			return string(x), nil
		case int64:
			return strconv.FormatInt(x, 10), nil
		case float64:
			return strconv.FormatFloat(x, 'g', -1, 64), nil
		case time.Time:
			return x.Format(time.RFC3339Nano), nil
		}
	case "bytea":
		switch x := v.(type) {
		case []byte:
			return x, nil
		case string:
			return []byte(x), nil
		}
	default:
		return nil, fmt.Errorf("unsupported Postgres type %s", typ)
	}
	return nil, fmt.Errorf("can't store %T in a %s column", v, typ)
}
