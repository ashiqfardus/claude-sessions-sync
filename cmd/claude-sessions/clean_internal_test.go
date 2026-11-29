package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ashiqfardus/claude-sessions-sync/internal/archive"
)

const cleanID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The last check before deleting: a copy and the one it is kept in must be two.
func TestVerifyNeverKeepsACopyForItself(t *testing.T) {
	dest := t.TempDir()
	writeFile(t, filepath.Join(archive.ProjectsDir(dest), "B", cleanID+".jsonl"), `{"type":"user","uuid":"u1"}`+"\n")
	for _, in := range []string{"B", "b"} {
		if err := (dupCopy{Bucket: "B", ID: cleanID, In: in}).verify(dest); err == nil {
			t.Errorf("verify let B's copy be deleted for %s's, the same file", in)
		}
	}
}

// On a case-sensitive drive a second file, its id in capitals, made the one real copy
// look held by itself; so did a planted bucket named as a listed one in another case.
func TestCleanLeavesASessionWhoseBucketIsNamedTwice(t *testing.T) {
	for _, twin := range []struct{ bucket, id string }{
		{"B", strings.ToUpper(cleanID)},
		{"b", cleanID},
	} {
		dest := t.TempDir()
		projects := archive.ProjectsDir(dest)
		if err := os.MkdirAll(projects, 0o755); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			_ = exec.Command("fsutil.exe", "file", "setCaseSensitiveInfo", projects, "enable").Run()
		}
		if err := os.MkdirAll(filepath.Join(projects, "B"), 0o755); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS == "windows" {
			_ = exec.Command("fsutil.exe", "file", "setCaseSensitiveInfo", filepath.Join(projects, "B"), "enable").Run()
		}
		own := filepath.Join(projects, "B", cleanID+".jsonl")
		writeFile(t, own, `{"type":"user","uuid":"u1"}`+"\n"+`{"type":"assistant","uuid":"m1"}`+"\n")
		planted := filepath.Join(projects, twin.bucket, twin.id+".jsonl")
		if twin.bucket != "B" {
			_ = os.Mkdir(filepath.Dir(planted), 0o755)
		}
		if _, err := os.Stat(planted); err == nil {
			t.Skip("this drive is not case-sensitive")
		}
		writeFile(t, planted, `{"type":"user","uuid":"u1"}`+"\n"+`{"type":"assistant","uuid":"m1"}`+"\n"+`{"type":"assistant","uuid":"zz"}`+"\n")
		writeFile(t, filepath.Join(archive.ManifestDir(dest), "M.json"), `{"machine":"M","skipsHeld":true,"projects":{"B":{"path":"/x"}}}`)

		if plan := planClean(dest, io.Discard); len(plan.Remove) > 0 {
			t.Errorf("%s/%s: clean would delete %+v", twin.bucket, twin.id, plan.Remove)
		}
	}
}

// dupFixture archives a session in A and, in whole, in B (and C when withC), so clean
// would delete B's copy.
func dupFixture(t *testing.T, withC bool) (claudeDir, dest string) {
	t.Helper()
	t.Setenv("CLAUDE_SESSIONS_MACHINE", "LAP-1")
	root := t.TempDir()
	claudeDir, dest = filepath.Join(root, ".claude"), filepath.Join(root, "archive")
	turns := `{"type":"user","uuid":"u1","timestamp":"2026-08-30T09:00:00.000Z"}` + "\n" +
		`{"type":"assistant","uuid":"m1","timestamp":"2026-08-30T09:00:01.000Z"}` + "\n"
	writeFile(t, filepath.Join(archive.ProjectsDir(dest), "A", cleanID+".jsonl"),
		turns+`{"type":"assistant","uuid":"m2","timestamp":"2026-08-30T09:00:02.000Z"}`+"\n")
	writeFile(t, filepath.Join(archive.ProjectsDir(dest), "B", cleanID+".jsonl"), turns)
	buckets := `"A":{"path":"/x/a"},"B":{"path":"/x/b"}`
	if withC {
		writeFile(t, filepath.Join(archive.ProjectsDir(dest), "C", cleanID+".jsonl"), turns)
		buckets += `,"C":{"path":"/x/c"}`
	}
	writeFile(t, filepath.Join(archive.ManifestDir(dest), "LAP-1.json"),
		`{"machine":"LAP-1","skipsHeld":true,"honorsDeleted":true,"projects":{`+buckets+`}}`)
	return claudeDir, dest
}

func TestPlanHashStable(t *testing.T) {
	a := dupCopy{Bucket: "B", ID: cleanID, In: "A", Size: 10}
	b := dupCopy{Bucket: "C", ID: cleanID, In: "A", Size: 20}
	h := planHash(cleanPlan{Remove: []dupCopy{a, b}})
	if len(h) != 64 {
		t.Fatalf("hash %q is not a hex SHA-256", h)
	}
	if got := planHash(cleanPlan{Remove: []dupCopy{b, a}}); got != h {
		t.Errorf("the same copies in another order hash %s, want %s", got, h)
	}
	a.Size = 11
	if planHash(cleanPlan{Remove: []dupCopy{a, b}}) == h {
		t.Error("a changed size gave the same hash")
	}
}

func TestCleanYesRefusesChangedPlan(t *testing.T) {
	claudeDir, dest := dupFixture(t, false)
	prev, err := runClean(quietStreams(), cleanOpts{ClaudeDir: claudeDir, ArchiveDir: dest})
	if err != nil || len(prev.Plan.Remove) != 1 || prev.PlanHash == "" {
		t.Fatalf("preview = %+v, %v", prev, err)
	}
	// A second duplicate shows up while the delete waited.
	turns := `{"type":"user","uuid":"u1","timestamp":"2026-08-30T09:00:00.000Z"}` + "\n" +
		`{"type":"assistant","uuid":"m1","timestamp":"2026-08-30T09:00:01.000Z"}` + "\n"
	writeFile(t, filepath.Join(archive.ProjectsDir(dest), "C", cleanID+".jsonl"), turns)
	writeFile(t, filepath.Join(archive.ManifestDir(dest), "LAP-1.json"),
		`{"machine":"LAP-1","skipsHeld":true,"honorsDeleted":true,"projects":{"A":{"path":"/x/a"},"B":{"path":"/x/b"},"C":{"path":"/x/c"}}}`)
	_, err = runClean(quietStreams(), cleanOpts{ClaudeDir: claudeDir, ArchiveDir: dest, Yes: true, ExpectPlan: prev.PlanHash})
	if !errors.Is(err, errChanged) {
		t.Fatalf("err = %v, want errChanged", err)
	}
	for _, b := range []string{"A", "B", "C"} {
		if _, err := os.Stat(filepath.Join(archive.ProjectsDir(dest), b, cleanID+".jsonl")); err != nil {
			t.Errorf("%s's copy is gone: %v", b, err)
		}
	}
}

func TestCleanYesWithSameHashDeletes(t *testing.T) {
	claudeDir, dest := dupFixture(t, false)
	prev, err := runClean(quietStreams(), cleanOpts{ClaudeDir: claudeDir, ArchiveDir: dest})
	if err != nil {
		t.Fatal(err)
	}
	res, err := runClean(quietStreams(), cleanOpts{ClaudeDir: claudeDir, ArchiveDir: dest, Yes: true, ExpectPlan: prev.PlanHash})
	if err != nil || res.Deleted != 1 {
		t.Fatalf("clean = %+v, %v; want B's copy deleted", res, err)
	}
	if _, err := os.Stat(filepath.Join(archive.ProjectsDir(dest), "B", cleanID+".jsonl")); err == nil {
		t.Error("B's copy is still there")
	}
}
