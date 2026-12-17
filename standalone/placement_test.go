package standalone

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

var errStop = errors.New("stopped here")

// stopAt makes the fixture's sink stop after a step, once.
func (f *sinkFixture) stopAt(step string) {
	f.sink.at = func(s string) error {
		if s != step {
			return nil
		}
		f.sink.at = nil
		return errStop
	}
}

// A placement stopped after any step, with the output then edited,
// replaced, moved or deleted while the host is down, is recovered: no
// second copy and no lost edit, except the one extra copy ADR 0032 item
// 11 accepts between the link and the staged file's removal.
func TestPlacementStoppedAtEachStep(t *testing.T) {
	const original, edit = "the publication", "an edited output"
	type outcome map[string]string // file name to content
	whole := outcome{"r.txt": original}
	linked := map[string]outcome{
		"nothing":       whole,
		"edit in place": {"r.txt": edit},
	}
	steps := map[string]map[string]outcome{
		stepStaged:   {"nothing": whole},
		stepIntended: {"nothing": whole},
		stepLinked:   linked,
		stepSynced:   linked,
		stepUnstaged: {
			"nothing": whole, "edit in place": {"r.txt": edit}, "replace": {"r.txt": edit},
			"move": {"moved.txt": original}, "delete": {},
		},
	}
	extra := map[string]outcome{
		// The extra copy: the replacement keeps its name.
		"replace": {"r.txt": edit, "r (" + sum(original)[:12] + ").txt": original},
		"move":    {"moved.txt": original, "r.txt": original},
		"delete":  {"r.txt": original},
	}
	act := map[string]func(t *testing.T, out string){
		"nothing": func(*testing.T, string) {},
		"edit in place": func(t *testing.T, out string) {
			f, err := os.OpenFile(filepath.Join(out, "r.txt"), os.O_WRONLY|os.O_TRUNC, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = f.WriteString(edit)
			_ = f.Close()
		},
		"replace": func(t *testing.T, out string) {
			writeFile(t, filepath.Join(out, ".new"), edit)
			if err := os.Rename(filepath.Join(out, ".new"), filepath.Join(out, "r.txt")); err != nil {
				t.Fatal(err)
			}
		},
		"move": func(t *testing.T, out string) {
			if err := os.Rename(filepath.Join(out, "r.txt"), filepath.Join(out, "moved.txt")); err != nil {
				t.Fatal(err)
			}
		},
		"delete": func(t *testing.T, out string) {
			if err := os.Remove(filepath.Join(out, "r.txt")); err != nil {
				t.Fatal(err)
			}
		},
	}
	check := func(t *testing.T, step, action string, want outcome) {
		f := newSinkFixture(t, original)
		out := filepath.Join(f.dir, "Outputs")
		f.stopAt(step)
		if err := f.run(context.Background(), artifact("r.txt", original)); !errors.Is(err, errStop) {
			t.Fatalf("the stop: %v", err)
		}
		act[action](t, out)
		if err := f.run(context.Background(), artifact("r.txt", original)); err != nil {
			t.Fatal(err)
		}
		f.mustHold(t, want)
	}
	for step, actions := range steps {
		for action, want := range actions {
			t.Run(step+"/"+action, func(t *testing.T) { check(t, step, action, want) })
		}
	}
	for _, step := range []string{stepLinked, stepSynced} {
		for action, want := range extra {
			t.Run(step+"/"+action, func(t *testing.T) { check(t, step, action, want) })
		}
	}
}

// mustHold checks Outputs' files and contents, and that nothing is staged.
func (f *sinkFixture) mustHold(t *testing.T, want map[string]string) {
	t.Helper()
	out := filepath.Join(f.dir, "Outputs")
	got := visible(t, out)
	if len(got) != len(want) {
		t.Fatalf("outputs = %v, want %v", got, want)
	}
	for name, content := range want {
		if !fileIs(filepath.Join(out, name), content)() {
			t.Fatalf("%s does not hold %q (outputs %v)", name, content, got)
		}
	}
	if left := f.left(t); len(left) != 0 {
		t.Fatalf("staged files left: %v", left)
	}
}

// An edit made through a link a power loss then took survives only in the
// staged file, and comes back: at its name, or at another if its own now
// holds something else, the publication's original bytes included.
func TestPlacementKeepsALostLinksEdit(t *testing.T) {
	digestName := "r (" + sum("original")[:12] + ").txt"
	for name, tc := range map[string]struct {
		now  string
		want map[string]string
	}{
		"name free":              {"", map[string]string{"r.txt": "edited"}},
		"name holds another":     {"other", map[string]string{"r.txt": "other", digestName: "edited"}},
		"name holds original":    {"original", map[string]string{"r.txt": "original", digestName: "edited"}},
		"name holds a same edit": {"edited", map[string]string{"r.txt": "edited"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSinkFixture(t, "original")
			target := filepath.Join(f.dir, "Outputs", "r.txt")
			f.stopAt(stepLinked)
			if err := f.run(context.Background(), artifact("r.txt", "original")); !errors.Is(err, errStop) {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("edited"), 0o600); err != nil { // in place: the same file
				t.Fatal(err)
			}
			if err := os.Remove(target); err != nil {
				t.Fatal(err)
			}
			if tc.now != "" {
				writeFile(t, target, tc.now)
			}
			if err := f.run(context.Background(), artifact("r.txt", "original")); err != nil {
				t.Fatal(err)
			}
			f.mustHold(t, tc.want)
		})
	}
}

// A recovered output never shares writes with one the operator moved.
func TestRecoveredOutputIsItsOwnFile(t *testing.T) {
	f := newSinkFixture(t, "original")
	out := filepath.Join(f.dir, "Outputs")
	f.stopAt(stepLinked)
	if err := f.run(context.Background(), artifact("r.txt", "original")); !errors.Is(err, errStop) {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(out, "r.txt"), filepath.Join(out, "moved.txt")); err != nil {
		t.Fatal(err)
	}
	if err := f.run(context.Background(), artifact("r.txt", "original")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "r.txt"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.mustHold(t, map[string]string{"r.txt": "changed", "moved.txt": "original"})
}

// Moving the whole Outputs folder away after the intent never makes an
// output that was not linked look placed.
func TestOutputsFolderMovedBeforeTheLink(t *testing.T) {
	f := newSinkFixture(t, "original")
	out := filepath.Join(f.dir, "Outputs")
	f.stopAt(stepIntended)
	if err := f.run(context.Background(), artifact("r.txt", "original")); !errors.Is(err, errStop) {
		t.Fatal(err)
	}
	if err := os.Rename(out, filepath.Join(f.dir, "Away")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := f.run(context.Background(), artifact("r.txt", "original")); err != nil {
		t.Fatal(err)
	}
	f.mustHold(t, map[string]string{"r.txt": "original"})
}

// However often the ledger's write fails, a publication has one staged
// file, streamed from the store once.
func TestFailedIntentsLeaveOneStagedFile(t *testing.T) {
	f := newSinkFixture(t, "original")
	f.sink.failWrite = func(*ledgerEntry) error { return errStop }
	staged := 0
	f.sink.at = func(s string) error {
		if s == stepStaged {
			staged++
		}
		return nil
	}
	for range 5 {
		if err := f.run(context.Background(), artifact("r.txt", "original")); !errors.Is(err, errStop) {
			t.Fatal(err)
		}
	}
	if left := f.left(t); len(left) != 1 || staged != 1 {
		t.Fatalf("%d stagings left %v", staged, left)
	}
	f.sink.failWrite = nil
	if err := f.run(context.Background(), artifact("r.txt", "original")); err != nil {
		t.Fatal(err)
	}
	f.mustHold(t, map[string]string{"r.txt": "original"})
}

// Start-up removes the staged files of runs with no pending entry, and no
// others: an entry that does not decode protects its own.
func TestReclaimStages(t *testing.T) {
	f := newSinkFixture(t)
	staging := filepath.Join(f.dir, "ledger", "staging")
	pending, broken, gone := ledgerName("pending"), ledgerName("broken"), ledgerName("gone")
	if err := f.sink.recordPending("pending", "pending"); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.dir, "ledger", "pending", broken), "not an entry")
	keep := []string{pending + "-0", pending + "-1" + stagePart, broken + "-3", "unrelated"}
	for _, n := range append([]string{gone + "-0", gone + "-12" + stagePart, tempPrefix + strings.Repeat("ab", tempRandomBytes)}, keep...) {
		writeFile(t, filepath.Join(staging, n), "x")
	}
	if err := f.sink.reclaimStages(); err != nil {
		t.Fatal(err)
	}
	left := f.left(t)
	slices.Sort(keep)
	slices.Sort(left)
	if !slices.Equal(left, keep) {
		t.Fatalf("left %v, want %v", left, keep)
	}
}

// slowStore streams one byte a read, calling onRead before each.
type slowStore struct {
	store.ArtifactOpener
	onRead func(n int)
}

func (s slowStore) OpenArtifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, io.ReadCloser, error) {
	m, rc, err := s.ArtifactOpener.OpenArtifact(ctx, instance, digest)
	if err != nil {
		return m, nil, err //nolint:wrapcheck // a test's pass-through
	}
	return m, &slowReader{rc, s.onRead, 0}, nil
}

type slowReader struct {
	io.ReadCloser
	onRead func(n int)
	n      int
}

func (r *slowReader) Read(b []byte) (int, error) {
	r.n++
	r.onRead(r.n)
	return r.ReadCloser.Read(b[:1]) //nolint:wrapcheck // a test's pass-through
}

// A copy stops between reads once its context ends, places nothing, and a
// later one completes it (issue #62).
func TestCopyStopsWithItsContext(t *testing.T) {
	content := strings.Repeat("x", 1000)
	f := newSinkFixture(t, content)
	op, _ := f.st.(store.ArtifactOpener)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reads := 0
	slow := slowStore{op, func(n int) {
		if reads = n; n == 10 {
			cancel()
		}
	}}
	run := &store.Run{ID: "a.x", Instance: "a.x"}
	if err := f.sink.placeAll(ctx, slow, "Outputs", run, []agent.ArtifactStatus{artifact("r.txt", content)}); !errors.Is(err, context.Canceled) {
		t.Fatalf("placeAll = %v", err)
	}
	if reads != 10 {
		t.Fatalf("%d reads after the context ended at the 10th", reads)
	}
	f.mustHold(t, nil)
	if err := f.run(context.Background(), artifact("r.txt", content)); err != nil {
		t.Fatal(err)
	}
	f.mustHold(t, map[string]string{"r.txt": content})
}

// slowHost is a workspace's store whose artifacts stream slowly.
type slowHost struct {
	store.Store
	slow slowStore
}

func (s slowHost) OpenArtifact(ctx context.Context, instance, digest string) (store.ArtifactMeta, io.ReadCloser, error) {
	return s.slow.OpenArtifact(ctx, instance, digest)
}

// A shutdown during the copy after an activation, or during the sweep's,
// ends the host without waiting for the copy, and the next open completes
// it once (issue #62).
func TestShutdownInterruptsACopy(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	input := strings.Repeat("long ", 200)
	out := filepath.Join(dir, "Reader Agent", "Outputs")
	ws := openWS(t, wsProgram(w), dir)
	fast := ws.h.st
	op, _ := fast.(store.ArtifactOpener)
	interrupted := func(path string, do func(ctx context.Context)) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		reads := 0
		ws.h.st = slowHost{fast, slowStore{op, func(n int) {
			if reads = n; n == 5 {
				cancel()
			}
		}}}
		do(ctx)
		if reads != 5 {
			t.Fatalf("%s: %d reads, stopped at the 5th", path, reads)
		}
		if got := visible(t, out); len(got) != 0 {
			t.Fatalf("%s: outputs %v after an interrupted copy", path, got)
		}
	}
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "a.txt"), input)
	interrupted("activation", func(ctx context.Context) {
		if _, err := ws.Run(ctx); err != nil {
			t.Fatal(err)
		}
	})
	interrupted("sweep", func(ctx context.Context) { ws.h.sink.sweep(ctx, ws.h) })
	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}
	openWS(t, wsProgram(w), dir)
	if got := visible(t, out); len(got) != 1 || !fileIs(filepath.Join(out, got[0]), strings.ToUpper(input))() {
		t.Fatalf("outputs after the next open: %v", got)
	}
}

// An entry an earlier attempt left is made durable before a staged file
// is removed on its word: its write may have failed at that sync.
func TestRecoveredEntryIsSyncedFirst(t *testing.T) {
	f := newSinkFixture(t, "original")
	writeFile(t, filepath.Join(f.dir, "Outputs", "r.txt"), "original")
	f.stopAt(stepIntended) // reused: the name holds the bytes
	if err := f.run(context.Background(), artifact("r.txt", "original")); !errors.Is(err, errStop) {
		t.Fatal(err)
	}
	var steps []string
	f.sink.at = func(s string) error {
		steps = append(steps, s)
		return nil
	}
	if err := f.run(context.Background(), artifact("r.txt", "original")); err != nil {
		t.Fatal(err)
	}
	if want := []string{stepRecovered, stepUnstaged}; !slices.Equal(steps, want) {
		t.Fatalf("steps = %v, want %v", steps, want)
	}
}

// A recovered copy whose name may not be durable is synced before it is
// linked: removing the staging folder's access makes that sync fail, and
// nothing is linked.
func TestRecoveredStageIsSyncedFirst(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens any folder")
	}
	f := newSinkFixture(t, "original")
	f.stopAt(stepIntended)
	if err := f.run(context.Background(), artifact("r.txt", "original")); !errors.Is(err, errStop) {
		t.Fatal(err)
	}
	staging := filepath.Join(f.dir, "ledger", "staging")
	if err := os.Chmod(staging, 0o300); err != nil { // searchable and writable, not openable
		t.Fatal(err)
	}
	err := f.run(context.Background(), artifact("r.txt", "original"))
	if cerr := os.Chmod(staging, 0o700); cerr != nil { //nolint:gosec // G302: a directory
		t.Fatal(cerr)
	}
	if err == nil {
		t.Fatal("placed without syncing the staged copy's name")
	}
	if got := visible(t, filepath.Join(f.dir, "Outputs")); len(got) != 0 {
		t.Fatalf("outputs = %v", got)
	}
	if err := f.run(context.Background(), artifact("r.txt", "original")); err != nil {
		t.Fatal(err)
	}
	f.mustHold(t, map[string]string{"r.txt": "original"})
}

// A pending entry from before outputs were staged, its intent a bare
// name, is finished: placed if the name holds the publication, copied if
// it does not, a missing staged file proving nothing.
func TestLegacyIntent(t *testing.T) {
	digestName := "r (" + sum("original")[:12] + ").txt"
	for name, tc := range map[string]struct {
		now  string
		want map[string]string
	}{
		"never linked":   {"", map[string]string{digestName: "original"}},
		"linked":         {"original", map[string]string{digestName: "original"}},
		"another's file": {"other", map[string]string{digestName: "other", "r.txt": "original"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSinkFixture(t, "original")
			entry := `{"intent":{"0":"` + digestName + `"},"run":"a.x","instance":"a.x"}`
			writeFile(t, filepath.Join(f.dir, "ledger", "pending", ledgerName("a.x")), entry)
			if tc.now != "" {
				writeFile(t, filepath.Join(f.dir, "Outputs", digestName), tc.now)
			}
			if err := f.run(context.Background(), artifact("r.txt", "original")); err != nil {
				t.Fatal(err)
			}
			f.mustHold(t, tc.want)
		})
	}
}
