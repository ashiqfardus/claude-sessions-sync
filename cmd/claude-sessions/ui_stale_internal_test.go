package main

import (
	"os"
	"path/filepath"
	"strings"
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

// withFingerprint adds what the page's preview would send to a deleting body for clean or
// prune: planHash, or expect. Any other body is returned as it is.
func withFingerprint(t *testing.T, root, action string, body map[string]any) map[string]any {
	t.Helper()
	if body["yes"] != true {
		return body
	}
	out := map[string]any{}
	for k, v := range body {
		out[k] = v
	}
	switch action {
	case "clean":
		res, err := runClean(quietStreams(), cleanOpts{ClaudeDir: root})
		if err != nil {
			t.Fatal(err)
		}
		out["planHash"] = res.PlanHash
	case "prune":
		o := pruneOpts{ClaudeDir: root}
		for _, id := range body["ids"].([]string) {
			o.IDs = append(o.IDs, id)
		}
		res, err := runPrune(quietStreams(), o)
		if err != nil {
			t.Fatal(err)
		}
		expect := []pruneExpect{}
		for _, it := range res.Plan.Remove {
			expect = append(expect, pruneExpect{ID: it.ID, LastAt: it.LastAt, Size: it.Size})
		}
		out["expect"] = expect
	}
	return out
}

// A preview is named for looking, a delete for deleting, in the answer the toast and Recent show.
func TestPreviewLabelsAreLookLabels(t *testing.T) {
	claudeDir, _ := pruneFixture(t)
	u, cookie := actionPanel(t, claudeDir)
	for _, c := range []struct{ action, body, want string }{
		{"prune", `{"ids":["` + oldWeb + `"]}`, "Preview deleting conversations"},
		{"clean", `{}`, "Check duplicate copies"},
		{"backup", `{"dryRun":true}`, "Preview backup file"},
	} {
		if got := runPlacedBody(t, u, cookie, c.action, c.body).Label; got != c.want {
			t.Errorf("%s %s labelled %q, want %q", c.action, c.body, got, c.want)
		}
		waitUntil(t, "idle", func() bool { return !u.jobs.Busy() })
	}
}

// A panel delete with no preview fingerprint is refused, and deletes nothing.
func TestPanelDeleteWithoutFingerprintIsRefused(t *testing.T) {
	claudeDir, dest := pruneFixture(t)
	before := tree(t, dest)
	u, cookie := actionPanel(t, claudeDir)
	for _, c := range []struct {
		action string
		body   string
	}{
		{"prune", `{"ids":["` + oldWeb + `"],"yes":true}`},
		{"prune", `{"ids":["` + oldWeb + `"],"yes":true,"expect":[]}`},
		{"prune", `{"olderThanDays":30,"yes":true}`},
		{"prune", `{"ids":["` + oldWeb + `"],"yes":true,"expect":[{"id":"someone-else"}]}`},
		{"prune", `{"ids":["` + oldWeb + `","` + oldWeb + `x"],"yes":true,"expect":[{"id":"` + oldWeb + `"}]}`},
		{"clean", `{"yes":true}`},
		{"clean", `{"yes":true,"planHash":""}`},
	} {
		resp, text := postRun(t, u, cookie, c.action, c.body)
		if resp.StatusCode != 400 || !strings.Contains(text, `"Preview again."`) {
			t.Errorf("%s %s gave %d %s, want a 400 saying Preview again.", c.action, c.body, resp.StatusCode, text)
		}
	}
	after := tree(t, dest)
	for p, c := range before {
		if after[p] != c {
			t.Errorf("%s changed or is gone", p)
		}
	}
	// A preview, and the CLI's own --yes, are not asked for one.
	if st := runAction(t, u, cookie, "prune", map[string]any{"ids": []string{oldWeb}}); !st.OK {
		t.Errorf("a preview was refused: %s", st.Error)
	}
	if _, err := runPrune(quietStreams(), pruneOpts{ClaudeDir: claudeDir, IDs: []string{oldWeb}, Yes: true}); err != nil {
		t.Errorf("the CLI's prune --yes was refused: %v", err)
	}
}
