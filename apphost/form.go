package apphost

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/SnapdragonPartners/maestro-agents/blocks"
)

// The answer form's fields. A control's is fieldValue and its position,
// never a name from the schema; fieldEmpty after it marks an empty string
// sent on purpose.
const (
	fieldOperator = "operator"
	fieldValue    = "v"
	fieldRaw      = "vjson"
	fieldEmpty    = "e"
)

// maxControls is the most controls a form draws: past it, the raw JSON
// field is offered instead.
const maxControls = 2000

// The kinds of control.
const (
	controlChoice = "choice"
	controlText   = "text"
	controlNumber = "number"
)

// answerForm is the form drawn from a request's response schema. The schema
// stays the judge of the answer: the form is a way to write one.
type answerForm struct {
	// Rows are the controls of tables answered row by row, by table and
	// row ID; Controls are the rest.
	Rows         map[string]map[string][]*control
	Schema, Text string
	Controls     []*control
	objects      []object
	// Raw is the form of one JSON field, Text.
	Raw bool
	// Only says no other form can be drawn.
	Only bool
}

// control is one value to enter.
type control struct {
	Field, Label, Help, Kind string
	// Text is what was typed, for a text or a number.
	Text string
	// Options are a choice's, none chosen until the person has.
	Options []option
	// path is where the value goes: keys from the answer's root.
	path []string
	// n orders the controls as the schema does.
	n        int
	Required bool
	// CanBeEmpty offers to send "" for an optional text left blank, which
	// is otherwise left out; Empty is that offer taken.
	CanBeEmpty, Empty bool
}

type option struct {
	Label  string
	value  json.RawMessage
	Chosen bool
}

// EmptyField is the field of the control's send-as-empty box.
func (c *control) EmptyField() string { return c.Field + fieldEmpty }

// object is an object of the answer, made though nothing is in it when the
// schema requires it.
type object struct {
	path     []string
	required bool
}

// newAnswerForm draws a request's form: the raw one when asked for, or when
// the schema is not one the controls can express. The schema is shown as it
// is stored: indenting one can make it many times longer.
func newAnswerForm(schema json.RawMessage, body []blocks.Block, raw bool) *answerForm {
	b := formBuilder{f: &answerForm{Schema: string(schema), Rows: map[string]map[string][]*control{}}}
	if !b.root(schema, body) || b.n > maxControls || b.n == 0 {
		return &answerForm{Schema: string(schema), Raw: true, Only: true}
	}
	if raw {
		return &answerForm{Schema: string(schema), Raw: true}
	}
	return b.f
}

type formBuilder struct {
	f *answerForm
	n int
}

// node is a schema's keywords, its properties in their own order.
type node struct {
	kw         map[string]json.RawMessage
	properties []member
	required   []string
}

type member struct {
	key string
	raw json.RawMessage
}

// members reads an object in its own order.
func members(raw json.RawMessage) ([]member, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	var out []member
	for dec.More() {
		t, err := dec.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return nil, false
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return nil, false
		}
		out = append(out, member{key, v})
	}
	return out, true
}

func readNode(raw json.RawMessage) (*node, bool) {
	ms, ok := members(raw)
	if !ok {
		return nil, false // a boolean schema
	}
	n := &node{kw: map[string]json.RawMessage{}}
	for _, m := range ms {
		n.kw[m.key] = m.raw
	}
	if p, ok := n.kw["properties"]; ok {
		if n.properties, ok = members(p); !ok {
			return nil, false
		}
	}
	if r, ok := n.kw["required"]; ok && json.Unmarshal(r, &n.required) != nil {
		return nil, false
	}
	return n, true
}

func (n *node) str(kw string) string {
	var s string
	_ = json.Unmarshal(n.kw[kw], &s)
	return s
}

// isObject reports an object the controls can express: its type says so,
// or untyped, for a table answered row by row, may leave it out (ADR 0030,
// item 9); no enum or const; and every required property is one it lists.
func (n *node) isObject(untyped bool) bool {
	if n.str("type") != "object" {
		_, typed := n.kw["type"]
		var types []string
		if typed && json.Unmarshal(n.kw["type"], &types) != nil {
			return false
		}
		if !untyped || typed && !slices.Contains(types, "object") {
			return false
		}
	}
	if n.kw["enum"] != nil || n.kw["const"] != nil {
		return false
	}
	for _, r := range n.required {
		if !slices.ContainsFunc(n.properties, func(m member) bool { return m.key == r }) {
			return false
		}
	}
	return true
}

func (b *formBuilder) root(schema json.RawMessage, body []blocks.Block) bool {
	n, ok := readNode(schema)
	if !ok {
		return false
	}
	tables := map[string]bool{}
	for i := range body {
		if body[i].Type == blocks.TypeTable && body[i].AnswerPerRow {
			tables[body[i].ID] = true
		}
	}
	if !n.isObject(len(tables) > 0) {
		c, ok := b.scalar(n, nil, "Answer", true)
		if ok {
			b.f.Controls = append(b.f.Controls, c)
		}
		return ok && len(tables) == 0
	}
	b.f.objects = append(b.f.objects, object{required: true})
	for _, p := range n.properties {
		required := slices.Contains(n.required, p.key)
		pn, ok := readNode(p.raw)
		if !ok {
			return false
		}
		if tables[p.key] {
			if !b.table(p.key, pn, required) {
				return false
			}
			continue
		}
		c, ok := b.scalar(pn, []string{p.key}, p.key, required)
		if !ok {
			return false
		}
		b.f.Controls = append(b.f.Controls, c)
	}
	return true
}

// table draws the controls of a table answered row by row: one value a
// row, or an object of them.
func (b *formBuilder) table(id string, n *node, required bool) bool {
	if !n.isObject(true) {
		return false
	}
	b.f.objects = append(b.f.objects, object{[]string{id}, required})
	rows := map[string][]*control{}
	b.f.Rows[id] = rows
	for _, row := range n.properties {
		must := slices.Contains(n.required, row.key)
		rn, ok := readNode(row.raw)
		if !ok {
			return false
		}
		if c, ok := b.scalar(rn, []string{id, row.key}, "Answer", must); ok {
			rows[row.key] = []*control{c}
			continue
		}
		if !rn.isObject(false) {
			return false
		}
		b.f.objects = append(b.f.objects, object{[]string{id, row.key}, must})
		for _, p := range rn.properties {
			pn, ok := readNode(p.raw)
			if !ok {
				return false
			}
			c, ok := b.scalar(pn, []string{id, row.key, p.key}, p.key, slices.Contains(rn.required, p.key))
			if !ok {
				return false
			}
			rows[row.key] = append(rows[row.key], c)
		}
	}
	return true
}

// scalar draws one value: a choice for an enum, a const or a boolean, or a
// text or a number to type.
func (b *formBuilder) scalar(n *node, path []string, name string, required bool) (*control, bool) {
	c := &control{path: path, Label: name, Help: n.str("description"), Required: required}
	if t := n.str("title"); t != "" {
		c.Label = t
	}
	var values []json.RawMessage
	switch {
	case n.kw["const"] != nil:
		values = []json.RawMessage{n.kw["const"]}
	case n.kw["enum"] != nil:
		if json.Unmarshal(n.kw["enum"], &values) != nil {
			return nil, false
		}
	case n.str("type") == "boolean":
		c.Kind = controlChoice
		c.Options = []option{{Label: "Yes", value: json.RawMessage("true")}, {Label: "No", value: json.RawMessage("false")}}
	case n.str("type") == "string":
		c.Kind = controlText
		var least json.Number
		_ = json.Unmarshal(n.kw["minLength"], &least)
		c.CanBeEmpty = !required && (least == "" || least == "0")
	case n.str("type") == "number", n.str("type") == "integer":
		c.Kind = controlNumber
	default:
		return nil, false
	}
	for _, v := range values {
		label, ok := scalarLabel(v)
		if !ok {
			return nil, false
		}
		c.Kind = controlChoice
		c.Options = append(c.Options, option{Label: label, value: v})
	}
	tellApart(c.Options)
	if c.Kind == "" {
		return nil, false // an empty enum
	}
	b.n += max(1, len(c.Options))
	c.n, c.Field = b.n, fieldValue+strconv.Itoa(b.n)
	return c, true
}

// scalarLabel shows a value to choose: a string as it is if all of it can
// be seen, and anything else as JSON, whose quotes say it is a string.
func scalarLabel(v json.RawMessage) (string, bool) {
	v = bytes.TrimSpace(v)
	if len(v) == 0 || v[0] == '{' || v[0] == '[' {
		return "", false
	}
	if v[0] != '"' {
		return string(v), true
	}
	var s string
	if json.Unmarshal(v, &s) != nil {
		return "", false
	}
	if s == "" || strings.Join(strings.Fields(s), " ") != s || strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strconv.QuoteToGraphic(s), true
	}
	return s, true
}

// tellApart shows choices that would look alike, such as "1" and 1, as
// JSON: the person must see which they send.
func tellApart(options []option) {
	seen := map[string]int{}
	for i := range options {
		seen[options[i].Label]++
	}
	for i := range options {
		if seen[options[i].Label] > 1 {
			options[i].Label = string(bytes.TrimSpace(options[i].value))
		}
	}
}

// all are the form's controls, the tables' included, in the schema's order.
func (f *answerForm) all() []*control {
	out := slices.Clone(f.Controls)
	for _, rows := range f.Rows {
		for _, cs := range rows {
			out = append(out, cs...)
		}
	}
	slices.SortFunc(out, func(a, b *control) int { return a.n - b.n })
	return out
}

// errForm is an answer the person can put right, said of the form's own
// controls.
type errForm struct{ msg string }

func (e *errForm) Error() string { return e.msg }

// read takes what was entered from a submitted form, keeps it to be shown
// again, and makes the answer of it. A field the form does not have is a
// refusal, not a mistake of the person's.
func (f *answerForm) read(form url.Values) (json.RawMessage, error) {
	all := f.all()
	known := map[string]bool{fieldRaw: f.Raw}
	for _, c := range all {
		known[c.Field] = true
		known[c.EmptyField()] = c.CanBeEmpty
	}
	for name := range form {
		if strings.HasPrefix(name, fieldValue) && !known[name] {
			return nil, &refusal{"the form has an unknown field", http.StatusBadRequest}
		}
	}
	if f.Raw {
		f.Text = lines(form.Get(fieldRaw))
		v := json.RawMessage(strings.TrimSpace(f.Text))
		if !json.Valid(v) {
			return nil, &errForm{"The answer is not JSON."}
		}
		return v, nil
	}
	// Every control is read before an error, so none loses what it held.
	errs := make([]error, 0, len(all))
	values := make([]json.RawMessage, len(all))
	for i, c := range all {
		v, err := c.read(form)
		values[i] = v
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err //nolint:wrapcheck // each is the form's own
	}
	return f.build(all, values)
}

// build assembles the answer: each value at its path, and the objects that
// hold one or are required.
func (f *answerForm) build(all []*control, values []json.RawMessage) (json.RawMessage, error) {
	root := map[string]any{}
	at := func(path []string) map[string]any {
		m := root
		for _, k := range path {
			next, ok := m[k].(map[string]any)
			if !ok {
				next = map[string]any{}
				m[k] = next
			}
			m = next
		}
		return m
	}
	for i, c := range all {
		switch {
		case values[i] == nil:
		case len(c.path) == 0:
			return values[i], nil
		default:
			last := len(c.path) - 1
			at(c.path[:last])[c.path[last]] = values[i]
		}
	}
	if len(f.objects) == 0 {
		return nil, &errForm{"Give an answer."} // a lone value, left out
	}
	for _, o := range f.objects {
		if o.required && (len(o.path) < 2 || root[o.path[0]] != nil) {
			at(o.path)
		}
	}
	v, err := json.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("encode the answer: %w", err)
	}
	return v, nil
}

// read takes the control's value, nil for none.
func (c *control) read(form url.Values) (json.RawMessage, error) {
	switch typed := form.Get(c.Field); c.Kind {
	case controlChoice:
		return c.choose(typed)
	case controlNumber:
		return c.number(typed)
	default:
		return c.text(form, typed)
	}
}

func (c *control) choose(typed string) (json.RawMessage, error) {
	if typed == "" {
		if c.Required {
			return nil, &errForm{fmt.Sprintf("Choose an answer for %q.", c.Label)}
		}
		return nil, nil //nolint:nilnil // no value is no error
	}
	i, err := strconv.Atoi(typed)
	if err != nil || i < 0 || i >= len(c.Options) {
		return nil, &refusal{"the form has an unknown choice", http.StatusBadRequest}
	}
	c.Options[i].Chosen = true
	return c.Options[i].value, nil
}

func (c *control) number(typed string) (json.RawMessage, error) {
	c.Text = typed
	n := strings.TrimSpace(typed)
	switch {
	case n == "" && c.Required:
		return nil, &errForm{fmt.Sprintf("Give a number for %q.", c.Label)}
	case n == "":
		return nil, nil //nolint:nilnil // no value is no error
	case !json.Valid([]byte(n)) || n[0] != '-' && (n[0] < '0' || n[0] > '9'):
		return nil, &errForm{fmt.Sprintf("%q is not a number: write one like 1204.50, without commas.", c.Label)}
	}
	return json.RawMessage(n), nil
}

func (c *control) text(form url.Values, typed string) (json.RawMessage, error) {
	c.Text = lines(typed)
	c.Empty = form.Has(c.EmptyField())
	switch {
	case c.Text != "" && c.Empty:
		return nil, &errForm{fmt.Sprintf("%q has text and is marked to be sent empty: choose one.", c.Label)}
	case c.Text == "" && !c.Required && !c.Empty:
		return nil, nil //nolint:nilnil // left out
	}
	v, err := json.Marshal(c.Text)
	if err != nil {
		return nil, fmt.Errorf("encode the answer: %w", err)
	}
	return v, nil
}

// lines gives a text area's content its line ends back: a browser sends
// them as CRLF.
func lines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
