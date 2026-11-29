package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ashiqfardus/claude-sessions-sync/internal/archive"
)

// A deleting run that carries a preview which no longer holds must delete nothing and say
// why, through the panel's own route.
const changedSentence = "Things changed while this waited. Preview again."

func TestPanelCleanStalePlanDeletesNothing(t *testing.T) {
	claudeDir, dest := dupFixture(t, false)
	if err := archive.SaveConfig(claudeDir, archive.Config{Destination: dest}); err != nil {
		t.Fatal(err)
	}
	before := tree(t, dest)
	u, cookie := actionPanel(t, claudeDir)
	st := runAction(t, u, cookie, "clean", map[string]any{"yes": true, "planHash": "stale"})
	if st.OK || st.Error != changedSentence {
		t.Fatalf("ok = %v, error = %q, want a refusal saying %q\n%v", st.OK, st.Error, changedSentence, st.Lines)
	}
	if got := tree(t, dest); len(got) != len(before) {
		t.Errorf("the archive changed: %d files before, %d after", len(before), len(got))
	}
	if _, err := os.Stat(filepath.Join(archive.ProjectsDir(dest), "B", cleanID+".jsonl")); err != nil {
		t.Error("the duplicate copy in B is gone")
	}
}

func TestPanelPruneStaleExpectDeletesNothing(t *testing.T) {
	claudeDir, dest := pruneFixture(t)
	before := tree(t, dest)
	u, cookie := actionPanel(t, claudeDir)
	stale := []map[string]any{{"id": oldWeb, "lastAt": time.Now().UTC().Format(time.RFC3339), "size": 1}}
	st := runAction(t, u, cookie, "prune", map[string]any{"ids": []string{oldWeb}, "yes": true, "expect": stale})
	if st.OK || st.Error != changedSentence {
		t.Fatalf("ok = %v, error = %q, want a refusal saying %q\n%v", st.OK, st.Error, changedSentence, st.Lines)
	}
	after := tree(t, dest)
	for p, c := range before {
		if after[p] != c {
			t.Errorf("%s changed or is gone", p)
		}
	}
}
