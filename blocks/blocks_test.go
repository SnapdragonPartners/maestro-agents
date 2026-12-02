package blocks_test

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/blocks"
)

var (
	digestA = strings.Repeat("a", 64)
	digestB = strings.Repeat("b", 64)
)

func table(perRow bool) blocks.Block {
	return blocks.Block{
		Type: blocks.TypeTable, ID: "records", AnswerPerRow: perRow,
		Columns: []blocks.Column{{ID: "investor", Label: "Investor"}, {ID: "ending", Label: "Ending", Align: blocks.AlignRight}},
		Rows: []blocks.Row{
			{ID: "rec-03", Cells: map[string]string{"investor": "RMS Trust", "ending": "1,204,550.00"}, Citations: []string{"c1"}},
			{ID: "rec-04", Cells: map[string]string{"investor": "Keel LP"}},
		},
	}
}

func valid() []blocks.Block {
	return []blocks.Block{
		blocks.Text("Three records failed check 4."),
		blocks.Fields(blocks.Field{Label: "Fund", Value: "Keelson Partners III"}, blocks.Field{Label: "Note", Value: ""}),
		table(true),
		blocks.List("Unmatched account 4410", "Unmatched account 4415"),
		blocks.Code("go", "fmt.Println()"),
		blocks.CodeArtifact("diff", digestB),
		blocks.Citation("c1", &blocks.Source{Artifact: digestA, Page: 3, Boxes: [][4]float64{{72, 410.5, 188.2, 422}}}),
		blocks.Citation("c2", &blocks.Source{Document: "sharepoint:item:01ABC"}),
		{Type: blocks.TypeCitation, ID: "c3", Label: "Report", Source: &blocks.Source{URL: "https://example.com/report"}},
		blocks.Citation("c4", &blocks.Source{Artifact: digestB}),
	}
}

func TestValidBody(t *testing.T) {
	arts, perRow, err := blocks.Validate(valid())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(arts, []string{digestB, digestA}) {
		t.Fatalf("artifacts = %v, want b then a, without repeats", arts)
	}
	if len(perRow) != 1 || perRow[0].Table != "records" || !slices.Equal(perRow[0].Rows, []string{"rec-03", "rec-04"}) {
		t.Fatalf("perRow = %+v", perRow)
	}
	if _, _, err := blocks.Validate(nil); err != nil {
		t.Fatalf("an empty body: %v", err)
	}
}

func TestBodyRoundTripsThroughJSON(t *testing.T) {
	raw, err := json.Marshal(valid())
	if err != nil {
		t.Fatal(err)
	}
	var back []blocks.Block
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if _, _, err := blocks.Validate(back); err != nil {
		t.Fatalf("decoded body: %v", err)
	}
	again, _ := json.Marshal(back)
	if string(again) != string(raw) {
		t.Fatalf("round trip changed the body:\n%s\n%s", raw, again)
	}
}

func TestInvalidBodies(t *testing.T) {
	with := func(f func(b []blocks.Block) []blocks.Block) []blocks.Block { return f(valid()) }
	cases := map[string][]blocks.Block{
		"unknown type":            {{Type: "image"}},
		"field of another type":   {{Type: blocks.TypeText, Text: "x", Items: []string{"y"}}},
		"empty text":              {blocks.Text("")},
		"invalid UTF-8":           {blocks.Text("\xff")},
		"no fields":               {{Type: blocks.TypeFields, Fields: []blocks.Field{}}},
		"empty label":             {blocks.Fields(blocks.Field{Label: "", Value: "v"})},
		"empty list":              {{Type: blocks.TypeList, Items: []string{}}},
		"empty item":              {blocks.List("a", "")},
		"code with both":          {{Type: blocks.TypeCode, Text: "x", Artifact: digestA}},
		"code with neither":       {{Type: blocks.TypeCode, Language: "go"}},
		"code bad digest":         {blocks.CodeArtifact("diff", "ABC")},
		"table without id":        {func() blocks.Block { b := table(false); b.ID = ""; return b }()},
		"table bad id":            {func() blocks.Block { b := table(false); b.ID = "a b"; return b }()},
		"table no columns":        {func() blocks.Block { b := table(false); b.Columns = nil; return b }()},
		"repeated column":         {func() blocks.Block { b := table(false); b.Columns[1].ID = "investor"; return b }()},
		"bad align":               {func() blocks.Block { b := table(false); b.Columns[0].Align = "justify"; return b }()},
		"repeated row":            {func() blocks.Block { b := table(false); b.Rows[1].ID = "rec-03"; return b }()},
		"undeclared column":       {func() blocks.Block { b := table(false); b.Rows[1].Cells["x"] = "1"; return b }()},
		"missing citation":        {table(false)},
		"per row without rows":    {func() blocks.Block { b := table(true); b.Rows = nil; return b }()},
		"repeated block id":       with(func(b []blocks.Block) []blocks.Block { b[7].ID = "c1"; return b }),
		"citation id is table's":  with(func(b []blocks.Block) []blocks.Block { b[7].ID = "records"; return b }),
		"citation no source":      {{Type: blocks.TypeCitation, ID: "c"}},
		"citation two sources":    {blocks.Citation("c", &blocks.Source{Document: "d", URL: "https://x.y"})},
		"citation no sources":     {blocks.Citation("c", &blocks.Source{})},
		"page on a url":           {blocks.Citation("c", &blocks.Source{URL: "https://x.y", Page: 1})},
		"boxes without page":      {blocks.Citation("c", &blocks.Source{Artifact: digestA, Boxes: [][4]float64{{0, 0, 1, 1}}})},
		"negative page":           {blocks.Citation("c", &blocks.Source{Artifact: digestA, Page: -1})},
		"inverted box":            {blocks.Citation("c", &blocks.Source{Artifact: digestA, Page: 1, Boxes: [][4]float64{{5, 0, 1, 1}}})},
		"infinite box":            {blocks.Citation("c", &blocks.Source{Artifact: digestA, Page: 1, Boxes: [][4]float64{{0, 0, math.Inf(1), 1}}})},
		"relative url":            {blocks.Citation("c", &blocks.Source{URL: "/report"})},
		"file url":                {blocks.Citation("c", &blocks.Source{URL: "file:///etc/passwd"})},
		"uppercase digest":        {blocks.Citation("c", &blocks.Source{Artifact: strings.Repeat("A", 64)})},
		"too many blocks":         slices.Repeat([]blocks.Block{blocks.Text("x")}, blocks.MaxBlocks+1),
		"too many columns":        {func() blocks.Block { b := table(false); b.Rows = nil; b.Columns = manyColumns(); return b }()},
		"too many rows":           {func() blocks.Block { b := table(false); b.Rows = manyRows(); return b }()},
		"id too long":             {blocks.Citation(strings.Repeat("c", blocks.MaxID+1), &blocks.Source{Document: "d"})},
		"list on a citation":      {{Type: blocks.TypeCitation, ID: "c", Source: &blocks.Source{Document: "d"}, Items: []string{"x"}}},
		"answer_per_row on text":  {{Type: blocks.TypeText, Text: "x", AnswerPerRow: true}},
		"label on a code block":   {{Type: blocks.TypeCode, Text: "x", Label: "l"}},
		"empty document citation": {blocks.Citation("c", &blocks.Source{Document: ""})},
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := blocks.Validate(body); !errors.Is(err, blocks.ErrInvalid) {
				t.Fatalf("Validate = %v, want ErrInvalid", err)
			}
		})
	}
}

func manyColumns() []blocks.Column {
	var out []blocks.Column
	for i := range blocks.MaxColumns + 1 {
		out = append(out, blocks.Column{ID: "c" + strings.Repeat("x", i%10) + string(rune('a'+i%26)) + string(rune('a'+i/26)), Label: "L"})
	}
	return out
}

func manyRows() []blocks.Row {
	var out []blocks.Row
	for i := range blocks.MaxRows + 1 {
		out = append(out, blocks.Row{ID: "r" + strings.Repeat("0", 4) + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26)) + string(rune('a'+i/676))})
	}
	return out
}
