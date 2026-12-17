package standalone

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// stagePart ends the name of a staged file still being written.
const stagePart = ".part"

// outputIntent is where a publication is about to be placed, durable
// before it is (ADR 0032, item 11).
type outputIntent struct {
	Name string `json:"name"`
	// Reused says the name already held the publication's bytes: nothing
	// is linked, and the publication counts as placed.
	Reused bool `json:"reused,omitempty"`
	// Legacy says the intent was recorded before outputs were staged (a
	// bare name): no staged file then means nothing, and only what the
	// name holds tells whether it was placed.
	Legacy bool `json:"legacy,omitempty"`
}

// UnmarshalJSON also reads the bare name #32 PR A recorded.
func (in *outputIntent) UnmarshalJSON(b []byte) error {
	var name string
	if json.Unmarshal(b, &name) == nil {
		*in = outputIntent{Name: name, Legacy: true}
		return nil
	}
	type plain outputIntent
	return json.Unmarshal(b, (*plain)(in)) //nolint:wrapcheck // the entry's reader says what does not decode
}

// The steps of one placement, each durable before the next; tests stop at
// them.
const (
	// stepRecovered is an earlier attempt's entry, read and made durable.
	stepRecovered = "recovered"
	stepStaged    = "staged"
	stepIntended  = "intended"
	stepLinked    = "linked"
	stepSynced    = "synced"
	stepUnstaged  = "unstaged"
)

// placing places one run's publications. Each has one staged file, T, at
// a fixed name in the ledger's staging folder: it is written whole, its
// destination recorded, hard-linked into Outputs, and removed only once
// that link is durable. So for a publication with a recorded destination
// and no record of being placed, T's absence means it was placed,
// whatever the operator has done with the file since (ADR 0032, item 11;
// issue #60). Nothing removes T because of an error.
type placing struct {
	o      *outputSink
	opener store.ArtifactOpener
	entry  *ledgerEntry
	taken  *takenSet
	// dir is the agent's Outputs.
	dir string
}

func (o *outputSink) stagingDir() string { return path.Join(o.ledger, "staging") }

// stagePath is the staged file of a run's publication i.
func (o *outputSink) stagePath(run string, i int) string {
	return path.Join(o.stagingDir(), ledgerName(run)+"-"+strconv.Itoa(i))
}

func (o *outputSink) reached(step string) error {
	if o.at == nil {
		return nil
	}
	return o.at(step)
}

// content is what a destination must hold to count as a copy already
// there.
type content struct {
	digest string
	size   int64
}

// one places publication i, finishing what an earlier attempt began.
func (p *placing) one(ctx context.Context, i int, art *agent.ArtifactStatus) error {
	t := p.o.stagePath(p.entry.Run, i)
	staged, err := p.o.staged(t)
	if err != nil {
		return err
	}
	in, intended := p.entry.Intent[i]
	if intended && !in.Legacy {
		return p.resume(ctx, i, art, in, t, staged)
	}
	if staged != nil {
		if err := p.checkStaged(ctx, art, t); err != nil {
			return err
		}
	}
	want := content{art.Digest, art.Size}
	if intended {
		if done, err := p.try(ctx, i, art, in.Name, t, want); err != nil || done {
			return err
		}
	}
	return p.anywhere(ctx, i, art, t, want)
}

// resume finishes a placement whose destination was recorded.
func (p *placing) resume(ctx context.Context, i int, art *agent.ArtifactStatus, in outputIntent, t string, staged fs.FileInfo) error {
	if in.Reused || staged == nil {
		return p.placed(i, in.Name, t)
	}
	if fi, err := p.o.w.Lstat(path.Join(p.dir, in.Name)); err == nil && os.SameFile(fi, staged) {
		return p.linked(i, in.Name, t)
	}
	// T's own bytes, not the publication's: the operator may have edited
	// the output through a link a power loss then took, and T is the only
	// copy of that edit.
	want, err := p.o.contentOf(ctx, t)
	if err != nil {
		return err
	}
	if done, err := p.try(ctx, i, art, in.Name, t, want); err != nil || done {
		return err
	}
	return p.anywhere(ctx, i, art, t, want)
}

// checkStaged checks a T with no destination recorded, which no link ever
// reached: it holds the publication, or a disk fault's leavings, which
// are dropped.
func (p *placing) checkStaged(ctx context.Context, art *agent.ArtifactStatus, t string) error {
	got, err := p.o.contentOf(ctx, t)
	if err != nil {
		return err
	}
	if got != (content{art.Digest, art.Size}) {
		return removeSynced(p.o.w, p.o.stagingDir(), path.Base(t))
	}
	return nil
}

// anywhere places publication i at the first of its candidate names that
// takes it.
func (p *placing) anywhere(ctx context.Context, i int, art *agent.ArtifactStatus, t string, want content) error {
	for name := range outputCandidates(art.Name, art.Digest) {
		if done, err := p.try(ctx, i, art, name, t, want); err != nil || done {
			return err
		}
	}
	return fmt.Errorf("no free name for %q", art.Name)
}

// try places publication i at name, unless the name is taken: by an
// earlier publication of the run, or by a file that does not hold want.
func (p *placing) try(ctx context.Context, i int, art *agent.ArtifactStatus, name, t string, want content) (bool, error) {
	o, target := p.o, path.Join(p.dir, name)
	for !p.taken.names[name] {
		if fi, err := o.w.Lstat(target); err == nil && p.taken.has(fi) {
			return false, nil // another spelling of a destination this run took
		}
		same, exists, err := o.holds(ctx, target, want)
		switch {
		case err != nil:
			return false, err
		case same:
			return true, p.reuse(i, name, t)
		case exists:
			return false, nil // another file's name
		}
		if err = p.stage(ctx, art, t); err != nil {
			return false, err
		}
		if err = p.intend(i, outputIntent{Name: name}); err != nil {
			return false, err
		}
		err = o.link(o.w, t, target)
		if errors.Is(err, fs.ErrExist) {
			continue // taken since the check: look again
		}
		if err != nil {
			return false, fmt.Errorf("link %s: %w", target, err)
		}
		if err := o.reached(stepLinked); err != nil {
			return false, err
		}
		return true, p.linked(i, name, t)
	}
	return false, nil
}

// stage makes T whole, durable and free of other links. One already
// there is kept; if another link to it survives (an output the operator
// moved), it becomes a copy of itself, so the next output never shares
// writes with that file.
func (p *placing) stage(ctx context.Context, art *agent.ArtifactStatus, t string) error {
	o := p.o
	fi, err := o.staged(t)
	if err != nil {
		return err
	}
	switch {
	case fi == nil:
		_, rc, oerr := p.opener.OpenArtifact(ctx, p.entry.Instance, art.Digest)
		if oerr != nil {
			return fmt.Errorf("open the artifact: %w", oerr)
		}
		err = o.writeStage(ctx, t, rc)
		_ = rc.Close()
	case !soleLink(fi):
		f, oerr := openInRoot(o.w, t)
		if oerr != nil {
			return fmt.Errorf("open the staged copy: %w", oerr)
		}
		err = o.writeStage(ctx, t, f)
		_ = f.Close()
	default:
		// The attempt that put it there may have failed before its name
		// was durable.
		return syncDir(o.w, o.stagingDir())
	}
	if err != nil {
		return err
	}
	return o.reached(stepStaged)
}

// writeStage writes r to T through T.part, so T is never seen partly
// written.
func (o *outputSink) writeStage(ctx context.Context, t string, r io.Reader) error {
	part := t + stagePart
	if err := o.w.Remove(part); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s: %w", part, err)
	}
	f, err := o.w.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", part, err)
	}
	_, err = io.Copy(f, &ctxReader{ctx: ctx, r: r})
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = o.w.Rename(part, t)
	}
	if err != nil {
		_ = o.w.Remove(part)
		return fmt.Errorf("stage the output: %w", err)
	}
	return syncDir(o.w, o.stagingDir())
}

func (p *placing) intend(i int, in outputIntent) error {
	p.entry.Intent[i] = in
	if err := p.o.writePending(p.entry); err != nil {
		return err
	}
	return p.o.reached(stepIntended)
}

// reuse counts a file that already holds the bytes as the placement.
func (p *placing) reuse(i int, name, t string) error {
	if err := p.o.syncFile(path.Join(p.dir, name)); err != nil {
		return err
	}
	if err := syncDir(p.o.w, p.dir); err != nil {
		return err
	}
	if err := p.intend(i, outputIntent{Name: name, Reused: true}); err != nil {
		return err
	}
	return p.placed(i, name, t)
}

// linked makes T's link at name durable, with what it now holds (the
// operator may have edited it since), and records the placement.
func (p *placing) linked(i int, name, t string) error {
	if err := p.o.syncFile(t); err != nil {
		return err
	}
	if err := syncDir(p.o.w, p.dir); err != nil {
		return err
	}
	if err := p.o.reached(stepSynced); err != nil {
		return err
	}
	return p.placed(i, name, t)
}

// placed removes T and records the placement. The file may be gone: the
// operator's to move or delete.
func (p *placing) placed(i int, name, t string) error {
	if err := removeSynced(p.o.w, p.o.stagingDir(), path.Base(t)); err != nil {
		return err
	}
	if err := p.o.reached(stepUnstaged); err != nil {
		return err
	}
	p.keep(name)
	delete(p.entry.Intent, i)
	p.entry.Placed[i] = name
	return p.o.writePending(p.entry)
}

// keep marks a destination as taken, by name and by the file there now.
func (p *placing) keep(name string) {
	p.taken.names[name] = true
	if fi, err := p.o.w.Lstat(path.Join(p.dir, name)); err == nil {
		p.taken.files = append(p.taken.files, fi)
	}
}

// staged looks T up: nil if it is not there.
func (o *outputSink) staged(t string) (fs.FileInfo, error) {
	fi, err := o.w.Lstat(t)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil //nolint:nilnil // absent is an answer, not an error
	case err != nil:
		return nil, fmt.Errorf("check the staged copy: %w", err)
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("the staged copy %s is not a regular file", t)
	}
	return fi, nil
}

// contentOf hashes a file.
func (o *outputSink) contentOf(ctx context.Context, name string) (content, error) {
	f, err := openInRoot(o.w, name)
	if err != nil {
		return content{}, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, &ctxReader{ctx: ctx, r: f})
	if err != nil {
		return content{}, fmt.Errorf("read %s: %w", name, err)
	}
	return content{hex.EncodeToString(h.Sum(nil)), n}, nil
}

// holds reports whether target exists, and whether it is a regular file
// holding want.
func (o *outputSink) holds(ctx context.Context, target string, want content) (same, exists bool, err error) {
	fi, err := o.w.Lstat(target)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("check %s: %w", target, err)
	case !fi.Mode().IsRegular() || fi.Size() != want.size:
		return false, true, nil
	}
	got, err := o.contentOf(ctx, target)
	if ctx.Err() != nil {
		return false, true, fmt.Errorf("read %s: %w", target, ctx.Err())
	}
	// One that cannot be read is another file's name.
	return err == nil && got == want, true, nil
}

func (o *outputSink) syncFile(name string) error {
	f, err := openInRoot(o.w, name)
	if err != nil {
		return fmt.Errorf("open %s to sync: %w", name, err)
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("sync %s: %w", name, err)
	}
	return nil
}

// reclaimStages removes the staged files of runs with no pending entry,
// judged by name alone, so an entry that does not decode still protects
// its own. The caller holds the store's lock and has started nothing.
func (o *outputSink) reclaimStages() error {
	if err := reclaimTemps(o.w, o.stagingDir()); err != nil {
		return err // the link probe's
	}
	d, err := o.w.Open(o.stagingDir())
	if err != nil {
		return fmt.Errorf("open %s: %w", o.stagingDir(), err)
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return fmt.Errorf("list %s: %w", o.stagingDir(), err)
	}
	for _, n := range names {
		run, i, ok := strings.Cut(strings.TrimSuffix(n, stagePart), "-")
		if _, nerr := strconv.Atoi(i); !ok || nerr != nil || len(run) != 2*sha256.Size {
			continue // not a staged file's name
		}
		_, err := o.w.Lstat(path.Join(o.pendingDir(), run))
		if err == nil {
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("check the outputs ledger: %w", err)
		}
		if err := o.w.Remove(path.Join(o.stagingDir(), n)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove a staged copy: %w", err)
		}
	}
	return nil
}

// ctxReader stops a copy between reads once its context ends (issue
// #62). A read in progress is not interrupted.
type ctxReader struct {
	ctx context.Context //nolint:containedctx // one copy's
	r   io.Reader
}

func (c *ctxReader) Read(b []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err //nolint:wrapcheck // the copy names what it read
	}
	return c.r.Read(b) //nolint:wrapcheck // as above
}
