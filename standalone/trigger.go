package standalone

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/agent"
	"github.com/SnapdragonPartners/maestro-agents/regularfile"
)

// FileTrigger is the payload of a one-shot or folder trigger (ADR 0017,
// item 11): the input file the run processes. The payload also carries
// the input's reference in its "input" member (ADR 0031).
//
// Deprecated: an agent reads its input with agent.Env.OpenInput, which
// opens no host path and works under any host; FileTrigger stays until
// agents have moved (ADR 0031, item 8).
type FileTrigger struct {
	// Path is the file's absolute path.
	Path string `json:"path"`
	// Name is the file's base name.
	Name string `json:"name"`
	// SHA256 is the hex SHA-256 of the file's bytes when the host read
	// them: the run's identity.
	SHA256 string `json:"sha256"`
	// Size is the file's size in bytes when the host read it.
	Size int64 `json:"size"`
}

// ErrInputChanged is returned by FileTrigger.Read for a file whose bytes
// are no longer those the trigger names.
var ErrInputChanged = errors.New("standalone: input file changed since its trigger")

// ParseFileTrigger decodes a trigger payload.
//
// Deprecated: use agent.Env.OpenInput (ADR 0031, item 8).
func ParseFileTrigger(raw json.RawMessage) (FileTrigger, error) {
	var t FileTrigger
	if err := json.Unmarshal(raw, &t); err != nil {
		return FileTrigger{}, fmt.Errorf("standalone: file trigger: %w", err)
	}
	if t.Path == "" || len(t.SHA256) != sha256.Size*2 || t.Size < 0 {
		return FileTrigger{}, errors.New("standalone: file trigger: path, sha256 and size are required")
	}
	return t, nil
}

// Read returns the file's bytes, refusing with ErrInputChanged a file
// whose size or SHA-256 differs from the trigger's: the host leaves input
// files in place, so a file can change after its trigger, and a run
// processes the bytes its identity names.
//
// Deprecated: use agent.Env.OpenInput (ADR 0031, item 8).
func (t FileTrigger) Read() ([]byte, error) { //nolint:gocritic // hugeParam: a small value, read once per run
	f, err := openRegular(t.Path, false)
	if err != nil {
		return nil, fmt.Errorf("standalone: read input: %w", err)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, plusOne(t.Size)))
	if err != nil {
		return nil, fmt.Errorf("standalone: read input: %w", err)
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != t.Size || hex.EncodeToString(sum[:]) != t.SHA256 {
		return nil, ErrInputChanged
	}
	return data, nil
}

// plusOne is n+1, saturating (ADR 0017, item 11): see regularfile.PlusOne.
func plusOne(n int64) int64 { return regularfile.PlusOne(n) }

// filePayload is a folder or one-shot trigger's payload: the input
// reference (ADR 0031, item 2) and, until agents have moved to
// Env.OpenInput, the FileTrigger fields (ADR 0031, item 8).
type filePayload struct {
	Input agent.Input `json:"input"`
	FileTrigger
}

// ID prefixes (ADR 0017, item 11).
const (
	triggerIDPrefix  = "sha256:"
	instanceIDPrefix = "sha256-"
)

// input is a hashed input file and the identities it gives its run.
type input struct {
	id       string // trigger ID
	instance string // instance and run ID
	trigger  FileTrigger
	payload  json.RawMessage
}

// errTooLarge is hashInput's refusal of a file over the limit.
var errTooLarge = errors.New("larger than max_input_bytes")

// hashInput reads and hashes an input file of at most limit bytes. It
// refuses anything but a regular file, never blocking on a FIFO, and with
// noFollow a symbolic link (a watched folder's file, ADR 0017 item 16).
func hashInput(path string, limit int64, noFollow bool) (*input, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller names the input
	}
	if !utf8.ValidString(abs) {
		// JSON would replace the invalid bytes, and the payload would name
		// another file.
		return nil, errors.New("its path is not valid UTF-8")
	}
	f, err := openRegular(abs, noFollow)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sum, n, err := hashFile(f, limit)
	if err != nil {
		return nil, err
	}
	t := FileTrigger{Path: abs, Name: filepath.Base(abs), SHA256: sum, Size: n}
	// The input reference agents read through Env.OpenInput (ADR 0031,
	// item 7), beside the deprecated FileTrigger fields.
	ref := agent.Input{Source: sourceOneShot, Key: abs, SHA256: sum, Size: n, Name: t.Name}
	if noFollow {
		ref.Source, ref.Key = sourceFolder, t.Name
	}
	if !validInputName(ref.Name) {
		ref.Name = "" // a display name only; the key still names the file
	}
	if err = ref.Check(); err != nil {
		return nil, fmt.Errorf("its input reference: %w", err)
	}
	payload, err := encodePayload(filePayload{Input: ref, FileTrigger: t})
	if err != nil {
		return nil, err
	}
	return &input{trigger: t, payload: payload, id: triggerIDPrefix + sum, instance: instanceIDPrefix + sum}, nil
}

// appPayload is the app host's file run payload: the input reference
// alone, with none of FileTrigger's fields, whose absolute path would
// show agent code a host path (ADR 0032, item 9).
type appPayload struct {
	Input agent.Input `json:"input"`
}

// hashAppInput reads and hashes a file in an app host agent's inbox, of
// at most limit bytes, opened as openInRoot opens it. Its instance and run
// are the agent's, <agent>.sha256-<hex>, and its trigger ID sha256:<hex>
// (ADR 0032, item 8).
func hashAppInput(inbox *os.Root, name string, a *agentConf, limit int64) (*input, error) {
	f, err := openInRoot(inbox, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sum, n, err := hashFile(f, limit)
	if err != nil {
		return nil, err
	}
	ref := agent.Input{Source: sourceFolder, Key: name, SHA256: sum, Size: n, Name: name}
	if !validInputName(ref.Name) {
		ref.Name = ""
	}
	if err = ref.Check(); err != nil {
		return nil, fmt.Errorf("its input reference: %w", err)
	}
	payload, err := encodePayload(appPayload{Input: ref})
	if err != nil {
		return nil, err
	}
	return &input{
		trigger: FileTrigger{Name: name, SHA256: sum, Size: n}, payload: payload,
		id: triggerIDPrefix + sum, instance: a.prefix() + instanceIDPrefix + sum,
	}, nil
}

// hashFile hashes at most limit bytes of r, refusing more with
// errTooLarge.
func hashFile(r io.Reader, limit int64) (sum string, n int64, err error) {
	h := sha256.New()
	n, err = io.Copy(h, io.LimitReader(r, plusOne(limit)))
	if err != nil {
		return "", 0, err //nolint:wrapcheck // the PathError names the file
	}
	if n > limit {
		return "", 0, errTooLarge
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// encodePayload encodes a file run's payload, without HTML escaping.
func encodePayload(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err //nolint:wrapcheck // strings and an integer always encode
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}
