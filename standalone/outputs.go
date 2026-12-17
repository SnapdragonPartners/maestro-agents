package standalone

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"iter"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// The Outputs copy's name rule (ADR 0032, item 11).
const (
	maxOutputName   = 180
	maxOutputExt    = 16
	maxOutputStem   = 160
	outputHexPrefix = 12
	maxOutputSuffix = 999999
)

// outputSink copies each terminal run's publications into its agent's
// Outputs folder (ADR 0032, item 11), keeping a ledger of the runs still
// to copy and those copied, under the store's identity.
type outputSink struct {
	w *os.Root
	// outputs maps an agent's name to its Outputs folder under w.
	outputs map[string]string
	link    func(r *os.Root, oldname, newname string) error
	logger  *slog.Logger
	// beforeCreate runs after a pending entry is written, before its
	// run is created: tests pause there.
	beforeCreate func()
	// failWrite, set by tests, fails a pending entry's write.
	failWrite func(e *ledgerEntry) error
	// at, set by tests, stops a placement after a step.
	at func(step string) error
	// ledger is the ledger's folder under w; pending, copied and staging
	// are in it.
	ledger string
}

// ledgerEntry is a ledger record: the run and its instance.
type ledgerEntry struct {
	// Placed maps a publication's index in the run's record order to the
	// file name it was placed at, for a copy that failed part way: a
	// retry keeps each placed publication where it is (ADR 0032, item
	// 11).
	Placed map[int]string `json:"placed,omitempty"`
	// Intent maps a publication's index to where it is about to be
	// placed, recorded before it is (placing).
	Intent   map[int]outputIntent `json:"intent,omitempty"`
	Run      string               `json:"run"`
	Instance string               `json:"instance"`
}

// maxLedgerBytes bounds a ledger entry, written and read: a run's at most
// agent.MaxPublished publications, each name at most 200 bytes, escaped
// at most twofold (HTML escaping off), in two maps, with room to spare.
const maxLedgerBytes = 4 << 20

// encodeEntry encodes a ledger entry within maxLedgerBytes.
func encodeEntry(e *ledgerEntry) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(e); err != nil {
		return nil, fmt.Errorf("encode a ledger entry: %w", err)
	}
	if buf.Len() > maxLedgerBytes {
		return nil, fmt.Errorf("run %s's ledger entry is %d bytes, over %d", e.Run, buf.Len(), maxLedgerBytes)
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

// readEntry reads a ledger entry: a regular file, within
// maxLedgerBytes, decoding to the run's entry, its names plain file
// names. A missing entry is fs.ErrNotExist; anything else is an error.
func (o *outputSink) readEntry(dir, run string) (ledgerEntry, error) {
	f, err := openInRoot(o.w, path.Join(dir, ledgerName(run)))
	if err != nil {
		return ledgerEntry{}, err //nolint:wrapcheck // fs.ErrNotExist is the caller's to test
	}
	data, err := readLimited(f, maxLedgerBytes)
	_ = f.Close()
	var e ledgerEntry
	if err != nil || json.Unmarshal(data, &e) != nil || e.Run != run {
		return ledgerEntry{}, fmt.Errorf("the outputs ledger's entry for run %s does not decode", run)
	}
	bad := func(i int, name string) bool {
		return i < 0 || name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\")
	}
	for i, name := range e.Placed {
		if bad(i, name) {
			return ledgerEntry{}, fmt.Errorf("the outputs ledger's entry for run %s names %q", run, name)
		}
	}
	for i, in := range e.Intent {
		if bad(i, in.Name) {
			return ledgerEntry{}, fmt.Errorf("the outputs ledger's entry for run %s names %q", run, in.Name)
		}
	}
	return e, nil
}

// ledgerName is a run's ledger file name: a run ID may hold uppercase
// letters, which a case-insensitive volume would fold together.
func ledgerName(run string) string {
	sum := sha256.Sum256([]byte(run))
	return hex.EncodeToString(sum[:])
}

func (o *outputSink) pendingDir() string { return path.Join(o.ledger, "pending") }
func (o *outputSink) copiedDir() string  { return path.Join(o.ledger, "copied") }

// copied reports whether the run is recorded as copied: by a regular file
// holding this run's entry, its directory synced before it is trusted
// (atomicWrite may have failed at that sync), so a marker a crash could
// still lose never ends the run's copy. Anything else at the marker's
// name is an error, and the run stays pending.
func (o *outputSink) copied(run string) (bool, error) {
	_, err := o.readEntry(o.copiedDir(), run)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := syncDir(o.w, o.copiedDir()); err != nil {
		return false, err
	}
	return true, nil
}

// recordPending records a run about to be created as pending, unless it
// is already copied. The caller holds the instance's lock, so a sweep
// never deletes the entry before its run exists.
func (o *outputSink) recordPending(run, instance string) error {
	done, err := o.copied(run)
	if err != nil || done {
		return err
	}
	e, err := o.readEntry(o.pendingDir(), run)
	switch {
	case err == nil && e.Instance == instance:
		// Already pending: kept, with its record of placements, once its
		// directory is synced so it is durable before the run exists.
		if serr := syncDir(o.w, o.pendingDir()); serr != nil {
			return serr
		}
	case err == nil:
		return fmt.Errorf("the outputs ledger's entry for run %s names another instance", run)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	default:
		if err := o.writePending(&ledgerEntry{Run: run, Instance: instance}); err != nil {
			return err
		}
	}
	if o.beforeCreate != nil {
		o.beforeCreate()
	}
	return nil
}

// writePending writes a run's pending entry.
func (o *outputSink) writePending(e *ledgerEntry) error {
	if o.failWrite != nil {
		if err := o.failWrite(e); err != nil {
			return err
		}
	}
	data, err := encodeEntry(e)
	if err != nil {
		return err
	}
	if err := atomicWrite(o.w, o.pendingDir(), ledgerName(e.Run), data); err != nil {
		return fmt.Errorf("record run %s's outputs: %w", e.Run, err)
	}
	return nil
}

// pendingEntry reads a run's pending entry, or starts one, refusing an
// entry that names another instance than the run's.
func (o *outputSink) pendingEntry(run *store.Run) (ledgerEntry, error) {
	entry, err := o.readEntry(o.pendingDir(), run.ID)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		entry = ledgerEntry{Run: run.ID, Instance: run.Instance}
	case err != nil:
		return ledgerEntry{}, err
	case entry.Instance != run.Instance:
		return ledgerEntry{}, fmt.Errorf("the outputs ledger's entry for run %s names another instance", run.ID)
	default:
		// The write that made this version may have failed at its
		// directory's sync: it is durable before anything is done, or a
		// staged file removed, on its word.
		if err := syncDir(o.w, o.pendingDir()); err != nil {
			return ledgerEntry{}, err
		}
		if err := o.reached(stepRecovered); err != nil {
			return ledgerEntry{}, err
		}
	}
	if entry.Placed == nil {
		entry.Placed = map[int]string{}
	}
	if entry.Intent == nil {
		entry.Intent = map[int]outputIntent{}
	}
	return entry, nil
}

// placeAll places a run's publications in record order, keeping those an
// earlier attempt placed (its pending entry's record) and recording each
// new placement once its file is durable.
func (o *outputSink) placeAll(ctx context.Context, opener store.ArtifactOpener, dir string, run *store.Run, arts []agent.ArtifactStatus) error {
	entry, err := o.pendingEntry(run)
	if err != nil {
		return err
	}
	p := &placing{o: o, opener: opener, entry: &entry, taken: &takenSet{names: map[string]bool{}}, dir: dir}
	for i := range arts {
		if name, ok := entry.Placed[i]; ok {
			// Placed by an earlier attempt: it stays where it is, and
			// stays gone if the operator has removed it since.
			p.keep(name)
			continue
		}
		if err := p.one(ctx, i, &arts[i]); err != nil {
			return fmt.Errorf("copy %q of run %s: %w", arts[i].Name, run.ID, err)
		}
	}
	return nil
}

// copyRun copies a terminal run's publications into its agent's Outputs,
// then records it copied, unless it already is. The caller holds the
// run's instance's lock, so two paths never copy one run.
func (o *outputSink) copyRun(ctx context.Context, h *host, run *store.Run) error {
	done, err := o.copied(run.ID)
	if err != nil {
		return err
	}
	if done {
		return removeSynced(o.w, o.pendingDir(), ledgerName(run.ID))
	}
	a, ok := h.agentOf(run.Instance)
	if !ok || !h.serves(run.Instance, run.AgentType) {
		// Another configuration's (a removed agent or handler): left
		// alone, its entry kept, as its activation would be.
		return nil
	}
	if !run.Status.Terminal() {
		return nil
	}
	dir := o.outputs[a.name]
	status, err := agent.Status(ctx, h.st, run.ID)
	if err != nil {
		return fmt.Errorf("read run %s's publications: %w", run.ID, err)
	}
	opener, ok := h.st.(store.ArtifactOpener)
	if !ok {
		return errors.New("the store does not stream artifacts")
	}
	if err = o.placeAll(ctx, opener, dir, run, status.Artifacts); err != nil {
		return err
	}
	if err = syncDir(o.w, dir); err != nil {
		return err
	}
	data, err := encodeEntry(&ledgerEntry{Run: run.ID, Instance: run.Instance})
	if err != nil {
		return err
	}
	if err := atomicWrite(o.w, o.copiedDir(), ledgerName(run.ID), data); err != nil {
		return fmt.Errorf("record run %s's outputs as copied: %w", run.ID, err)
	}
	if len(status.Artifacts) > 0 {
		o.logger.Info("standalone: outputs copied", "run", run.ID, "agent", a.name, "count", len(status.Artifacts))
	}
	return removeSynced(o.w, o.pendingDir(), ledgerName(run.ID))
}

// takenSet is the destinations a run's earlier publications took in this
// copy, by name and by file identity: on a case- or
// normalization-insensitive volume two names can be one file.
type takenSet struct {
	names map[string]bool
	files []fs.FileInfo
}

func (t *takenSet) has(fi fs.FileInfo) bool {
	for _, f := range t.files {
		if os.SameFile(f, fi) {
			return true
		}
	}
	return false
}

// outputCandidates yields a publication's file names in order: its
// visible, bounded name, then with the digest's first 12 hex, then with a
// counter from 2 to 999999 (ADR 0032, item 11), each made only when the
// ones before it are taken.
func outputCandidates(name, digest string) iter.Seq[string] {
	stem, ext := outputName(name)
	short := digest
	if len(short) > outputHexPrefix {
		short = short[:outputHexPrefix]
	}
	return func(yield func(string) bool) {
		if !yield(stem+ext) || !yield(fmt.Sprintf("%s (%s)%s", stem, short, ext)) {
			return
		}
		for n := 2; n <= maxOutputSuffix; n++ {
			if !yield(fmt.Sprintf("%s (%s-%d)%s", stem, short, n, ext)) {
				return
			}
		}
	}
}

// outputName maps a publication's name to a visible, bounded file name,
// split into stem and extension: a leading '.' becomes '_', and a name
// over 180 bytes keeps its extension (if at most 16 bytes) and the longest
// prefix of its stem that fits 160 bytes, cut at a UTF-8 boundary.
func outputName(name string) (stem, ext string) {
	if strings.HasPrefix(name, ".") {
		name = "_" + name[1:]
	}
	ext = filepath.Ext(name)
	stem = name[:len(name)-len(ext)]
	if len(name) <= maxOutputName {
		return stem, ext
	}
	if len(ext) > maxOutputExt {
		stem, ext = name, ""
	}
	if len(stem) > maxOutputStem {
		cut := maxOutputStem
		for cut > 0 && !utf8.RuneStart(stem[cut]) {
			cut--
		}
		stem = stem[:cut]
	}
	return stem, ext
}

// sweep copies every pending run that is terminal and drops entries a run
// will never fill (ADR 0032, item 11), at start-up and every poll.
func (o *outputSink) sweep(ctx context.Context, h *host) {
	d, err := o.w.Open(o.pendingDir())
	if err != nil {
		o.logger.Warn("standalone: cannot read the outputs ledger", "error_class", scanErrorClass(err))
		return
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		o.logger.Warn("standalone: cannot read the outputs ledger", "error_class", scanErrorClass(err))
		return
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		if strings.HasPrefix(name, ".") {
			continue
		}
		o.sweepOne(ctx, h, name)
	}
}

func (o *outputSink) sweepOne(ctx context.Context, h *host, name string) {
	f, err := openInRoot(o.w, path.Join(o.pendingDir(), name))
	if err != nil {
		return // removed since the listing
	}
	data, err := readLimited(f, maxLedgerBytes)
	_ = f.Close()
	var e ledgerEntry
	if err != nil || json.Unmarshal(data, &e) != nil || e.Run == "" || ledgerName(e.Run) != name {
		o.logger.Warn("standalone: an outputs ledger entry does not decode; left alone", "entry", name)
		return
	}
	if !h.locks.tryLock(e.Instance) {
		return // in use: the next poll
	}
	defer h.locks.unlock(e.Instance)
	run, err := h.st.Run(ctx, e.Run)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// Recorded, then never created: the instance's lock is held, so
		// no run is being made.
		if err = removeSynced(o.w, o.pendingDir(), name); err != nil {
			o.logger.Warn("standalone: cannot drop an outputs ledger entry", "run", e.Run, "error_class", scanErrorClass(err))
		}
		return
	case err != nil:
		o.logger.Warn("standalone: cannot read a pending run", "run", e.Run, "error_class", errorClass(err))
		return
	case run.Instance != e.Instance:
		// The lock held is not the run's, so another path may be copying
		// it: not an entry this host wrote.
		o.logger.Warn("standalone: an outputs ledger entry names another instance than its run's; left alone", "run", e.Run)
		return
	case !run.Status.Terminal():
		if done, _ := o.copied(e.Run); !done {
			return
		}
	}
	if err := o.copyRun(ctx, h, &run); err != nil {
		o.notCopied(ctx, e.Run, err)
	}
}

// afterActivation copies a run that just ended, under the instance's lock
// the caller holds. A failure is a warning: the run stays pending. The
// copy stops between reads when ctx ends, so it never holds up a
// shutdown.
func (o *outputSink) afterActivation(ctx context.Context, h *host, run *store.Run, status store.Status) {
	if !status.Terminal() {
		return
	}
	r := *run
	r.Status = status
	if err := o.copyRun(ctx, h, &r); err != nil {
		o.notCopied(ctx, run.ID, err)
	}
}

// notCopied logs a copy left pending: at info when its context ended (a
// shutdown, or a caller that gave up), a warning otherwise.
func (o *outputSink) notCopied(ctx context.Context, run string, err error) {
	if ctx.Err() != nil {
		o.logger.Info("standalone: a run's outputs copy was interrupted; it stays pending", "run", run)
		return
	}
	o.logger.Warn("standalone: cannot copy a run's outputs; retried at the next poll", "run", run, "error_class", outputErrorClass(err))
}

func outputErrorClass(err error) string {
	if c := errorClass(err); c != errorClassOther {
		return c
	}
	return scanErrorClass(err)
}
