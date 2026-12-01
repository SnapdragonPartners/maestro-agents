package agent

import (
	"strings"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/store"
)

// A tail's artifact_published entry is recovered only after a result in
// its turn's step; recovery refuses any other (ADR 0029, item 4), as it
// refuses a call entry outside its turn's step.
func TestTailRefusesStrayPublication(t *testing.T) {
	payload := []byte(`{"name":"a.csv","media_type":"text/csv","digest":"d","size":1}`)
	entry := func(step uint64) *store.Entry {
		return &store.Entry{Kind: EntryArtifactPublished, Step: step, Payload: payload}
	}
	withResult := func() *tailFold {
		return &tailFold{used: &Consumption{}, turn: &tailTurn{step: 3, results: map[int]ResultEntry{0: {}}}}
	}
	for _, tc := range []struct {
		name string
		f    *tailFold
		step uint64
		want string
	}{
		{"no turn", &tailFold{used: &Consumption{}}, 3, "no result before it"},
		{"no result", &tailFold{used: &Consumption{}, turn: &tailTurn{step: 3}}, 3, "no result before it"},
		{"another step", withResult(), 4, "the turn is step 3"},
	} {
		if err := tc.f.add(entry(tc.step)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: add = %v, want an error containing %q", tc.name, err, tc.want)
		}
		if len(tc.f.published) != 0 {
			t.Errorf("%s: published %v, want none", tc.name, tc.f.published)
		}
	}
	f := withResult()
	if err := f.add(entry(3)); err != nil || len(f.published) != 1 || f.published[0].Name != "a.csv" {
		t.Fatalf("add = %v, published %v; want a.csv", err, f.published)
	}
}
