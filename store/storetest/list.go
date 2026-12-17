package storetest

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

// testRunsByPrefix checks store.RunLister, for a store that is one (ADR
// 0032, item 19): the runs of every instance with a prefix, and no other's,
// paged as one instance's are.
func testRunsByPrefix(t testing.TB, h Harness) {
	s, clk := open(t, h, nil)
	l, ok := s.(store.RunLister)
	if !ok {
		t.Skip("store is not a store.RunLister")
	}
	ctx := context.Background()
	if page, more, err := l.RunsByPrefix(ctx, "a.", nil, store.RunQuery{}); err != nil || more || len(page) != 0 {
		t.Fatalf("RunsByPrefix of an empty store = %v, %v, %v", page, more, err)
	}
	// Two runs share a creation time across instances, and "a-b.", "ab."
	// and "A." are other agents' instances.
	for _, r := range []struct {
		inst, id string
		status   store.Status
		tie      bool
	}{
		{inst: "a.one", id: "a.one", status: store.StatusSucceeded},
		{inst: "a.two", id: "a.two", status: store.StatusFailed},
		{inst: "a.one", id: "a.one.x", status: store.StatusSucceeded, tie: true},
		{inst: "a-b.one", id: "a-b.one", status: store.StatusSucceeded},
		{inst: "ab.one", id: "ab.one", status: store.StatusSucceeded},
		{inst: "A.one", id: "A.one", status: store.StatusSucceeded},
		{inst: "a.Three", id: "a.Three", status: store.StatusRunnable},
	} {
		if !r.tie {
			clk.Advance(time.Second)
		}
		createRun(t, s, r.inst, r.id, "t-"+r.id)
		if r.status != store.StatusRunnable {
			finish(t, s, r.inst, r.id, r.status)
		}
	}
	list := func(types []string, q store.RunQuery) []string {
		t.Helper()
		var ids []string
		for {
			page, more, err := l.RunsByPrefix(ctx, "a.", types, q)
			if err != nil {
				t.Fatalf("RunsByPrefix(%v, %+v): %v", types, q, err)
			}
			if more && len(page) == 0 || q.Limit > 0 && len(page) > q.Limit {
				t.Fatalf("RunsByPrefix(%+v) = %d runs, more %v", q, len(page), more)
			}
			for i := range page {
				ids = append(ids, page[i].ID)
			}
			if !more {
				return ids
			}
			q.After = page[len(page)-1].ID
		}
	}
	oldest := []string{"a.one", "a.one.x", "a.two", "a.Three"}
	newest := slices.Clone(oldest)
	slices.Reverse(newest)
	for _, limit := range []int{0, 1, 3, 4, 1 << 30} {
		if got := list(nil, store.RunQuery{Limit: limit}); !slices.Equal(got, oldest) {
			t.Fatalf("oldest first, limit %d = %v", limit, got)
		}
		if got := list(nil, store.RunQuery{Limit: limit, Newest: true}); !slices.Equal(got, newest) {
			t.Fatalf("newest first, limit %d = %v", limit, got)
		}
	}
	// The cursor need not match the filters.
	if got := list(nil, store.RunQuery{Newest: true, After: "a.two", Status: []store.Status{store.StatusSucceeded}}); !slices.Equal(got, []string{"a.one.x", "a.one"}) {
		t.Fatalf("succeeded after a.two = %v", got)
	}
	typ := getRun(t, s, "a.one").AgentType
	if got := list([]string{"no-such-type", typ}, store.RunQuery{Limit: 1}); !slices.Equal(got, oldest) {
		t.Fatalf("of its type = %v", got)
	}
	if got := list([]string{"no-such-type"}, store.RunQuery{}); len(got) != 0 {
		t.Fatalf("of another type = %v", got)
	}
	// A run made between two pages is not in a newest-first continuation.
	finish(t, s, "a.Three", "a.Three", store.StatusSucceeded)
	clk.Advance(time.Second)
	createRun(t, s, "a.new", "a.new", "t-new")
	if got := list(nil, store.RunQuery{Newest: true, After: "a.Three"}); !slices.Equal(got, newest[1:]) {
		t.Fatalf("the second page after a new run = %v", got)
	}

	for name, c := range map[string]struct {
		want   error
		prefix string
		q      store.RunQuery
	}{
		"empty prefix":  {store.ErrInvalid, "", store.RunQuery{}},
		"bad limit":     {store.ErrInvalid, "a.", store.RunQuery{Limit: -1}},
		"bad status":    {store.ErrInvalid, "a.", store.RunQuery{Status: []store.Status{"running"}}},
		"another agent": {store.ErrInvalid, "a.", store.RunQuery{After: "ab.one"}},
		"unknown run":   {store.ErrNotFound, "a.", store.RunQuery{After: "a.none"}},
	} {
		if _, _, err := l.RunsByPrefix(ctx, c.prefix, nil, c.q); !errors.Is(err, c.want) {
			t.Errorf("%s = %v, want %v", name, err, c.want)
		}
	}

	ids, err := l.RunIDs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(ids)
	want := []string{"A.one", "a-b.one", "a.Three", "a.new", "a.one", "a.one.x", "a.two", "ab.one"}
	if !slices.Equal(ids, want) {
		t.Fatalf("RunIDs = %v, want %v", ids, want)
	}
}

// testScanEntries checks store.RecordScanner, for a store that is one: the
// entries Entries returns, one at a time, with writes and cancellation able
// to happen between them.
func testScanEntries(t testing.TB, h Harness) {
	e := setup(t, h)
	sc, ok := e.s.(store.RecordScanner)
	if !ok {
		t.Skip("store is not a store.RecordScanner")
	}
	ctx := context.Background()
	for n := uint64(1); n <= 4; n++ {
		commit(t, e.s, e.own.Fence(), store.AppendEntryOp(entry(n, "turn")))
	}
	scan := func(after uint64) []store.Entry {
		t.Helper()
		var got []store.Entry
		if err := sc.ScanEntries(ctx, runID, after, func(en store.Entry) error {
			got = append(got, en)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, after := range []uint64{0, 2, 4} {
		// What was committed, not only what Entries returns: a store may
		// build either on the other.
		got := scan(after)
		if len(got) != int(4-after) {
			t.Fatalf("ScanEntries after %d = %d entries, want %d", after, len(got), 4-after)
		}
		for i := range got {
			en, want := got[i], entry(after+uint64(i)+1, "turn")
			if en.Run != want.Run || en.Seq != want.Seq || en.Step != want.Step || en.Kind != want.Kind || !bytes.Equal(en.Payload, want.Payload) || en.At.IsZero() {
				t.Fatalf("ScanEntries after %d: entry %d = %+v, want %+v with its commit time", after, i, en, want)
			}
		}
		if want := entries(t, e.s, runID, after); len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Fatalf("ScanEntries after %d = %+v, Entries = %+v", after, got, want)
		}
	}
	// A write completes in the middle of a scan.
	next := uint64(5)
	if err := sc.ScanEntries(ctx, runID, 2, func(store.Entry) error {
		commit(t, e.s, e.own.Fence(), store.AppendEntryOp(entry(next, "turn")))
		next++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stop := errors.New("stop")
	if err := sc.ScanEntries(ctx, runID, 0, func(store.Entry) error { return stop }); !errors.Is(err, stop) {
		t.Fatalf("fn's error = %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	seen := 0
	err := sc.ScanEntries(cctx, runID, 0, func(store.Entry) error { seen++; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || seen != 1 {
		t.Fatalf("a cancelled scan = %v after %d entries", err, seen)
	}
}
