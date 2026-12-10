package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/internal/digestio"
	"github.com/SnapdragonPartners/maestro-agents/store"
	"github.com/SnapdragonPartners/maestro-agents/strictjson"
)

// Input bounds (ADR 0031, item 1).
const (
	// MaxInputSource is the longest input source name, in bytes.
	MaxInputSource = 64
	// MaxInputKey is the longest input key, in bytes: room for an absolute
	// path up to Linux's PATH_MAX, as the one-shot source's keys are.
	MaxInputKey = 4096
)

// StoreSource is the source name of an input staged in the run's store
// (StageInput, StoreInputSource; ADR 0031 item 7).
const StoreSource = "store"

// The errors of reading an input (ADR 0031, item 4). ErrNoInput,
// ErrInputNotFound, ErrInputChanged and ErrInvalidInput are the run's:
// OpenInput and its reader return them as they are. ErrInputUnreachable
// is the infrastructure's: it reaches agent code wrapped in a *ReadError,
// as every transient failure of an input source does.
var (
	// ErrNoInput: the run's trigger carries no input.
	ErrNoInput = errors.New("agent: the trigger carries no input")
	// ErrInputNotFound: the source answered that the input's key names
	// nothing. An InputSource wraps it.
	ErrInputNotFound = errors.New("agent: input not found")
	// ErrInputUnreachable: the source could not be asked. An InputSource
	// wraps it; an error that wraps neither class is treated the same way,
	// since reading an input has no effect and is always safe to retry.
	ErrInputUnreachable = errors.New("agent: input source unreachable")
	// ErrInputChanged: the bytes the source returned are not the input's
	// digest and size.
	ErrInputChanged = errors.New("agent: input changed since its trigger")
	// ErrInvalidInput: a trigger's input member, or an input reference,
	// is malformed; a source wraps it for a reference it refuses as such.
	ErrInvalidInput = errors.New("agent: invalid input")
)

// Input is a reference to an input's bytes (ADR 0031, item 1), carried in
// a trigger payload's top-level "input" member. Agent code never opens a
// host path: it reads the run's input with Env.OpenInput, which asks the
// host's source by this reference and checks the bytes against it.
type Input struct {
	// Source names the host's input source (ActivationInput.Inputs): 1 to
	// 64 bytes of lowercase letters, digits, '_' and '-'.
	Source string `json:"source"`
	// Key is opaque to the runtime and to agent code, meaningful only to
	// its source: a file name, a digest, a row's key. 1 to 4096 bytes of
	// UTF-8 without NUL.
	Key string `json:"key"`
	// SHA256 is the lowercase hex SHA-256 of the bytes as the host saw
	// them.
	SHA256 string `json:"sha256"`
	// Name is a display name, a file name without separators; empty for
	// none.
	Name string `json:"name,omitempty"`
	// MediaType is the bytes' media type, type/subtype; empty if unknown.
	MediaType string `json:"media_type,omitempty"`
	// Size is the number of bytes.
	Size int64 `json:"size"`
}

// Check checks the reference (ADR 0031, item 1), returning an error
// wrapping ErrInvalidInput for one it refuses.
func (in *Input) Check() error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrInvalidInput, fmt.Sprintf(format, args...))
	}
	if err := checkSourceName(in.Source); err != nil {
		return bad("%v", err)
	}
	switch {
	case in.Key == "" || len(in.Key) > MaxInputKey:
		return bad("key must be 1 to %d bytes", MaxInputKey)
	case !utf8.ValidString(in.Key) || strings.ContainsRune(in.Key, 0):
		return bad("key must be valid UTF-8 without NUL")
	case !isDigest(in.SHA256):
		return bad("sha256 %q is not lowercase hex SHA-256", in.SHA256)
	case in.Size < 0:
		return bad("size %d is negative", in.Size)
	}
	if in.Name != "" {
		if err := checkPublicationName(in.Name); err != nil {
			return bad("name: %v", err)
		}
	}
	if in.MediaType != "" {
		if err := checkPublication("input", in.MediaType); err != nil {
			return bad("media type: %v", err)
		}
	}
	return nil
}

// checkSourceName checks an input source's name.
func checkSourceName(s string) error {
	if s == "" || len(s) > MaxInputSource {
		return fmt.Errorf("source %q must be 1 to %d bytes", s, MaxInputSource)
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return fmt.Errorf("source %q may hold only a-z, 0-9, '_' and '-'", s)
		}
	}
	return nil
}

// isDigest reports whether s is lowercase hex SHA-256.
func isDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// TriggerInput reads the input a trigger payload carries in its top-level
// "input" member (ADR 0031, item 2). A payload that is not a JSON object,
// or has no input member, carries none (false). A malformed input member
// is an error wrapping ErrInvalidInput: its keys are decoded strictly, so
// an unknown or repeated key is refused.
func TriggerInput(payload json.RawMessage) (Input, bool, error) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Input{}, false, nil
	}
	var outer map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &outer); err != nil {
		return Input{}, false, fmt.Errorf("%w: payload: %w", ErrInvalidInput, err)
	}
	raw, ok := outer["input"]
	if !ok {
		return Input{}, false, nil
	}
	var in Input
	if err := strictjson.Decode(raw, &in); err != nil {
		return Input{}, false, fmt.Errorf("%w: input: %w", ErrInvalidInput, err)
	}
	if err := in.Check(); err != nil {
		return Input{}, false, err
	}
	return in, true, nil
}

// InputSource serves inputs' bytes to runs (ADR 0031, item 3): a folder, a
// database, an object store, adapted by the host. The host builds it for
// the run's principal and owns it; the runtime never closes it. It must be
// safe for concurrent use, and stream: never need a whole input in memory.
// A key must go on naming the same bytes, since recovery opens an input
// again; the runtime checks the bytes against the reference's digest and
// size as they pass.
type InputSource interface {
	// Open returns the input's bytes. An error is classified by what it
	// wraps: ErrInputNotFound when the key names nothing, ErrInputChanged
	// when the source knows the bytes are no longer the reference's, and
	// ErrInvalidInput when it refuses the reference as malformed, each the
	// run's, failing the run if the agent returns it; any other error,
	// ErrInputUnreachable included, is a transient failure that ends the
	// activation without an outcome, for the host to retry (ADR 0031, item
	// 4). An error from the reader is classified the same way.
	Open(ctx context.Context, req *InputOpen) (io.ReadCloser, error)
}

// InputOpen is one request for an input's bytes, with what a source needs
// to authorize it (ADR 0031, item 3).
type InputOpen struct {
	// Run is the run context (TOOL-8): the source authorizes by its
	// principal.
	Run RunContext
	// Fence is the activation's claim (ADR 0003, item 8), as a served
	// call carries it (ADR 0025, item 5).
	Fence store.Fence
	// Input is the reference to open.
	Input Input
}

// CheckTriggerInput checks a trigger payload's input against the host's
// input sources, as a run's start does (ADR 0031, item 6): a malformed
// input member, or a source the host does not pass, is a problem with
// check CheckInputSources and reason ReasonConfigError. A payload with no
// input has none.
func CheckTriggerInput(payload json.RawMessage, sources map[string]InputSource) []StartProblem {
	in, ok, err := TriggerInput(payload)
	switch {
	case err != nil:
		return []StartProblem{{Check: CheckInputSources, Reason: ReasonConfigError, Detail: err.Error()}}
	case !ok:
		return nil
	case sources[in.Source] == nil:
		return []StartProblem{{Check: CheckInputSources, Reason: ReasonConfigError,
			Detail: fmt.Sprintf("the trigger's input names source %q, which the host does not pass", in.Source)}}
	}
	return nil
}

// OpenInput opens the run's trigger input (ADR 0031, item 5), and nothing
// else: agent code cannot name a reference of its own. It returns the
// reference with a reader that checks the bytes as they pass: a read
// returns ErrInputChanged, instead of io.EOF, when they are not the
// reference's digest and size, and never more than its size. The caller
// closes it.
//
// ErrNoInput reports a trigger with no input (a run made before its host
// passed one, say), ErrInputNotFound a key its source says names nothing,
// and ErrInputChanged bytes that are not the reference's, by the runtime's
// check or the source's word: the run's, as agent code decides. A transient failure, of the
// open or of a read (an unreachable source, a store outage, any error a
// source does not classify), is returned wrapped in a *ReadError, so a
// state or tool that returns it ends the activation without an outcome and
// the host retries the run (ADR 0031, item 4; ADR 0003, item 15).
func (e *Env) OpenInput(ctx context.Context) (io.ReadCloser, Input, error) {
	in, ok, err := TriggerInput(e.run.Trigger)
	switch {
	case err != nil:
		return nil, Input{}, err
	case !ok:
		return nil, Input{}, ErrNoInput
	}
	src := e.inputs[in.Source]
	if src == nil {
		// The start checked it, so the host's sources changed: a host's
		// fault, which passing the source again fixes.
		return nil, in, &ReadError{Err: fmt.Errorf("%w: the host passes no input source %q", ErrInputUnreachable, in.Source)}
	}
	if cerr := ctx.Err(); cerr != nil {
		return nil, in, fmt.Errorf("agent: open input: %w", cerr)
	}
	rc, err := src.Open(ctx, &InputOpen{Run: e.rc, Fence: e.fence, Input: in})
	switch {
	case err == nil && rc == nil:
		return nil, in, &ReadError{Err: fmt.Errorf("agent: open input from %q: the source returned no reader", in.Source)}
	case err == nil:
		return &inputReader{r: digestio.NewReadCloser(markedReader{rc}, in.SHA256, in.Size), ctx: ctx, source: in.Source}, in, nil
	case ctx.Err() != nil:
		return nil, in, fmt.Errorf("agent: open input from %q: %w", in.Source, err)
	case runsInputError(err):
		return nil, in, fmt.Errorf("agent: open input from %q: %w", in.Source, err)
	}
	return nil, in, &ReadError{Err: fmt.Errorf("open input from %q: %w", in.Source, err)}
}

// inputReader classifies a checked input's read errors (ADR 0031, item
// 4): the runtime's own check failing is ErrInputChanged, the run's; a
// source's error (marked by markedReader, so a store's own failed content
// check is never taken for a changed input) is the run's only if
// runsInputError says so (it wraps ErrInputNotFound, ErrInputChanged or
// ErrInvalidInput), and otherwise transient, wrapped in a *ReadError,
// unless the context has ended. The context is checked
// before every read, so an ended activation stops reading at once.
type inputReader struct {
	ctx    context.Context //nolint:containedctx // the reads' context, to tell an interrupted read from a failed one
	r      digestio.ReadCloser
	source string
}

func (r *inputReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, fmt.Errorf("agent: read input from %q: %w", r.source, err)
	}
	n, err := r.r.Read(p)
	cause := err
	var se sourceError
	fromSource := errors.As(err, &se)
	if fromSource {
		cause = se.err
	}
	switch {
	case err == nil || errors.Is(err, io.EOF):
		return n, err //nolint:wrapcheck // io.EOF is returned as is
	case r.ctx.Err() != nil:
		return n, fmt.Errorf("agent: read input from %q: %w", r.source, cause)
	case !fromSource && errors.Is(err, digestio.ErrMismatch):
		return n, fmt.Errorf("%w: %w", ErrInputChanged, err)
	case runsInputError(err):
		// Gone, changed or refused mid-read, by the source's word: the
		// run's, as at the open.
		return n, fmt.Errorf("agent: read input from %q: %w", r.source, cause)
	}
	return n, &ReadError{Err: fmt.Errorf("read input from %q: %w", r.source, cause)}
}

// runsInputError reports whether a source's error is the run's (ADR 0031,
// item 4): it wraps ErrInputNotFound, ErrInputChanged or ErrInvalidInput.
// OpenInput and its reader decide by it alone, so the open and a read
// classify a source's word the same way; every other error is transient.
func runsInputError(err error) bool {
	return errors.Is(err, ErrInputNotFound) || errors.Is(err, ErrInputChanged) || errors.Is(err, ErrInvalidInput)
}

// markedReader marks every error but io.EOF that a source's reader
// returns, so inputReader tells it from the runtime's own content check.
type markedReader struct{ io.ReadCloser }

func (s markedReader) Read(p []byte) (int, error) {
	n, err := s.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		err = sourceError{err}
	}
	return n, err
}

// sourceError is a source reader's error, as markedReader marks it.
type sourceError struct{ err error }

func (e sourceError) Error() string { return e.err.Error() }
func (e sourceError) Unwrap() error { return e.err }

func (r *inputReader) Close() error { return r.r.Close() } //nolint:wrapcheck // the source's close

// StoreInputSource returns an input source over the run's store (ADR
// 0031, item 7): a key is "sha256:<hex>", an artifact's digest, read with
// the run's instance, so a run reads only an artifact linked to its
// instance (ADR 0024, item 9). It streams through store.ArtifactOpener when
// the reader is one. A key that is not "sha256:<hex>" is ErrInvalidInput,
// an artifact the instance has no link to ErrInputNotFound; every other
// store error is transient. A host stages an
// input there with StageInput, under the source name StoreSource.
func StoreInputSource(r store.Reader) InputSource { return storeInputs{r: r} }

type storeInputs struct{ r store.Reader }

func (s storeInputs) Open(ctx context.Context, req *InputOpen) (io.ReadCloser, error) {
	digest, ok := strings.CutPrefix(req.Input.Key, "sha256:")
	if !ok || !isDigest(digest) {
		return nil, fmt.Errorf("%w: key %q is not sha256:<hex>", ErrInvalidInput, req.Input.Key)
	}
	if op, ok := s.r.(store.ArtifactOpener); ok {
		_, rc, err := op.OpenArtifact(ctx, req.Run.Instance, digest)
		if err != nil {
			return nil, storeInputErr(err)
		}
		return rc, nil
	}
	_, content, err := s.r.Artifact(ctx, req.Run.Instance, digest)
	if err != nil {
		return nil, storeInputErr(err)
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

// storeInputErr classifies a store read's error for an input: an artifact
// not linked to the instance is not found; the rest pass through as
// transient, store.ErrUnusable keeping its identity.
func storeInputErr(err error) error {
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: %w", ErrInputNotFound, err)
	}
	return err
}

// digestKey is a store input's key for a digest.
func digestKey(digest string) string { return "sha256:" + digest }
