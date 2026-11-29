package pgstore_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/internal/storecore"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/pgstore"
)

const lease = time.Minute

// newStore returns a store over the emptied main database, with the
// database's clock.
func newStore(t testing.TB, opts ...pgstore.Option) *pgstore.Store {
	t.Helper()
	needDB(t)
	truncate(t, mainDB)
	s, err := pgstore.New(context.Background(), mainDB, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

// owned creates a runnable run on instance and claims it.
func owned(t testing.TB, s *pgstore.Store, instance string) (store.Fence, string) {
	t.Helper()
	ctx := context.Background()
	run := "run-" + instance
	if _, _, err := s.CreateRun(ctx, store.Run{ID: run, Instance: instance, AgentType: "a", TriggerID: "t-" + instance}); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	own, err := s.Claim(ctx, instance, "owner", lease)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	return own.Fence(), run
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func wantDefinite(t testing.TB, err, target error) {
	t.Helper()
	if !errors.Is(err, target) || !store.IsDefinite(err) {
		t.Fatalf("error = %v; want definite %v", err, target)
	}
}

// Two instances cross-write the same objects in opposite operation order:
// the sorted lock phase means no deadlock, so every outcome is success or
// an object conflict (ADR 0027).
func TestObjectsOppositeOrder(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	fa, _ := owned(t, s, "inst-a")
	fb, _ := owned(t, s, "inst-b")
	write := func(f store.Fence, keys []string) error {
		for range 40 {
			var ops []store.Op
			for _, k := range keys {
				obj, _, err := s.Object(ctx, "shared", k)
				if err != nil {
					return err
				}
				ops = append(ops, store.PutObjectJSON("shared", k, obj.Version, json.RawMessage(`1`)))
			}
			err := s.Commit(ctx, f, ops)
			var c *store.ConflictError
			if err != nil && !(errors.As(err, &c) && c.IsObjectConflict()) {
				return err
			}
		}
		return nil
	}
	errs := make(chan error, 2)
	go func() { errs <- write(fa, []string{"x", "y", "z"}) }()
	go func() { errs <- write(fb, []string{"z", "y", "x"}) }()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
}

// Two instances store the same two new artifacts in opposite operation
// order: the sorted insert phase means neither deadlocks nor fails, and
// each instance is linked to both.
func TestArtifactsOppositeOrder(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	fa, _ := owned(t, s, "inst-a")
	fb, _ := owned(t, s, "inst-b")
	for i := range 30 {
		a, b := []byte(fmt.Sprintf("a-%d", i)), []byte(fmt.Sprintf("b-%d", i))
		opA := store.PutArtifactOp(store.Artifact{Digest: digestOf(a), MediaType: "text/plain", Content: a})
		opB := store.PutArtifactOp(store.Artifact{Digest: digestOf(b), MediaType: "text/plain", Content: b})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() { defer wg.Done(); errs[0] = s.Commit(ctx, fa, []store.Op{opA, opB}) }()
		go func() { defer wg.Done(); errs[1] = s.Commit(ctx, fb, []store.Op{opB, opA}) }()
		wg.Wait()
		for j, err := range errs {
			if err != nil {
				t.Fatalf("round %d, commit %d: %v", i, j, err)
			}
		}
		for _, inst := range []string{"inst-a", "inst-b"} {
			for _, content := range [][]byte{a, b} {
				_, got, err := s.Artifact(ctx, inst, digestOf(content))
				if err != nil || !bytes.Equal(got, content) {
					t.Fatalf("Artifact(%s, %s) = %q, %v", inst, content, got, err)
				}
			}
		}
	}
}

// Concurrent creators of one absent key: one wins, every other conflicts
// with the winner's version as current.
func TestAbsentKeyCreators(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const n = 8
	fences := make([]store.Fence, n)
	for i := range n {
		fences[i], _ = owned(t, s, fmt.Sprintf("inst-%d", i))
	}
	for round := range 10 {
		key := fmt.Sprintf("k-%d", round)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = s.Commit(ctx, fences[i], []store.Op{store.PutObjectJSON("shared", key, 0, json.RawMessage(`1`))})
			}()
		}
		wg.Wait()
		won := 0
		for _, err := range errs {
			var c *store.ConflictError
			switch {
			case err == nil:
				won++
			case errors.As(err, &c) && c.IsObjectConflict() && c.Current == 1:
			default:
				t.Fatalf("round %d: %v; want success or a conflict at version 1", round, err)
			}
		}
		if won != 1 {
			t.Fatalf("round %d: %d creators won; want 1", round, won)
		}
	}
}

// Concurrent CreateRun on one instance with different triggers creates
// exactly one run; the others find the instance busy.
func TestCreateRunSameInstance(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const n = 8
	errs := make([]error, n)
	created := make([]bool, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, created[i], errs[i] = s.CreateRun(ctx, store.Run{
				ID: fmt.Sprintf("run-%d", i), Instance: "inst", AgentType: "a", TriggerID: fmt.Sprintf("t-%d", i),
			})
		}()
	}
	wg.Wait()
	count := 0
	for i, err := range errs {
		switch {
		case err == nil && created[i]:
			count++
		case errors.Is(err, store.ErrInstanceBusy) && store.IsDefinite(err):
		default:
			t.Fatalf("CreateRun %d = created %v, %v", i, created[i], err)
		}
	}
	if count != 1 {
		t.Fatalf("%d runs created; want 1", count)
	}
}

// Concurrent CreateRun of one run ID on different instances creates it
// once; the others are told the ID is in use, a definite ErrInvalid.
func TestCreateRunSameIDAcrossInstances(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	const n = 8
	for round := range 5 {
		id := fmt.Sprintf("shared-run-%d", round)
		errs := make([]error, n)
		created := make([]bool, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, created[i], errs[i] = s.CreateRun(ctx, store.Run{
					ID: id, Instance: fmt.Sprintf("inst-%d-%d", round, i), AgentType: "a", TriggerID: "t",
				})
			}()
		}
		wg.Wait()
		count := 0
		for i, err := range errs {
			switch {
			case err == nil && created[i]:
				count++
			case errors.Is(err, store.ErrInvalid) && store.IsDefinite(err):
			default:
				t.Fatalf("round %d, CreateRun %d = created %v, %v", round, i, created[i], err)
			}
		}
		if count != 1 {
			t.Fatalf("round %d: %d runs created; want 1", round, count)
		}
	}
}

// Overlapping telemetry batches in opposite orders neither deadlock nor
// fail, and each identity is stored once.
func TestEventsOppositeOrder(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	for round := range 10 {
		run := fmt.Sprintf("run-%d", round)
		var forward []store.Event
		for i := 1; i <= 50; i++ {
			forward = append(forward, store.Event{Run: run, Seq: uint64(i), Kind: "k", At: time.Now()})
		}
		backward := slices.Clone(forward)
		slices.Reverse(backward)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() { defer wg.Done(); errs[0] = s.AppendEvents(ctx, forward) }()
		go func() { defer wg.Done(); errs[1] = s.AppendEvents(ctx, backward) }()
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("round %d: %v", round, err)
			}
		}
		got, err := s.Events(ctx, run, 0)
		if err != nil || len(got) != 50 {
			t.Fatalf("round %d: Events = %d, %v; want 50", round, len(got), err)
		}
	}
}

// Raw JSON round-trips byte for byte: the schema uses json, not jsonb,
// which would reorder keys, drop duplicates and whitespace.
func TestJSONExact(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	odd := json.RawMessage(`{ "b": 1,  "a": [1, 2], "a": "dup" }`)
	if _, _, err := s.CreateRun(ctx, store.Run{ID: "r", Instance: "i", AgentType: "a", TriggerID: "t", Trigger: odd, Consumed: odd}); err != nil {
		t.Fatal(err)
	}
	own, err := s.Claim(ctx, "i", "o", lease)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Commit(ctx, own.Fence(), []store.Op{
		store.PutObjectJSON("ns", "k", 0, odd),
		store.AppendEntryOp(store.Entry{Run: "r", Seq: 1, Kind: "k", Payload: odd}),
		store.PutCheckpointOp(store.Checkpoint{Instance: "i", Seq: 1, Scope: store.Scope{Kind: store.ScopeRun, ID: "r"}, State: odd}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EnqueueTrigger(ctx, store.Trigger{Instance: "i", ID: "q", Payload: odd}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendEvents(ctx, []store.Event{{Run: "r", Seq: 1, Kind: "k", Payload: odd}}); err != nil {
		t.Fatal(err)
	}
	run, _ := s.Run(ctx, "r")
	obj, _, _ := s.Object(ctx, "ns", "k")
	ens, _ := s.Entries(ctx, "r", 0)
	cp, _, _ := s.LatestCheckpoint(ctx, "i")
	trs, _ := s.Triggers(ctx, "i")
	evs, _ := s.Events(ctx, "r", 0)
	for name, got := range map[string]json.RawMessage{
		"trigger": run.Trigger, "consumed": run.Consumed, "object": obj.JSON, "entry": ens[0].Payload,
		"checkpoint": cp.State, "queued trigger": trs[0].Payload, "event": evs[0].Payload,
	} {
		if !bytes.Equal(got, odd) {
			t.Errorf("%s read back as %s; want %s", name, got, odd)
		}
	}
}

// What Postgres cannot hold is refused as a definite ErrInvalid, and
// lookups of it answer without asking the database.
func TestLimits(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	f, run := owned(t, s, "inst")
	_, err := s.Claim(ctx, "inst\x00", "o", lease)
	wantDefinite(t, err, store.ErrInvalid)
	_, err = s.Claim(ctx, "other", "o\x00", lease)
	wantDefinite(t, err, store.ErrInvalid)
	for _, op := range []store.Op{
		store.PutObjectJSON("ns", "k\x00", 0, json.RawMessage(`1`)),
		store.PutObjectJSON("ns", strings.Repeat("k", pgstore.MaxIdentifierBytes+1), 0, json.RawMessage(`1`)),
		store.AppendEntryOp(store.Entry{Run: run, Seq: 1, Kind: "k\x00"}),
		store.AppendEntryOp(store.Entry{Run: run, Seq: math.MaxInt64 + 1, Kind: "k"}),
		store.UpdateRunOp(store.RunUpdate{Run: run, ExpectVersion: 1, Status: store.StatusRunnable, Reason: store.Reason{Code: "a\x00"}}),
		store.PutArtifactOp(store.Artifact{Digest: digestOf([]byte("x")), MediaType: "text/\x00", Content: []byte("x")}),
	} {
		wantDefinite(t, s.Commit(ctx, f, []store.Op{op}), store.ErrInvalid)
	}
	// The longest identifier is held.
	long := strings.Repeat("k", pgstore.MaxIdentifierBytes)
	if err = s.Commit(ctx, f, []store.Op{store.PutObjectJSON(long, long, 0, json.RawMessage(`1`))}); err != nil {
		t.Fatalf("longest identifier: %v", err)
	}
	_, err = s.EnqueueTrigger(ctx, store.Trigger{Instance: "inst", ID: "t", Kind: "a\x00"})
	wantDefinite(t, err, store.ErrInvalid)
	err = s.AppendEvents(ctx, []store.Event{{Run: run, Seq: math.MaxInt64 + 1}})
	wantDefinite(t, err, store.ErrInvalid)
	if err = s.RemoveTrigger(ctx, "inst", "t\x00"); err != nil {
		t.Fatalf("RemoveTrigger of an ID never queued: %v", err)
	}
	_, err = s.Checkpoint(ctx, "inst", math.MaxUint64)
	wantDefinite(t, err, store.ErrNotFound)
	if got, err := s.Entries(ctx, run, math.MaxUint64); err != nil || len(got) != 0 {
		t.Fatalf("Entries after the largest sequence = %v, %v", got, err)
	}
}

// Keys and instances order by bytes, as strings.Compare, and a prefix
// matches bytes, even part of a multibyte character.
func TestByteOrder(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	f, _ := owned(t, s, "inst")
	keys := []string{"z", "é", "B", "a", "ÿ", "à", "Z"}
	var ops []store.Op
	for _, k := range keys {
		ops = append(ops, store.PutObjectBytes("ns", k, 0, []byte{}))
	}
	if err := s.Commit(ctx, f, ops); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListObjects(ctx, "ns", "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range list {
		got = append(got, o.Key)
	}
	want := slices.Clone(keys)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("ListObjects order = %q; want %q", got, want)
	}
	part, err := s.ListObjects(ctx, "ns", "\xc3")
	if err != nil || len(part) != 2 {
		t.Fatalf(`ListObjects with prefix "\xc3" = %v, %v; want é and ÿ`, part, err)
	}
	// An empty byte value reads back empty, not null.
	obj, ok, err := s.Object(ctx, "ns", "a")
	if err != nil || !ok || obj.Bytes == nil || len(obj.Bytes) != 0 || obj.JSON != nil {
		t.Fatalf("empty byte object = %+v, %v, %v", obj, ok, err)
	}
	for _, inst := range []string{"é", "b", "Z", "a"} {
		if _, _, err = s.CreateRun(ctx, store.Run{ID: "run-" + inst, Instance: inst, AgentType: "a", TriggerID: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	claimable, err := s.Claimable(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var insts []string
	for _, c := range claimable {
		insts = append(insts, c.Instance)
	}
	if !slices.Equal(insts, []string{"Z", "a", "b", "é"}) {
		t.Fatalf("Claimable order = %q", insts)
	}
}

// The database clock: a claim's lease and AsOf come from it.
func TestDatabaseClock(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	before := time.Now()
	own, err := s.Claim(ctx, "inst", "o", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if d := own.AsOf.Sub(before); d < -time.Minute || d > time.Minute {
		t.Fatalf("AsOf %v is far from the local clock %v", own.AsOf, before)
	}
	if !own.LeaseExpiry.Equal(own.AsOf.Add(time.Hour)) {
		t.Fatalf("lease expiry %v; want AsOf + 1h = %v", own.LeaseExpiry, own.AsOf.Add(time.Hour))
	}
	read, err := s.Ownership(ctx, "inst")
	if err != nil || !read.Live(read.AsOf) || !read.LeaseExpiry.Equal(own.LeaseExpiry) {
		t.Fatalf("Ownership = %+v, %v", read, err)
	}
}

// Close makes the store unusable and leaves the caller's *sql.DB open.
func TestClose(t *testing.T) {
	s := newStore(t)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := s.Run(context.Background(), "r")
	if !errors.Is(err, store.ErrUnusable) {
		t.Fatalf("Run after Close = %v; want ErrUnusable", err)
	}
	if err := mainDB.Ping(); err != nil {
		t.Fatalf("the *sql.DB was closed: %v", err)
	}
}

// WithLockTimeout bounds a lock wait; the failure is indeterminate.
func TestLockTimeout(t *testing.T) {
	s := newStore(t, pgstore.WithLockTimeout(100*time.Millisecond))
	ctx := context.Background()
	if _, err := s.Claim(ctx, "inst", "o", lease); err != nil {
		t.Fatal(err)
	}
	tx, err := mainDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.Exec(`SELECT 1 FROM maestro_agents.instances WHERE instance = 'inst' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = s.Claim(ctx, "inst", "p", lease)
	if err == nil || store.IsDefinite(err) {
		t.Fatalf("Claim behind a held lock = %v; want an indeterminate error", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("Claim waited %v", time.Since(start))
	}
}

// A heartbeat that lands while Ownership reads never pairs the old lease
// expiry with a later clock reading, which would show a live lease as
// expired (ADR 0024, item 7). The test clock heartbeats when Ownership
// reads it, just after the old lease's end; the ownership returned must
// still be live by its own AsOf. (With the database clock, the record and
// the clock are one statement.)
func TestOwnershipHeartbeatBetweenReads(t *testing.T) {
	needDB(t)
	truncate(t, mainDB)
	ctx := context.Background()
	var (
		mu    sync.Mutex
		now   = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		armed func()
	)
	clock := func() time.Time {
		mu.Lock()
		hook := armed
		armed = nil
		mu.Unlock()
		if hook != nil {
			hook()
		}
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	s, err := pgstore.New(ctx, mainDB, pgstore.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	own, err := s.Claim(ctx, "inst", "o", lease)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	armed = func() {
		mu.Lock()
		now = now.Add(lease + time.Second) // just past the old lease
		mu.Unlock()
		if _, _, hbErr := s.Heartbeat(ctx, own.Fence(), lease); hbErr != nil {
			t.Errorf("Heartbeat: %v", hbErr)
		}
	}
	mu.Unlock()
	read, err := s.Ownership(ctx, "inst")
	if err != nil {
		t.Fatal(err)
	}
	if !read.Live(read.AsOf) {
		t.Fatalf("Ownership = %+v: expired by its own AsOf though a heartbeat kept the lease live", read)
	}
}

// The Runs page sizes (ADR 0024, item 7) equal the memory and file
// stores': a zero limit is the default page and a larger limit is capped,
// each with more set when runs follow, in both orders and under a status
// filter; a page that holds the last run says none follow.
func TestRunsPageSizes(t *testing.T) {
	if pgstore.DefaultRunsLimit != storecore.DefaultRunsLimit || pgstore.MaxRunsLimit != storecore.MaxRunsLimit {
		t.Fatalf("page sizes %d/%d, the memory and file stores' %d/%d",
			pgstore.DefaultRunsLimit, pgstore.MaxRunsLimit, storecore.DefaultRunsLimit, storecore.MaxRunsLimit)
	}
	s := newStore(t)
	ctx := context.Background()
	const inst = "inst"
	total := pgstore.MaxRunsLimit + 1
	// Terminal runs straight into the table: the store would take a claim
	// and a commit for each.
	if _, err := mainDB.ExecContext(ctx, `
		INSERT INTO maestro_agents.runs (id, instance, agent_type, agent_version, trigger_id, trigger_kind,
			status, reason_code, reason_budget, trigger, version, created_at, updated_at)
		SELECT 'r-' || lpad(n::text, 4, '0'), $1, 'a', '', 't-' || n, 'k', 'succeeded', '', '', '{}', 2,
			timestamptz '2026-01-01' + n * interval '1 second', timestamptz '2026-01-01' + n * interval '1 second'
		FROM generate_series(1, $2::int) AS n`, inst, total); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		q        store.RunQuery
		want     int
		wantMore bool
		first    string
	}{
		{store.RunQuery{}, pgstore.DefaultRunsLimit, true, "r-0001"},
		{store.RunQuery{Newest: true}, pgstore.DefaultRunsLimit, true, fmt.Sprintf("r-%04d", total)},
		{store.RunQuery{Limit: pgstore.MaxRunsLimit + 1}, pgstore.MaxRunsLimit, true, "r-0001"},
		{store.RunQuery{Limit: 1 << 30, Newest: true}, pgstore.MaxRunsLimit, true, fmt.Sprintf("r-%04d", total)},
		{store.RunQuery{Limit: 1 << 30, Status: []store.Status{store.StatusSucceeded}}, pgstore.MaxRunsLimit, true, "r-0001"},
		{store.RunQuery{Limit: 1 << 30, After: "r-0001"}, pgstore.MaxRunsLimit, false, "r-0002"},
		{store.RunQuery{Status: []store.Status{store.StatusFailed}}, 0, false, ""},
	} {
		page, more, err := s.Runs(ctx, inst, c.q)
		if err != nil || len(page) != c.want || more != c.wantMore {
			t.Fatalf("Runs(%+v) = %d runs, more %v, %v; want %d, more %v", c.q, len(page), more, err, c.want, c.wantMore)
		}
		if len(page) > 0 && page[0].ID != c.first {
			t.Fatalf("Runs(%+v) starts at %s, want %s", c.q, page[0].ID, c.first)
		}
	}
}
