package standalone

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/store/memstore"
)

func TestOutputName(t *testing.T) {
	long := strings.Repeat("é", 100) // 200 bytes
	for name, tc := range map[string]struct{ in, stem, ext string }{
		"plain":         {"report.csv", "report", ".csv"},
		"no extension":  {"README", "README", ""},
		"double":        {"archive.tar.gz", "archive.tar", ".gz"},
		"leading dot":   {".env", "_env", ""},
		"dot extension": {".report.csv", "_report", ".csv"},
		"long":          {long + ".pdf", long[:160], ".pdf"},
		"long ext":      {strings.Repeat("a", 170) + "." + strings.Repeat("x", 20), strings.Repeat("a", 160), ""},
	} {
		t.Run(name, func(t *testing.T) {
			stem, ext := outputName(tc.in)
			if stem != tc.stem || ext != tc.ext {
				t.Fatalf("outputName(%q) = %q, %q; want %q, %q", tc.in, stem, ext, tc.stem, tc.ext)
			}
			if !utf8.ValidString(stem) || len(stem+ext) > maxOutputName {
				t.Fatalf("%q is not a bounded UTF-8 name", stem+ext)
			}
		})
	}
	// The longest fallback fits a 255-byte component.
	stem, ext := outputName(strings.Repeat("b", 250) + ".ext")
	var last string
	for c := range outputCandidates(strings.Repeat("b", 250)+".ext", strings.Repeat("f", 64)) {
		last = c
	}
	if last != fmt.Sprintf("%s (ffffffffffff-999999)%s", stem, ext) || len(last) >= 200 {
		t.Fatalf("last candidate %q (%d bytes)", last, len(last))
	}
}

// sinkFixture is an Outputs folder over a memory store holding the given
// contents as artifacts linked to instance "a.x".
type sinkFixture struct {
	sink *outputSink
	st   store.Store
	dir  string
}

func newSinkFixture(t *testing.T, contents ...string) *sinkFixture {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "Outputs"), 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	st := memstore.New()
	ctx := context.Background()
	own, err := st.Claim(ctx, "a.x", "test", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	ops := make([]store.Op, 0, len(contents)+1)
	for _, c := range contents {
		ops = append(ops, store.PutArtifactOp(store.Artifact{Digest: sum(c), MediaType: "text/plain", Content: []byte(c)}))
	}
	if err := st.Commit(ctx, own.Fence(), append(ops, store.ReleaseOp())); err != nil {
		t.Fatal(err)
	}
	sink := &outputSink{w: w, link: rootLink, logger: slog.New(slog.DiscardHandler), ledger: "ledger"}
	for _, d := range []string{sink.ledger, sink.pendingDir(), sink.copiedDir(), sink.stagingDir()} {
		if err := ensureDir(w, d); err != nil {
			t.Fatal(err)
		}
	}
	return &sinkFixture{sink: sink, st: st, dir: dir}
}

// run places arts as one run's publications, as a copy of that run does.
func (f *sinkFixture) run(ctx context.Context, arts ...agent.ArtifactStatus) error {
	op, _ := f.st.(store.ArtifactOpener)
	return f.sink.placeAll(ctx, op, "Outputs", &store.Run{ID: "a.x", Instance: "a.x"}, arts)
}

func artifact(name, content string) agent.ArtifactStatus {
	return agent.ArtifactStatus{Name: name, Digest: sum(content), Size: int64(len(content))}
}

// left lists the staged files.
func (f *sinkFixture) left(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.dir, "ledger", "staging"))
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// A name taken by other bytes falls back to the digest name, then to the
// counter; a name holding the same bytes counts as copied.
func TestOutputCollisions(t *testing.T) {
	short := sum("mine")[:12]
	for name, tc := range map[string]struct {
		publication string
		occupied    []string
		want        string
	}{
		"free":           {"a.csv", nil, "a.csv"},
		"taken":          {"a.csv", []string{"a.csv"}, "a (" + short + ").csv"},
		"no extension":   {"README", []string{"README"}, "README (" + short + ")"},
		"double":         {"archive.tar.gz", []string{"archive.tar.gz"}, "archive.tar (" + short + ").gz"},
		"digest taken":   {"b.csv", []string{"b.csv", "b (" + short + ").csv"}, "b (" + short + "-2).csv"},
		"counter taken":  {"c.csv", []string{"c.csv", "c (" + short + ").csv", "c (" + short + "-2).csv"}, "c (" + short + "-3).csv"},
		"leading dot":    {".hidden", nil, "_hidden"},
		"same bytes too": {"d.csv", nil, "d.csv"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSinkFixture(t, "mine")
			out := func(n string) string { return filepath.Join(f.dir, "Outputs", n) }
			for _, o := range tc.occupied {
				writeFile(t, out(o), "other bytes")
			}
			if name == "same bytes too" {
				writeFile(t, out("d.csv"), "mine")
			}
			if err := f.run(context.Background(), artifact(tc.publication, "mine")); err != nil {
				t.Fatal(err)
			}
			if !fileIs(out(tc.want), "mine")() {
				t.Fatalf("%s does not hold the publication", tc.want)
			}
			for _, o := range tc.occupied {
				if !fileIs(out(o), "other bytes")() {
					t.Fatalf("%s was replaced", o)
				}
			}
			if left := f.left(t); len(left) != 0 {
				t.Fatalf("staged files left: %v", left)
			}
		})
	}
}

func visibleAndHidden(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var tmp []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) {
			tmp = append(tmp, e.Name())
		}
	}
	return strings.Join(tmp, ", ")
}

// 1024 publications whose long names all truncate alike all land, each in
// its own file.
func TestOutputManyLongNames(t *testing.T) {
	contents := make([]string, 1024)
	for i := range contents {
		contents[i] = fmt.Sprintf("content %d", i)
	}
	f := newSinkFixture(t, contents...)
	long := strings.Repeat("n", 300) + ".txt"
	arts := make([]agent.ArtifactStatus, 0, len(contents))
	for _, c := range contents {
		arts = append(arts, artifact(long, c))
	}
	if err := f.run(context.Background(), arts...); err != nil {
		t.Fatal(err)
	}
	if n := len(visible(t, filepath.Join(f.dir, "Outputs"))); n != len(contents) {
		t.Fatalf("%d files for %d publications", n, len(contents))
	}
}

// A volume without hard links is refused, naming the folder.
func TestProbeLinks(t *testing.T) {
	dir := t.TempDir()
	w, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()
	for _, d := range []string{"staging", "out"} {
		if err := w.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := probeLinks(w, "staging", "out", rootLink); err != nil {
		t.Fatalf("a volume with links: %v", err)
	}
	refuse := func(*os.Root, string, string) error { return errors.New("operation not supported") }
	if err := probeLinks(w, "staging", "out", refuse); err == nil || !strings.Contains(err.Error(), "cannot take hard links") {
		t.Fatalf("probe = %v", err)
	}
	for _, d := range []string{"staging", "out"} {
		if left := visibleAndHidden(t, filepath.Join(dir, d)); left != "" {
			t.Fatalf("probe files left: %s", left)
		}
	}
}

// A copy whose artifact cannot be read leaves no copied entry and no
// visible partial file; the run stays pending for the next poll.
func TestOutputFailedCopyStaysPending(t *testing.T) {
	w := newWSAgent()
	dir := t.TempDir()
	writeWSConfig(t, dir, wsConfig(map[string]any{"intake": folder("reader")}))
	ws := openWS(t, wsProgram(w), dir)
	stop := runWS(t, ws)
	writeFile(t, filepath.Join(dir, "Reader Agent", "Inbox", "a.txt"), "first")
	out := filepath.Join(dir, "Reader Agent", "Outputs")
	eventually(t, "the output", fileIs(filepath.Join(out, "out.txt"), "FIRST"))
	stop()
	run := "intake.sha256-" + sum("first")
	sink := ws.h.sink
	if err := os.Remove(filepath.Join(out, "out.txt")); err != nil {
		t.Fatal(err)
	}
	if err := sink.w.Remove(filepath.ToSlash(filepath.Join(sink.copiedDir(), ledgerName(run)))); err != nil {
		t.Fatal(err)
	}
	if err := sink.recordPending(run, run); err != nil {
		t.Fatal(err)
	}
	failing := ws.h.st
	ws.h.st = noOpener{failing}
	sink.sweep(context.Background(), ws.h)
	ws.h.st = failing
	if done, _ := sink.copied(run); done || len(visible(t, out)) != 0 {
		t.Fatalf("a failed copy: copied %v, outputs %v", done, visible(t, out))
	}
	sink.sweep(context.Background(), ws.h)
	if done, _ := sink.copied(run); !done || !fileIs(filepath.Join(out, "out.txt"), "FIRST")() {
		t.Fatal("the retried copy did not land")
	}
}

// noOpener hides a store's store.ArtifactOpener.
type noOpener struct{ store.Store }
