package pgstore_test

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"sort"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // test-only driver

	"github.com/SnapdragonPartners/maestro-agents/store/pgstore"
)

// The Postgres tests run against a real server and skip unless
// MAESTRO_AGENTS_POSTGRES_DSN is set to a URL-form DSN for a role that may
// create databases (CI uses a service container). Each run creates its own
// databases and drops them afterwards. Locally, for example:
//
//	docker run -d --name maestro-agents-pg -e POSTGRES_PASSWORD=agents -p 127.0.0.1:55433:5432 postgres:17
//	MAESTRO_AGENTS_POSTGRES_DSN='postgres://postgres:agents@127.0.0.1:55433/postgres?sslmode=disable' make test

var (
	adminDSN string
	// mainDB holds the migrated database the conformance suite runs on.
	mainDB *sql.DB
)

func TestMain(m *testing.M) {
	adminDSN = os.Getenv("MAESTRO_AGENTS_POSTGRES_DSN")
	if adminDSN == "" {
		// CI sets MAESTRO_AGENTS_POSTGRES_REQUIRED so a broken service
		// config fails instead of silently skipping every Postgres test.
		if os.Getenv("MAESTRO_AGENTS_POSTGRES_REQUIRED") != "" {
			fmt.Fprintln(os.Stderr, "pgstore tests: MAESTRO_AGENTS_POSTGRES_REQUIRED is set but MAESTRO_AGENTS_POSTGRES_DSN is empty")
			os.Exit(1)
		}
		os.Exit(m.Run())
	}
	dsn, drop, err := createDatabase("pgstore_test_main", "")
	if err != nil {
		fmt.Fprintln(os.Stderr, "pgstore tests:", err)
		os.Exit(1)
	}
	mainDB, err = sql.Open("pgx", dsn)
	if err == nil {
		err = applyMigrations(mainDB)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "pgstore tests: migrate:", err)
		drop()
		os.Exit(1)
	}
	code := m.Run()
	_ = mainDB.Close()
	drop()
	os.Exit(code)
}

// needDB skips a test that needs Postgres when no server is configured.
func needDB(t testing.TB) {
	t.Helper()
	if adminDSN == "" {
		t.Skip("MAESTRO_AGENTS_POSTGRES_DSN is not set")
	}
}

// createDatabase creates a fresh, uniquely named database (with the given
// CREATE DATABASE options) and returns its DSN and a func that drops it.
func createDatabase(prefix, options string) (string, func(), error) {
	admin, err := sql.Open("pgx", adminDSN)
	if err != nil {
		return "", nil, err
	}
	name := fmt.Sprintf("%s_%d_%d", prefix, os.Getpid(), time.Now().UnixNano())
	if _, err = admin.Exec("CREATE DATABASE " + name + " " + options); err != nil {
		_ = admin.Close()
		return "", nil, err
	}
	u, err := url.Parse(adminDSN)
	if err != nil {
		_ = admin.Close()
		return "", nil, err
	}
	u.Path = "/" + name
	drop := func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)")
		_ = admin.Close()
	}
	return u.String(), drop, nil
}

// freshDB returns a new, empty database, dropped when the test ends.
func freshDB(t testing.TB, options string) *sql.DB {
	t.Helper()
	dsn, drop, err := createDatabase("pgstore_test", options)
	if err != nil {
		t.Fatalf("create database: %v", err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		drop()
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
		drop()
	})
	return db
}

// migrationFiles returns the migration file names matching pattern, in
// order.
func migrationFiles(t testing.TB, pattern string) []string {
	t.Helper()
	names, err := fs.Glob(pgstore.Migrations(), pattern)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(names)
	return names
}

// applyMigrations applies every up migration in order, as a host's
// migration tool would.
func applyMigrations(db *sql.DB) error {
	ups, err := fs.Glob(pgstore.Migrations(), "*.up.sql")
	if err != nil {
		return err
	}
	sort.Strings(ups)
	for _, name := range ups {
		if err := applyFile(db, name); err != nil {
			return err
		}
	}
	return nil
}

func applyFile(db *sql.DB, name string) error {
	body, err := fs.ReadFile(pgstore.Migrations(), name)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(context.Background(), string(body)); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// truncate empties every table of the store's schema but schema_version.
func truncate(t testing.TB, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`TRUNCATE maestro_agents.instances, maestro_agents.runs, maestro_agents.cancel_requests,
		maestro_agents.triggers, maestro_agents.checkpoints, maestro_agents.entries, maestro_agents.artifacts,
		maestro_agents.artifact_links, maestro_agents.objects, maestro_agents.events,
		maestro_agents.artifact_pins, maestro_agents.blob_tombstones`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

func readFS(name string) ([]byte, error) { return fs.ReadFile(pgstore.Migrations(), name) }
