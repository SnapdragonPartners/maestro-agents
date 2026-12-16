package standalone

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/SnapdragonPartners/maestro-agents/agent"
)

// A file replaced between its lookup and its open is a failure to try
// again, not an input that is not found, which would end the run.
func TestReplacedInputIsTriedAgain(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "looked-up"), "x")
	writeFile(t, filepath.Join(dir, "opened"), "x")
	fi, err := os.Lstat(filepath.Join(dir, "looked-up"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(dir, "opened"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	err = isFile(f, fi, "a.txt")
	if err == nil {
		t.Fatal("another file was accepted")
	}
	if _, err = classifyInputOpen(nil, err); errors.Is(err, agent.ErrInputNotFound) {
		t.Fatalf("a replaced file is %v", err)
	}
}

// Validating a workspace's configuration checks the names in
// credentials.env and reads none of the variables they name.
func TestWorkspaceValidateReadsNoCredential(t *testing.T) {
	p := wsProgram(newWSAgent())
	p.getenv = func(name string) string {
		t.Errorf("Validate read %s", name)
		return ""
	}
	c := &WorkspaceConfig{Agents: map[string]AgentConfig{"a": {AgentType: "reader", Trigger: AgentTrigger{Kind: "folder"}}}}
	c.Credentials.Env = map[string]string{"model": "MODEL_KEY"}
	if err := c.Validate(&p); err != nil {
		t.Fatal(err)
	}
}
