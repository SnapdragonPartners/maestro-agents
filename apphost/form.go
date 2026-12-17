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
	Rows map[string]map[string][]*control
	// Text is the JSON typed, or what was entered in the controls as JSON,
	// for when they cannot be shown again.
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
	n int
	// Required says the schema asks for it wherever the object it is in is
	// given, and Sometimes that the object itself may be left out: it is
	// then needed only if something else in the object was entered.
	Required, Sometimes bool
	// CanBeEmpty offers to send "" for a text left blank, where a blank is
	// left out; Empty is that offer taken.
	CanBeEmpty, Empty bool
}

type option struct {
	// Code is a string's exact characters, for one that is not all ASCII.
	Label, Code string
	value       json.RawMessage
	Chosen      bool
}

// EmptyField is the field of the control's send-as-empty box.
func (c *control) EmptyField() string { return c.Field + fieldEmpty }

// Must says the answer cannot do without it.
func (c *control) Must() bool { return c.Required && !c.Sometimes }

// object is an object of the answer: given if something in it was entered,
// or if the schema requires it of an object that is given.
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

// optional reports whether an object on a value's path may be left out.
func (b *formBuilder) optional(path []string) bool {
	return slices.ContainsFunc(b.f.objects, func(o object) bool {
		return !o.required && len(o.path) < len(path) && slices.Equal(o.path, path[:len(o.path)])
	})
}

// scalar draws one value: a choice for an enum, a const or a boolean, or a
// text or a number to type.
func (b *formBuilder) scalar(n *node, path []string, name string, required bool) (*control, bool) {
	c := &control{path: path, Label: name, Help: n.str("description"), Required: required, Sometimes: b.optional(path)}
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
		var least float64 // JSON spells zero in more ways than one
		_ = json.Unmarshal(n.kw["minLength"], &least)
		c.CanBeEmpty = !c.Must() && least <= 0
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
	c.tellApart()
	if c.Kind == "" {
		return nil, false // an empty enum
	}
	b.n += max(1, len(c.Options))
	c.n, c.Field = b.n, fieldValue+strconv.Itoa(b.n)
	return c, true
}

// scalarLabel shows a value to choose: a string as it is if its spaces can
// be counted and its characters seen, and anything else as JSON, whose
// quotes say it is a string.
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
		return strconv.QuoteToASCII(s), true
	}
	return s, true
}

// noAnswer is the choice of a choice that may be left out.
const noAnswer = "No answer"

// tellApart makes options that send different values look different, so the
// person sees which they send. Two ASCII labels alike, such as "1" and 1,
// or one like noAnswer, have every string of the choice quoted. Beyond
// ASCII, letters can be drawn alike, or not drawn at all, in more ways than
// a rule here could list: a string that is not all ASCII always shows its
// exact characters beside it.
func (c *control) tellApart() {
	seen := map[string]bool{noAnswer: !c.Must()}
	alike := false
	for i := range c.Options {
		alike = alike || seen[c.Options[i].Label]
		seen[c.Options[i].Label] = true
	}
	for i := range c.Options {
		o := &c.Options[i]
		var s string
		if v := bytes.TrimSpace(o.value); v[0] != '"' || json.Unmarshal(v, &s) != nil {
			continue
		}
		exact := strconv.QuoteToASCII(s)
		if alike {
			o.Label = exact
		}
		if o.Label != exact && strings.ContainsFunc(s, func(r rune) bool { return r > unicode.MaxASCII }) {
			o.Code = exact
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
	given := f.given(all, form)
	errs := make([]error, 0, len(all))
	values := make([]json.RawMessage, len(all))
	draft := make([]json.RawMessage, len(all))
	for i, c := range all {
		v, err := c.read(form, c.Required && (len(c.path) == 0 || given[pathKey(c.path[:len(c.path)-1])]))
		values[i], draft[i] = v, v
		if err != nil && c.Text != "" {
			draft[i], _ = encode(c.Text)
		}
		errs = append(errs, err)
	}
	if text, derr := f.build(all, draft, given); derr == nil {
		f.Text = string(text)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err //nolint:wrapcheck // each is the form's own
	}
	return f.build(all, values, given)
}

// pathKey is a path as a map's key.
func pathKey(path []string) string { return strings.Join(path, "\x00") }

// given are the objects the answer has, by path. The objects are listed
// each after the one it is in.
func (f *answerForm) given(all []*control, form url.Values) map[string]bool {
	entered := map[string]bool{}
	for _, c := range all {
		if c.entered(form) {
			for n := range c.path {
				entered[pathKey(c.path[:n])] = true
			}
		}
	}
	out := map[string]bool{}
	for _, o := range f.objects {
		in := len(o.path) == 0 || out[pathKey(o.path[:len(o.path)-1])]
		out[pathKey(o.path)] = in && (o.required || entered[pathKey(o.path)])
	}
	return out
}

// entered reports whether the person gave the control anything.
func (c *control) entered(form url.Values) bool {
	typed := form.Get(c.Field)
	if c.Kind == controlNumber {
		typed = strings.TrimSpace(typed)
	}
	return typed != "" || form.Has(c.EmptyField())
}

// build assembles the answer: each value at its path, in the objects given.
func (f *answerForm) build(all []*control, values []json.RawMessage, given map[string]bool) (json.RawMessage, error) {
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
		if given[pathKey(o.path)] {
			at(o.path)
		}
	}
	v, err := encode(root)
	if err != nil {
		return nil, fmt.Errorf("encode the answer: %w", err)
	}
	return v, nil
}

// read takes the control's value, nil for none, which required refuses.
func (c *control) read(form url.Values, required bool) (json.RawMessage, error) {
	switch typed := form.Get(c.Field); c.Kind {
	case controlChoice:
		return c.choose(typed, required)
	case controlNumber:
		return c.number(typed, required)
	default:
		return c.text(form, typed, required)
	}
}

func (c *control) choose(typed string, required bool) (json.RawMessage, error) {
	if typed == "" {
		if required {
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

func (c *control) number(typed string, required bool) (json.RawMessage, error) {
	c.Text = typed
	n := strings.TrimSpace(typed)
	switch {
	case n == "" && required:
		return nil, &errForm{fmt.Sprintf("Give a number for %q.", c.Label)}
	case n == "":
		return nil, nil //nolint:nilnil // no value is no error
	case !json.Valid([]byte(n)) || n[0] != '-' && (n[0] < '0' || n[0] > '9'):
		return nil, &errForm{fmt.Sprintf("%q is not a number: write one like 1204.50, without commas.", c.Label)}
	}
	return json.RawMessage(n), nil
}

func (c *control) text(form url.Values, typed string, required bool) (json.RawMessage, error) {
	c.Text = lines(typed)
	c.Empty = form.Has(c.EmptyField())
	switch {
	case c.Text != "" && c.Empty:
		return nil, &errForm{fmt.Sprintf("%q has text and is marked to be sent empty: choose one.", c.Label)}
	case c.Text == "" && !required && !c.Empty:
		return nil, nil //nolint:nilnil // left out
	}
	v, err := encode(c.Text)
	if err != nil {
		return nil, fmt.Errorf("encode the answer: %w", err)
	}
	return v, nil
}

// encode is json.Marshal without its escapes for HTML, which make some
// characters six bytes and would count against the answer's size.
func encode(v any) (json.RawMessage, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err //nolint:wrapcheck // the caller says what it encodes
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// lines gives a text area's content its line ends back: a browser sends
// them as CRLF.
func lines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
