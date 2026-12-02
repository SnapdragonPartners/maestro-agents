package storecore

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

// maxComponent bounds an encoded path component, below the 255-byte file
// name limit of common file systems with room for a ".json" suffix.
const maxComponent = 240

// TempPrefix starts every temporary file name. Encoded components never
// start with '.', so no record's name can collide with it, and every
// reader ignores names that carry it (ADR 0005, item 13).
const TempPrefix = ".tmp-"

// encode maps an identifier to a single safe path component. Lowercase
// letters, digits, '-' and '_' stand for themselves; every other byte,
// uppercase letters included, becomes %xx in lowercase hex. The result is
// therefore distinct for distinct inputs on case-insensitive file systems
// too, never contains a separator, and never starts with '.'.
func encode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			b.WriteByte(c)
			continue
		}
		fmt.Fprintf(&b, "%%%02x", c)
	}
	return b.String()
}

// decode reverses encode. It reports false for a name encode cannot
// produce.
func decode(name string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c != '%' {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return "", false
			}
			b.WriteByte(c)
			continue
		}
		if i+2 >= len(name) {
			return "", false
		}
		v, err := strconv.ParseUint(name[i+1:i+3], 16, 8)
		if err != nil || strings.ToLower(name[i+1:i+3]) != name[i+1:i+3] {
			return "", false
		}
		b.WriteByte(byte(v))
		i += 2
	}
	return b.String(), true
}

// text refuses a string that JSON serialization would change: encoding/json
// replaces invalid UTF-8 with U+FFFD, so such a string would not read back
// as written, and an identity built from it would name another record.
// Every string a record stores goes through text or component.
func text(what, s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: %s is not valid UTF-8", store.ErrInvalid, what)
	}
	return nil
}

// rawJSON refuses a raw JSON value a store cannot keep as written (see
// [store.ValidJSON]). Every raw value the control plane stores goes through
// it; commit operations check theirs in [store.Op.Validate].
func rawJSON(what string, raw json.RawMessage) error {
	if err := store.ValidJSON(raw); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	return nil
}

// component encodes an identifier, refusing an empty, oversized or
// non-UTF-8 one.
func component(what, s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("%w: empty %s", store.ErrInvalid, what)
	}
	if err := text(what, s); err != nil {
		return "", err
	}
	e := encode(s)
	if len(e) > maxComponent {
		return "", fmt.Errorf("%w: %s too long (%d bytes encoded, limit %d)", store.ErrInvalid, what, len(e), maxComponent)
	}
	return e, nil
}

func seqName(seq uint64) string { return fmt.Sprintf("%020d.json", seq) }

func parseSeqName(name string) (uint64, bool) {
	base, ok := strings.CutSuffix(name, ".json")
	if !ok || len(base) != 20 {
		return 0, false
	}
	n, err := strconv.ParseUint(base, 10, 64)
	return n, err == nil
}

// Paths of the records (ADR 0005, item 13). Every argument is an encoded
// component.

func instanceDir(inst string) string        { return "instances/" + inst }
func ownershipPath(inst string) string      { return instanceDir(inst) + "/ownership.json" }
func checkpointDir(inst string) string      { return instanceDir(inst) + "/checkpoints" }
func runIndexDir(inst string) string        { return instanceDir(inst) + "/runs" }
func runIndexPath(inst, trig string) string { return runIndexDir(inst) + "/" + trig + ".json" }
func runPath(run string) string             { return "runs/" + run + "/run.json" }
func recordDir(run string) string           { return "runs/" + run + "/record" }
func cancelPath(run string) string          { return "runs/" + run + "/cancel.json" }
func objectDir(ns string) string            { return "objects/" + ns }
func objectPath(ns, key string) string      { return objectDir(ns) + "/" + key + ".json" }
func artifactPath(digest string) string     { return "artifacts/" + digest }
func artifactMetaPath(d string) string      { return "artifacts/" + d + ".json" }
func linkDir(inst string) string            { return instanceDir(inst) + "/artifacts" }
func linkPath(inst, d string) string        { return linkDir(inst) + "/" + d + ".json" }

// linksMarkerPath records that the store holds artifact-to-instance links
// for every artifact (ADR 0024, item 9): written when a store is first
// opened by a release that keeps links, after any legacy artifacts were
// migrated.
const linksMarkerPath = "format/artifact-links.json"

func triggerDir(inst string) string { return "triggers/" + inst }

// CheckID reports whether id can name a record in the memory or file store:
// valid text whose encoded form fits one path component (ADR 0006, item
// 12). A host that derives an ID checks it before writing anything under
// it, and the agent runtime checks each request ID with it (ADR 0030), so
// the rules cannot drift. Its error wraps store.ErrInvalid.
func CheckID(what, id string) error {
	_, err := component(what, id)
	return err
}

// CheckNamespace refuses a namespace the memory and file stores cannot hold:
// empty, not valid UTF-8, or longer than a path component once encoded.
// The limit is theirs, not the store contract's (pgstore holds longer).
// A host validating its configuration calls it before any run (ADR 0017,
// item 7).
func CheckNamespace(ns string) error {
	_, err := component("namespace", ns)
	return err
}
