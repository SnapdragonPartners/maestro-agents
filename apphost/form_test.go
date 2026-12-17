package apphost

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/blocks"
)

// Which schemas get controls, and the answers those make.
func TestAnswerFormSchemas(t *testing.T) {
	many := make([]string, 0, maxControls+1)
	for i := range maxControls + 1 {
		many = append(many, fmt.Sprintf(`"p%d":{"type":"string"}`, i))
	}
	perRow := []blocks.Block{{Type: blocks.TypeTable, ID: "t", AnswerPerRow: true, Rows: []blocks.Row{{ID: "a"}, {ID: "b"}}}}
	for name, c := range map[string]struct {
		schema string
		body   []blocks.Block
		form   url.Values
		want   string // "" for the raw form
	}{
		"a lone choice":        {schema: `{"enum":["yes",1,null,""]}`, form: url.Values{"v4": {"1"}}, want: `1`},
		"a lone string":        {schema: `{"type":"string"}`, form: url.Values{"v1": {""}}, want: `""`},
		"a const":              {schema: `{"const":"ok"}`, form: url.Values{"v1": {"0"}}, want: `"ok"`},
		"nothing required":     {schema: `{"type":"object","properties":{"s":{"type":"string"}}}`, form: url.Values{"v1": {""}}, want: `{}`},
		"empty on purpose":     {schema: `{"type":"object","properties":{"s":{"type":"string"}}}`, form: url.Values{"v1": {""}, "v1e": {"1"}}, want: `{"s":""}`},
		"a required blank":     {schema: `{"type":"object","required":["s"],"properties":{"s":{"type":"string"}}}`, form: url.Values{"v1": {""}}, want: `{"s":""}`},
		"an exact number":      {schema: `{"type":"object","properties":{"n":{"type":"number"}}}`, form: url.Values{"v1": {" 12345678901234567890.10 "}}, want: `{"n":12345678901234567890.10}`},
		"rows, untyped":        {schema: `{"properties":{"t":{"properties":{"a":{"type":"boolean"},"b":{"type":"boolean"}}}}}`, body: perRow, form: url.Values{"v4": {"1"}}, want: `{"t":{"b":false}}`},
		"rows left out":        {schema: `{"properties":{"t":{"properties":{"a":{"type":"boolean"},"b":{"type":"boolean"}}}}}`, body: perRow, want: `{}`},
		"rows required, blank": {schema: `{"required":["t"],"properties":{"t":{"properties":{"a":{"type":"boolean"},"b":{"type":"boolean"}}}}}`, body: perRow, want: `{"t":{}}`},

		"optional table, required text, untouched": {schema: `{"properties":{"t":{"required":["a"],"properties":{"a":{"type":"string"},"b":{"type":"string"}}}}}`, body: perRow, form: url.Values{"v1": {""}, "v2": {""}}, want: `{}`},
		"optional table, its text blank":           {schema: `{"properties":{"t":{"required":["a"],"properties":{"a":{"type":"string"},"b":{"type":"string"}}}}}`, body: perRow, form: url.Values{"v1": {""}, "v2": {"x"}}, want: `{"t":{"a":"","b":"x"}}`},
		"optional table, empty on purpose":         {schema: `{"properties":{"t":{"required":["a"],"properties":{"a":{"type":"string"},"b":{"type":"string"}}}}}`, body: perRow, form: url.Values{"v1": {""}, "v1e": {"1"}}, want: `{"t":{"a":""}}`},
		"optional row, required choice, untouched": {schema: `{"required":["t"],"properties":{"t":{"properties":{"a":{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"},"n":{"type":"number"}}},"b":{"type":"boolean"}}}}}`, body: perRow, want: `{"t":{}}`},

		"zero spelled 0.0": {schema: `{"properties":{"t":{"required":["a"],"properties":{"a":{"type":"string","minLength":0.0,"maxLength":0}}}}}`, body: perRow, form: url.Values{"v1": {""}, "v1e": {"1"}}, want: `{"t":{"a":""}}`},

		"untyped, no table":      {schema: `{"properties":{"s":{"type":"string"}}}`},
		"a boolean schema":       {schema: `true`},
		"an array":               {schema: `{"type":"array","items":{"type":"string"}}`},
		"a type list":            {schema: `{"type":["string","null"]}`},
		"a deeper object":        {schema: `{"type":"object","properties":{"o":{"type":"object","properties":{"s":{"type":"string"}}}}}`},
		"an enum of objects":     {schema: `{"enum":[{"a":1}]}`},
		"an unlisted required":   {schema: `{"type":"object","required":["x"],"properties":{"s":{"type":"string"}}}`},
		"no properties":          {schema: `{"type":"object"}`},
		"an object with a const": {schema: `{"type":"object","const":{"s":"x"},"properties":{"s":{"type":"string"}}}`},
		"too many":               {schema: `{"type":"object","properties":{` + strings.Join(many, ",") + `}}`},
	} {
		f := newAnswerForm(json.RawMessage(c.schema), c.body, false)
		if f.Raw != (c.want == "") || f.Only != f.Raw {
			t.Errorf("%s: raw %v, only %v", name, f.Raw, f.Only)
			continue
		}
		if f.Raw {
			continue
		}
		got, err := f.read(c.form)
		if err != nil || string(got) != c.want {
			t.Errorf("%s = %s, %v; want %s", name, got, err, c.want)
		}
	}
	f := newAnswerForm(json.RawMessage(`{"type":"string"}`), nil, true)
	if !f.Raw || f.Only {
		t.Fatalf("asked for raw = %+v", f)
	}
	if v, err := f.read(url.Values{fieldRaw: {" [1, 2]\r\n"}}); err != nil || string(v) != "[1, 2]" {
		t.Fatalf("raw = %s, %v", v, err)
	}
	if _, err := f.read(url.Values{fieldRaw: {"{"}}); err == nil {
		t.Fatal("what is not JSON was taken")
	}
}

// Choices that send different values never look alike.
func TestChoicesLookDifferent(t *testing.T) {
	for schema, want := range map[string]string{
		`{"enum":["1",1,"a","a ","null",null,"b"]}`:                              `"1" | 1 | "a" | "a " | "null" | null | "b"`,
		`{"enum":["1",1,"\"1\""]}`:                                               `"1" | 1 | "\"1\""`,
		`{"enum":["Caf\u00e9","Cafe\u0301","Agree","Agree\u034f","\u0410gree"]}`: "Caf\u00e9" + `("Caf\u00e9") | ` + "Cafe\u0301" + `("Cafe\u0301") | Agree | ` + "Agree\u034f" + `("Agree\u034f") | ` + "\u0410gree" + `("\u0410gree")`,
		`{"enum":["a","b c",2]}`:                                                 `a | b c | 2`,
		`{"type":"object","properties":{"x":{"enum":["No answer","x"]}}}`:        `"No answer" | "x"`,
	} {
		f := newAnswerForm(json.RawMessage(schema), nil, false)
		var got []string
		for _, o := range f.Controls[0].Options {
			label := o.Label
			if o.Code != "" {
				label += "(" + o.Code + ")"
			}
			got = append(got, label)
		}
		if strings.Join(got, " | ") != want {
			t.Errorf("%s: labels = %v, want %s", schema, got, want)
		}
	}
	// Needed only if the rest of its row is filled in, and then needed.
	body := []blocks.Block{{Type: blocks.TypeTable, ID: "t", AnswerPerRow: true, Rows: []blocks.Row{{ID: "a"}}}}
	f := newAnswerForm(json.RawMessage(`{"properties":{"t":{"properties":{"a":{"type":"object","required":["ok"],"properties":{"ok":{"type":"boolean"},"n":{"type":"number"}}}}}}}`), body, false)
	if _, err := f.read(url.Values{"v3": {"2"}}); err == nil || !strings.Contains(err.Error(), `"ok"`) {
		t.Errorf("a row half filled in = %v", err)
	}
}

// What was entered is kept as JSON too, mistakes and all, for a page that
// cannot show the controls again.
func TestFormKeepsADraft(t *testing.T) {
	f := newAnswerForm(json.RawMessage(`{"type":"object","required":["v"],"properties":{"v":{"enum":["a","b"]},"n":{"type":"number"},"s":{"type":"string"}}}`), nil, false)
	if _, err := f.read(url.Values{"v3": {"1,2"}, "v4": {"typed"}}); err == nil {
		t.Fatal("mistakes were taken")
	}
	if f.Text != `{"n":"1,2","s":"typed"}` {
		t.Fatalf("the draft = %s", f.Text)
	}
}
