package pgstore

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
)

// SchemaVersion is the maestro_agents schema version this release requires.
// A release that raises it must open its release notes with "Database
// migration required" (ADR 0024, item 8). A test keeps it equal to the
// highest migration file number.
const SchemaVersion = 2

// SchemaVersion returns [SchemaVersion], the schema version the store
// requires ([New] has checked the database is at it or newer). The wire
// form's health route reports it as schema_version (ADR 0026).
func (*Store) SchemaVersion() int { return SchemaVersion }

//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrations returns the versioned schema migrations, named in
// golang-migrate's format (000001_init.up.sql / .down.sql). Apply them with
// your own migration tool; the package never runs DDL. Each up file records
// its version in maestro_agents.schema_version as its last statement.
func Migrations() fs.FS {
	sub, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		// The embed pattern guarantees the directory exists.
		panic(fmt.Sprintf("pgstore: embedded migrations: %v", err))
	}
	return sub
}

// SchemaError means the database's maestro_agents schema is missing or
// older than SchemaVersion. The store serves nothing until the migrations
// are applied.
type SchemaError struct {
	// Cause is the underlying database error, when there is one.
	Cause error
	// Required is SchemaVersion.
	Required int
	// Found is the version the database reports; 0 when the schema is
	// missing, -1 when unknown (a table or column disappeared at runtime).
	Found int
}

// Error implements error.
func (e *SchemaError) Error() string {
	found := fmt.Sprintf("found v%d", e.Found)
	switch e.Found {
	case 0:
		found = "found none"
	case -1:
		found = "a maestro_agents table or column is missing"
	}
	return fmt.Sprintf("pgstore: schema v%d required, %s; apply the files from pgstore.Migrations() with your migration tool", e.Required, found)
}

// Unwrap returns the underlying database error.
func (e *SchemaError) Unwrap() error { return e.Cause }

// CheckSchema reports whether db has the maestro_agents schema at
// SchemaVersion or newer, in a UTF8 database. It returns *SchemaError when
// the schema is missing or older, an error naming the encoding for a
// database that is not UTF8, and the database error when the check itself
// fails. Use it in readiness probes and integration tests.
func CheckSchema(ctx context.Context, db *sql.DB) error {
	var enc string
	if err := db.QueryRowContext(ctx, `SELECT current_setting('server_encoding')`).Scan(&enc); err != nil {
		return fmt.Errorf("pgstore: checking the database encoding: %w", err)
	}
	if enc != "UTF8" {
		return fmt.Errorf("pgstore: the database encoding is %s; the store requires a UTF8 database", enc)
	}
	var v sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT max(version) FROM maestro_agents.schema_version`).Scan(&v)
	if err != nil {
		if isSchemaMissing(err) {
			return &SchemaError{Required: SchemaVersion, Found: 0, Cause: err}
		}
		return fmt.Errorf("pgstore: checking the schema version: %w", err)
	}
	if !v.Valid || v.Int64 < SchemaVersion {
		return &SchemaError{Required: SchemaVersion, Found: int(v.Int64)}
	}
	return nil
}

// sqlState is implemented by pgx's *pgconn.PgError and lib/pq's *pq.Error,
// so the package recognizes SQLSTATEs without importing a driver.
type sqlState interface{ SQLState() string }

// isSchemaMissing reports an undefined table, column or schema.
func isSchemaMissing(err error) bool {
	var s sqlState
	if !errors.As(err, &s) {
		return false
	}
	switch s.SQLState() {
	case "42P01", "42703", "3F000": // undefined_table, undefined_column, invalid_schema_name
		return true
	}
	return false
}

// dbErr wraps a database error: a missing table or column becomes a
// *SchemaError, and nothing else is classified, so store.IsDefinite calls
// it indeterminate.
func dbErr(what string, err error) error {
	if isSchemaMissing(err) {
		err = &SchemaError{Required: SchemaVersion, Found: -1, Cause: err}
	}
	return fmt.Errorf("pgstore: %s: %w", what, err)
}
