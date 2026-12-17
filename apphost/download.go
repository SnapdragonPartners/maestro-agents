package apphost

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/standalone"
	"github.com/SnapdragonPartners/maestro-agents/store"
)

// errNoArtifact is a digest the run did not publish, whatever else its
// instance holds.
var errNoArtifact = &refusal{"no such artifact", http.StatusNotFound}

// published opens an artifact a run published. A run can publish the same
// content under several names: name says which is meant, empty the first.
func published(ctx context.Context, ws *standalone.Workspace, st *standalone.RunStatus, digest, name string) (*agent.ArtifactStatus, io.ReadCloser, error) {
	i := slices.IndexFunc(st.Artifacts, func(a agent.ArtifactStatus) bool { return a.Digest == digest && (name == "" || a.Name == name) })
	if i < 0 {
		return nil, nil, errNoArtifact
	}
	o, ok := ws.Store().(store.ArtifactOpener)
	if !ok {
		return nil, nil, errors.New("the store does not stream artifacts")
	}
	_, rc, err := o.OpenArtifact(ctx, st.Instance, digest)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // failure logs it
	}
	return &st.Artifacts[i], rc, nil
}

// download sends an artifact to be saved. An agent made it, so it is never
// a page of this server, whatever type it claims.
func (s *server) download(w http.ResponseWriter, r *request) {
	ws := s.workspace(w, r)
	if ws == nil {
		return
	}
	q, err := query(r, "name")
	if err != nil {
		s.fail(w, err)
		return
	}
	st, err := ws.Status(r.Context(), r.ids["run"])
	if err != nil {
		s.fail(w, err)
		return
	}
	a, rc, err := published(r.Context(), ws, &st, r.ids["digest"], q.Get("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	defer func() { _ = rc.Close() }()
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": a.Name})
	if disposition == "" {
		disposition = "attachment"
	}
	commit := func() {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Length", strconv.FormatInt(a.Size, 10))
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		commit()
		return
	}
	sent, err := s.copyVerified(r.Context(), w, rc, commit)
	switch {
	case err == nil:
	case !sent:
		s.fail(w, err)
	default:
		s.h.logger.Warn("apphost: a download was cut short", "run", st.Run, "digest", a.Digest, "error", err)
		panic(http.ErrAbortHandler) // the client must not take it for whole
	}
}

// copyVerified copies an artifact, whose reader fails instead of ending
// when its content is wrong. The client knows the length, so it could take
// the download for whole at its last byte: the last chunk is held back
// until the reader has ended well. commit sends the headers, before the
// first chunk, so what was read whole by then is checked before a 200.
// sent reports whether it was called. The write deadline moves with each
// chunk: a long download lives, a stalled client does not.
func (s *server) copyVerified(ctx context.Context, w http.ResponseWriter, r io.Reader, commit func()) (sent bool, err error) {
	held, next := make([]byte, 64<<10), make([]byte, 64<<10)
	rc := http.NewResponseController(w)
	write := func(b []byte) error {
		if !sent {
			sent = true
			commit()
		}
		if len(b) == 0 {
			return nil
		}
		_ = rc.SetWriteDeadline(time.Now().Add(s.h.writeTimeout))
		_, werr := w.Write(b)
		return werr //nolint:wrapcheck // the caller logs it
	}
	n, end, err := fill(r, held)
	for err == nil && !end {
		if err = ctx.Err(); err != nil {
			break
		}
		var m int
		if m, end, err = fill(r, next); err != nil {
			break
		}
		if m > 0 {
			if err = write(held[:n]); err != nil {
				break
			}
			held, next, n = next, held, m
		}
	}
	if err != nil {
		return sent, err //nolint:wrapcheck // the caller logs it
	}
	return sent, write(held[:n])
}

// fill reads until b is full or r ends, which it reports only for io.EOF
// itself: io.ReadFull would report a reader that fails with
// io.ErrUnexpectedEOF as one that ended.
func fill(r io.Reader, b []byte) (n int, end bool, err error) {
	for n < len(b) {
		m, err := r.Read(b[n:])
		n += m
		if errors.Is(err, io.EOF) {
			return n, true, nil
		}
		if err != nil {
			return n, false, err //nolint:wrapcheck // the caller logs it
		}
	}
	return n, false, nil
}
