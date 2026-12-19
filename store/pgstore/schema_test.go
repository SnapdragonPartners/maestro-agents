package pgstore_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore"
	"github.com/SnapdragonPartners/maestro-agents/store/storehttp"
)

var migrationName = regexp.MustCompile(`^(\d{6})_[a-z0-9_]+\.(up|down)\.sql$`)

// SchemaVersion equals the highest migration number, and every migration
// has an up and a down file in golang-migrate's naming (ADR 0024, item 8).
// This needs no database.
func TestMigrationFiles(t *testing.T) {
	all := migrationFiles(t, "*")
	ups := map[int]bool{}
	downs := map[int]bool{}
	highest := 0
	for _, name := range all {
		m := migrationName.FindStringSubmatch(name)
		if m == nil {
			t.Fatalf("migration %q is not in golang-migrate's naming", name)
		}
		n, _ := strconv.Atoi(m[1])
		if m[2] == "up" {
			ups[n] = true
		} else {
			downs[n] = true
		}
		highest = max(highest, n)
	}
	if highest != pgstore.SchemaVersion {
		t.Fatalf("highest migration is %d, SchemaVersion is %d", highest, pgstore.SchemaVersion)
	}
	for n := 1; n <= highest; n++ {
		if !ups[n] || !downs[n] {
			t.Fatalf("migration %d: up %v, down %v; want both", n, ups[n], downs[n])
		}
	}
	// Each up file records its version as its last statement.
	for _, name := range migrationFiles(t, "*.up.sql") {
		body := readMigration(t, name)
		n, _ := strconv.Atoi(name[:6])
		want := "INSERT INTO maestro_agents.schema_version (version) VALUES (" + strconv.Itoa(n) + ");"
		if !strings.HasSuffix(strings.TrimSpace(body), want) {
			t.Fatalf("%s does not end by recording version %d", name, n)
		}
	}
}

func readMigration(t testing.TB, name string) string {
	t.Helper()
	b, err := readFS(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The constructor and CheckSchema refuse a missing or older schema with
// *SchemaError, and accept the current or a newer one.
func TestCheckSchema(t *testing.T) {
	needDB(t)
	ctx := context.Background()
	db := freshDB(t, "")
	var se *pgstore.SchemaError
	if err := pgstore.CheckSchema(ctx, db); !errors.As(err, &se) || se.Found != 0 || se.Required != pgstore.SchemaVersion {
		t.Fatalf("CheckSchema on an empty database = %v; want *SchemaError found 0", err)
	}
	if _, err := pgstore.New(ctx, db); !errors.As(err, &se) {
		t.Fatalf("New on an empty database = %v; want *SchemaError", err)
	}
	if err := applyMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := pgstore.CheckSchema(ctx, db); err != nil {
		t.Fatalf("CheckSchema after the migrations: %v", err)
	}
	if _, err := pgstore.New(ctx, db); err != nil {
		t.Fatalf("New after the migrations: %v", err)
	}
	// A newer schema is accepted.
	if _, err := db.Exec(`INSERT INTO maestro_agents.schema_version (version) VALUES ($1)`, pgstore.SchemaVersion+1); err != nil {
		t.Fatal(err)
	}
	if err := pgstore.CheckSchema(ctx, db); err != nil {
		t.Fatalf("CheckSchema on a newer schema: %v", err)
	}
	// An older one is refused.
	if _, err := db.Exec(`DELETE FROM maestro_agents.schema_version`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO maestro_agents.schema_version (version) VALUES ($1)`, pgstore.SchemaVersion-1); err != nil {
		t.Fatal(err)
	}
	if err := pgstore.CheckSchema(ctx, db); !errors.As(err, &se) || se.Found != pgstore.SchemaVersion-1 {
		t.Fatalf("CheckSchema on an older schema = %v; want *SchemaError", err)
	}
	if _, err := pgstore.New(ctx, nil); err == nil {
		t.Fatal("New(nil) succeeded")
	}
}

// A table that disappears at runtime is reported as *SchemaError, found
// -1, and is not a definite error.
func TestSchemaVanished(t *testing.T) {
	needDB(t)
	ctx := context.Background()
	db := freshDB(t, "")
	if err := applyMigrations(db); err != nil {
		t.Fatal(err)
	}
	s, err := pgstore.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`DROP TABLE maestro_agents.objects`); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Object(ctx, "ns", "k")
	var se *pgstore.SchemaError
	if !errors.As(err, &se) || se.Found != -1 {
		t.Fatalf("Object after the table vanished = %v; want *SchemaError found -1", err)
	}
}

// The migrations round-trip: up, down, up again.
func TestMigrationsRoundTrip(t *testing.T) {
	needDB(t)
	db := freshDB(t, "")
	if err := applyMigrations(db); err != nil {
		t.Fatal(err)
	}
	downs := migrationFiles(t, "*.down.sql")
	for i := len(downs) - 1; i >= 0; i-- {
		if err := applyFile(db, downs[i]); err != nil {
			t.Fatal(err)
		}
	}
	var se *pgstore.SchemaError
	if err := pgstore.CheckSchema(context.Background(), db); !errors.As(err, &se) || se.Found != 0 {
		t.Fatalf("CheckSchema after the downs = %v; want missing", err)
	}
	if err := applyMigrations(db); err != nil {
		t.Fatalf("up after down: %v", err)
	}
	if err := pgstore.CheckSchema(context.Background(), db); err != nil {
		t.Fatal(err)
	}
}

// Migration 000003's down refuses while a cancel request has the cause
// expired, or a request closure is unfinished, and runs once neither
// remains (ADR 0034, item 7).
func TestExpiredCauseDownGuard(t *testing.T) {
	needDB(t)
	down := ""
	for _, f := range migrationFiles(t, "*.down.sql") {
		if strings.Contains(f, "000003_") {
			down = f
		}
	}
	if down == "" {
		t.Fatal("no 000003 down migration")
	}
	for name, setup := range map[string]func(t *testing.T, s *pgstore.Store){
		"expired cancel request": func(t *testing.T, s *pgstore.Store) {
			t.Helper()
			if _, _, err := s.CreateRun(context.Background(), store.Run{ID: "r1", Instance: "i1", AgentType: "a", TriggerID: "t1", TriggerKind: "k"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.RequestCancel(context.Background(), "r1", store.CancelExpired); err != nil {
				t.Fatal(err)
			}
		},
		"unfinished closure": func(t *testing.T, s *pgstore.Store) {
			t.Helper()
			if _, _, err := s.CreateRun(context.Background(), store.Run{ID: "c1", Instance: "i1", AgentType: "maestro-agents.request-closed", TriggerID: "r0.1.0", TriggerKind: "maestro-agents.request-closed"}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			db := freshDB(t, "")
			if err := applyMigrations(db); err != nil {
				t.Fatal(err)
			}
			s, err := pgstore.New(context.Background(), db)
			if err != nil {
				t.Fatal(err)
			}
			setup(t, s)
			if err := applyFile(db, down); err == nil || !strings.Contains(err.Error(), "cannot be reverted") {
				t.Fatalf("down = %v; want refused", err)
			}
			if err := pgstore.CheckSchema(context.Background(), db); err != nil {
				t.Fatalf("schema after the refused down: %v", err)
			}
		})
	}
	t.Run("none", func(t *testing.T) {
		db := freshDB(t, "")
		if err := applyMigrations(db); err != nil {
			t.Fatal(err)
		}
		if err := applyFile(db, down); err != nil {
			t.Fatal(err)
		}
	})
}

// A database that is not UTF8 is refused, naming its encoding.
func TestNonUTF8Database(t *testing.T) {
	needDB(t)
	db := freshDB(t, "TEMPLATE template0 ENCODING 'SQL_ASCII' LC_COLLATE 'C' LC_CTYPE 'C'")
	if err := applyMigrations(db); err != nil {
		t.Fatal(err)
	}
	err := pgstore.CheckSchema(context.Background(), db)
	if err == nil || !strings.Contains(err.Error(), "SQL_ASCII") {
		t.Fatalf("CheckSchema on a SQL_ASCII database = %v; want an error naming the encoding", err)
	}
}

// The store reports the schema version it requires, so the wire form's
// health route serves it as schema_version (ADR 0026).
func TestSchemaVersionOverTheWire(t *testing.T) {
	if got := (*pgstore.Store)(nil).SchemaVersion(); got != pgstore.SchemaVersion {
		t.Fatalf("SchemaVersion() = %d, want %d", got, pgstore.SchemaVersion)
	}
	needDB(t)
	s, err := pgstore.New(context.Background(), mainDB)
	if err != nil {
		t.Fatal(err)
	}
	h, err := storehttp.NewHandler(s, storehttp.HandlerOptions{Authorizer: storehttp.AllowAll{}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	c, err := storehttp.NewClient(srv.URL, storehttp.ClientOptions{})
	if err != nil {
		t.Fatal(err)
	}
	health, err := c.Health(context.Background())
	if err != nil || health.Store != "ok" || health.SchemaVersion == nil || *health.SchemaVersion != pgstore.SchemaVersion {
		t.Fatalf("Health = %+v, %v; want schema_version %d", health, err, pgstore.SchemaVersion)
	}
}

// A database at schema v1 is refused until migration 000002 is applied,
// which keeps v1's artifacts, content in their rows, readable (ADR 0028).
func TestUpgradeFromV1(t *testing.T) {
	needDB(t)
	ctx := context.Background()
	db := freshDB(t, "")
	if err := applyFile(db, "000001_init.up.sql"); err != nil {
		t.Fatal(err)
	}
	var se *pgstore.SchemaError
	if _, err := pgstore.New(ctx, db); !errors.As(err, &se) || se.Found != 1 || se.Required != pgstore.SchemaVersion {
		t.Fatalf("New on a v1 database = %v; want *SchemaError found 1, required %d", err, pgstore.SchemaVersion)
	}
	digest := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" // the empty content
	if _, err := db.Exec(`INSERT INTO maestro_agents.artifacts (digest, media_type, size, content) VALUES ($1, 'text/plain', 0, '')`, digest); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO maestro_agents.artifact_links (instance, digest) VALUES ('inst-1', $1)`, digest); err != nil {
		t.Fatal(err)
	}
	if err := applyFile(db, "000002_artifact_blobs.up.sql"); err != nil {
		t.Fatalf("migrating a v1 database with artifacts: %v", err)
	}
	// A v2 database with a cancel request keeps it through 000003.
	if _, err := db.Exec(`INSERT INTO maestro_agents.runs (id, instance, agent_type, agent_version, trigger_id, trigger_kind, status, reason_code, reason_budget, version, created_at, updated_at)
		VALUES ('r1', 'inst-1', 'a', '', 't1', 'k', 'runnable', '', '', 1, now(), now())`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO maestro_agents.cancel_requests (run, cause, requested_at) VALUES ('r1', 'operator', now())`); err != nil {
		t.Fatal(err)
	}
	if err := applyFile(db, "000003_expired_cause.up.sql"); err != nil {
		t.Fatalf("migrating a v2 database with a cancel request: %v", err)
	}
	s, err := pgstore.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	meta, content, err := s.Artifact(ctx, "inst-1", digest)
	if err != nil || meta.Size != 0 || content == nil || len(content) != 0 {
		t.Fatalf("v1 artifact after the upgrade = %+v, %q, %v", meta, content, err)
	}
	// The schema keeps content in exactly one place.
	if _, err := db.Exec(`INSERT INTO maestro_agents.artifacts (digest, media_type, size) VALUES ($1, 'text/plain', 0)`, strings.Repeat("a", 64)); err == nil {
		t.Fatal("an artifact with neither content nor blob key was accepted")
	}
}
