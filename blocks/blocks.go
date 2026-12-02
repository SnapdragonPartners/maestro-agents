// Package blocks is the display-block vocabulary a request's body is drawn
// from (ADR 0024 item 12, ADR 0030): a closed, versioned set that every
// host renders, so an answer never needs an agent's own renderer.
//
// A body is a list of [Block] values. Each block has a Type and only the
// fields of that type; [Validate] checks a body against version 1. A new
// block type, or a new field on one, raises [Version]: a host that meets a
// request with a version it does not know shows the request's title and
// prompt and says the body needs a newer host.
//
// The package is JSON-native and depends on nothing else in the module, so
// a host, a renderer or another language reads the same shapes.
package blocks

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"unicode/utf8"
)

// Version is the vocabulary's version, carried by every request as
// blocks_version.
const Version = 1

// The block types of version 1.
const (
	TypeText     = "text"
	TypeFields   = "fields"
	TypeTable    = "table"
	TypeList     = "list"
	TypeCode     = "code"
	TypeCitation = "citation"
)

// Limits on a body (ADR 0030).
const (
	// MaxBlocks is the most blocks one body may hold.
	MaxBlocks = 256
	// MaxRows is the most rows one table may hold.
	MaxRows = 1000
	// MaxColumns is the most columns one table may hold.
	MaxColumns = 50
	// MaxID is the longest table, column, row or citation ID, in bytes.
	MaxID = 64
)

// The column alignments.
const (
	AlignLeft   = "left"
	AlignRight  = "right"
	AlignCenter = "center"
)

// ErrInvalid reports a body version 1 refuses.
var ErrInvalid = errors.New("blocks: invalid body")

// Block is one display block. Type says which fields it uses:
//
//   - text: Text;
//   - fields: Fields (labelled values);
//   - table: ID, Columns, Rows and AnswerPerRow (a table answered row by
//     row, through the response schema's property named for its ID);
//   - list: Items;
//   - code: Language (optional) and exactly one of Text or Artifact (an
//     artifact's digest, for instance a diff the run published);
//   - citation: ID, Source and Label (optional).
//
// A block that sets a field its type does not use is invalid.
type Block struct {
	Source       *Source  `json:"source,omitempty"`
	Type         string   `json:"type"`
	ID           string   `json:"id,omitempty"`
	Text         string   `json:"text,omitempty"`
	Language     string   `json:"language,omitempty"`
	Artifact     string   `json:"artifact,omitempty"`
	Label        string   `json:"label,omitempty"`
	Fields       []Field  `json:"fields,omitempty"`
	Columns      []Column `json:"columns,omitempty"`
	Rows         []Row    `json:"rows,omitempty"`
	Items        []string `json:"items,omitempty"`
	AnswerPerRow bool     `json:"answer_per_row,omitempty"`
}

// Field is one labelled value of a fields block.
type Field struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// Column is one column of a table.
type Column struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Align is AlignLeft, AlignRight or AlignCenter; empty is left.
	Align string `json:"align,omitempty"`
}

// Row is one row of a table: its cells keyed by column ID, and the IDs of
// citation blocks in the same body that support it.
type Row struct {
	Cells     map[string]string `json:"cells"`
	ID        string            `json:"id"`
	Citations []string          `json:"citations,omitempty"`
}

// Source is what a citation points at, exactly one of:
//
//   - an artifact's digest, with an optional page (from 1) and boxes on
//     it, each [x0, y0, x1, y1] in PDF points from the page's top-left
//     corner;
//   - a document the host resolves (Morris resolves a SharePoint item, for
//     example);
//   - an absolute http or https URL.
type Source struct {
	Artifact string       `json:"artifact,omitempty"`
	Document string       `json:"document,omitempty"`
	URL      string       `json:"url,omitempty"`
	Boxes    [][4]float64 `json:"boxes,omitempty"`
	Page     int          `json:"page,omitempty"`
}

// Text returns a text block.
func Text(text string) Block { return Block{Type: TypeText, Text: text} }

// Fields returns a fields block.
func Fields(fields ...Field) Block { return Block{Type: TypeFields, Fields: fields} }

// List returns a list block.
func List(items ...string) Block { return Block{Type: TypeList, Items: items} }

// Code returns a code block holding text.
func Code(language, text string) Block { return Block{Type: TypeCode, Language: language, Text: text} }

// CodeArtifact returns a code block whose text is a published artifact.
func CodeArtifact(language, digest string) Block {
	return Block{Type: TypeCode, Language: language, Artifact: digest}
}

// Citation returns a citation block.
func Citation(id string, source *Source) Block {
	return Block{Type: TypeCitation, ID: id, Source: source}
}

// PerRow is a table answered row by row: its ID and its rows' IDs, in
// order.
type PerRow struct {
	Table string
	Rows  []string
}

// Validate checks a body against version 1. It returns every artifact
// digest the body names, in order and without repeats, which the runtime
// requires the run to have published (ADR 0030), and the tables answered
// row by row, whose response-schema property the runtime checks.
func Validate(body []Block) (artifacts []string, perRow []PerRow, err error) {
	if len(body) > MaxBlocks {
		return nil, nil, fmt.Errorf("%w: %d blocks, over the limit of %d", ErrInvalid, len(body), MaxBlocks)
	}
	ids := map[string]string{}
	citations := map[string]bool{}
	for i := range body {
		b := &body[i]
		if b.Type == TypeTable || b.Type == TypeCitation {
			if err := checkID("id", b.ID); err != nil {
				return nil, nil, fmt.Errorf("block %d (%s): %w", i, b.Type, err)
			}
			if prev, dup := ids[b.ID]; dup {
				return nil, nil, fmt.Errorf("%w: block %d (%s): id %q is already a %s's", ErrInvalid, i, b.Type, b.ID, prev)
			}
			ids[b.ID] = b.Type
			if b.Type == TypeCitation {
				citations[b.ID] = true
			}
		}
	}
	seen := map[string]bool{}
	addArtifact := func(d string) {
		if !seen[d] {
			seen[d] = true
			artifacts = append(artifacts, d)
		}
	}
	for i := range body {
		b := &body[i]
		if err := b.check(citations, addArtifact); err != nil {
			return nil, nil, fmt.Errorf("block %d (%s): %w", i, b.Type, err)
		}
		if b.Type == TypeTable && b.AnswerPerRow {
			pr := PerRow{Table: b.ID}
			for j := range b.Rows {
				pr.Rows = append(pr.Rows, b.Rows[j].ID)
			}
			perRow = append(perRow, pr)
		}
	}
	return artifacts, perRow, nil
}

// fieldsUsed lists which optional fields a block sets, by name, so each
// type can refuse the ones it does not use.
func (b *Block) fieldsUsed() map[string]bool {
	return map[string]bool{
		"id": b.ID != "", "text": b.Text != "", "language": b.Language != "",
		"artifact": b.Artifact != "", "label": b.Label != "", "source": b.Source != nil,
		"fields": b.Fields != nil, "columns": b.Columns != nil, "rows": b.Rows != nil,
		"items": b.Items != nil, "answer_per_row": b.AnswerPerRow,
	}
}

// allowed are the fields each type may set.
var allowed = map[string]map[string]bool{ //nolint:gochecknoglobals // a fixed table
	TypeText:     {"text": true},
	TypeFields:   {"fields": true},
	TypeTable:    {"id": true, "columns": true, "rows": true, "answer_per_row": true},
	TypeList:     {"items": true},
	TypeCode:     {"language": true, "text": true, "artifact": true},
	TypeCitation: {"id": true, "source": true, "label": true},
}

func (b *Block) check(citations map[string]bool, addArtifact func(string)) error {
	ok, known := allowed[b.Type]
	if !known {
		return fmt.Errorf("%w: type %q is not in version %d", ErrInvalid, b.Type, Version)
	}
	for name, set := range b.fieldsUsed() {
		if set && !ok[name] {
			return fmt.Errorf("%w: a %s block has no field %q", ErrInvalid, b.Type, name)
		}
	}
	switch b.Type {
	case TypeText:
		return checkText("text", b.Text, true)
	case TypeFields:
		return b.checkFields()
	case TypeTable:
		return b.checkTable(citations)
	case TypeList:
		return b.checkList()
	case TypeCode:
		return b.checkCode(addArtifact)
	default:
		return b.checkCitation(addArtifact)
	}
}

func (b *Block) checkFields() error {
	if len(b.Fields) == 0 {
		return fmt.Errorf("%w: no fields", ErrInvalid)
	}
	for j, f := range b.Fields {
		if err := checkText("label", f.Label, true); err != nil {
			return fmt.Errorf("field %d: %w", j, err)
		}
		if err := checkText("value", f.Value, false); err != nil {
			return fmt.Errorf("field %d: %w", j, err)
		}
	}
	return nil
}

func (b *Block) checkList() error {
	if len(b.Items) == 0 {
		return fmt.Errorf("%w: no items", ErrInvalid)
	}
	for j, it := range b.Items {
		if err := checkText("item", it, true); err != nil {
			return fmt.Errorf("item %d: %w", j, err)
		}
	}
	return nil
}

func (b *Block) checkCode(addArtifact func(string)) error {
	if err := checkText("language", b.Language, false); err != nil {
		return err
	}
	switch {
	case (b.Text == "") == (b.Artifact == ""):
		return fmt.Errorf("%w: a code block has exactly one of text or artifact", ErrInvalid)
	case b.Artifact != "":
		if err := checkDigest(b.Artifact); err != nil {
			return err
		}
		addArtifact(b.Artifact)
		return nil
	}
	return checkText("text", b.Text, true)
}

func (b *Block) checkTable(citations map[string]bool) error {
	switch {
	case len(b.Columns) == 0:
		return fmt.Errorf("%w: a table has no columns", ErrInvalid)
	case len(b.Columns) > MaxColumns:
		return fmt.Errorf("%w: %d columns, over the limit of %d", ErrInvalid, len(b.Columns), MaxColumns)
	case len(b.Rows) > MaxRows:
		return fmt.Errorf("%w: %d rows, over the limit of %d", ErrInvalid, len(b.Rows), MaxRows)
	case b.AnswerPerRow && len(b.Rows) == 0:
		return fmt.Errorf("%w: a table answered row by row has no rows", ErrInvalid)
	}
	cols, err := b.checkColumns()
	if err != nil {
		return err
	}
	rows := map[string]bool{}
	for j := range b.Rows {
		r := &b.Rows[j]
		if err := checkID("row id", r.ID); err != nil {
			return fmt.Errorf("row %d: %w", j, err)
		}
		if rows[r.ID] {
			return fmt.Errorf("%w: row %d: id %q repeats", ErrInvalid, j, r.ID)
		}
		rows[r.ID] = true
		if err := r.check(cols, citations); err != nil {
			return err
		}
	}
	return nil
}

// checkColumns checks a table's columns and returns their IDs.
func (b *Block) checkColumns() (map[string]bool, error) {
	cols := map[string]bool{}
	for j, c := range b.Columns {
		if err := checkID("column id", c.ID); err != nil {
			return nil, fmt.Errorf("column %d: %w", j, err)
		}
		if cols[c.ID] {
			return nil, fmt.Errorf("%w: column %d: id %q repeats", ErrInvalid, j, c.ID)
		}
		cols[c.ID] = true
		if err := checkText("label", c.Label, true); err != nil {
			return nil, fmt.Errorf("column %d: %w", j, err)
		}
		switch c.Align {
		case "", AlignLeft, AlignRight, AlignCenter:
		default:
			return nil, fmt.Errorf("%w: column %d: align %q", ErrInvalid, j, c.Align)
		}
	}
	return cols, nil
}

// check checks a row's cells and citations.
func (r *Row) check(cols, citations map[string]bool) error {
	for col, v := range r.Cells {
		if !cols[col] {
			return fmt.Errorf("%w: row %q: cell for undeclared column %q", ErrInvalid, r.ID, col)
		}
		if err := checkText("cell", v, false); err != nil {
			return fmt.Errorf("row %q column %q: %w", r.ID, col, err)
		}
	}
	for _, c := range r.Citations {
		if !citations[c] {
			return fmt.Errorf("%w: row %q cites %q, which is not a citation in the body", ErrInvalid, r.ID, c)
		}
	}
	return nil
}

func (b *Block) checkCitation(addArtifact func(string)) error {
	if err := checkText("label", b.Label, false); err != nil {
		return err
	}
	s := b.Source
	if s == nil {
		return fmt.Errorf("%w: a citation has no source", ErrInvalid)
	}
	n := 0
	for _, set := range []bool{s.Artifact != "", s.Document != "", s.URL != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("%w: a citation's source is exactly one of artifact, document or url", ErrInvalid)
	}
	if s.Artifact == "" && (s.Page != 0 || s.Boxes != nil) {
		return fmt.Errorf("%w: page and boxes belong to an artifact source", ErrInvalid)
	}
	switch {
	case s.Artifact != "":
		if err := s.checkArtifact(); err != nil {
			return err
		}
		addArtifact(s.Artifact)
		return nil
	case s.Document != "":
		return checkText("document", s.Document, true)
	}
	return checkURL(s.URL)
}

// checkURL checks a citation's URL: absolute http or https.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%w: url %q is not an absolute http or https URL", ErrInvalid, raw)
	}
	return nil
}

// checkArtifact checks an artifact source's digest, page and boxes.
func (s *Source) checkArtifact() error {
	if err := checkDigest(s.Artifact); err != nil {
		return err
	}
	if s.Page < 0 || (s.Boxes != nil && s.Page < 1) {
		return fmt.Errorf("%w: page %d (boxes need a page from 1)", ErrInvalid, s.Page)
	}
	for j, bx := range s.Boxes {
		for _, v := range bx {
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				return fmt.Errorf("%w: box %d: coordinates must be finite and not negative", ErrInvalid, j)
			}
		}
		if bx[0] > bx[2] || bx[1] > bx[3] {
			return fmt.Errorf("%w: box %d: need x0 <= x1 and y0 <= y1", ErrInvalid, j)
		}
	}
	return nil
}

// checkID checks a table, column, row or citation ID: 1 to MaxID bytes of
// letters, digits, '.', '_' and '-'.
func checkID(what, id string) error {
	if id == "" || len(id) > MaxID {
		return fmt.Errorf("%w: %s %q must be 1 to %d bytes", ErrInvalid, what, id, MaxID)
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return fmt.Errorf("%w: %s %q holds %q", ErrInvalid, what, id, c)
		}
	}
	return nil
}

// checkText checks a string is valid UTF-8 and, if required, not empty.
func checkText(what, s string, required bool) error {
	switch {
	case required && s == "":
		return fmt.Errorf("%w: empty %s", ErrInvalid, what)
	case !utf8.ValidString(s):
		return fmt.Errorf("%w: %s is not valid UTF-8", ErrInvalid, what)
	}
	return nil
}

// checkDigest checks an artifact digest: 64 lowercase hex characters.
func checkDigest(d string) error {
	if len(d) != 64 {
		return fmt.Errorf("%w: artifact %q is not a SHA-256 digest in lowercase hex", ErrInvalid, d)
	}
	for i := 0; i < len(d); i++ {
		if c := d[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return fmt.Errorf("%w: artifact %q is not a SHA-256 digest in lowercase hex", ErrInvalid, d)
		}
	}
	return nil
}
