package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ashiqfardus/claude-sessions-sync/internal/archive"
	"github.com/ashiqfardus/claude-sessions-sync/internal/panel"
	"github.com/ashiqfardus/claude-sessions-sync/internal/render"
	"github.com/ashiqfardus/claude-sessions-sync/internal/rewrite"
)

// uiAction is one command the panel runs as a job. Run calls the command's runX, which
// makes every check the CLI makes; decode refuses a body before any job starts.
type uiAction struct {
	Label   string // the job as the page names it: "Running: <Label>"
	Changes bool   // a run that changed something writes a UI: line, which Activity shows
	Run     func(u *uiServer, body json.RawMessage, s streams) (any, error)
	decode  func(body json.RawMessage) error
	// Locks reports whether a run with this body takes the archive lock, so the job
	// waits for the automatic backup instead of failing; nil for an action that never does.
	Locks func(body json.RawMessage) bool
}

// lockedWhen gives a with Locks set.
func (a uiAction) lockedWhen(locks func(body json.RawMessage) bool) uiAction {
	a.Locks = locks
	return a
}

// lockAlways is Locks for an action that takes the lock on every run, a dry run too.
func lockAlways(json.RawMessage) bool { return true }

// lockWithYes is Locks for clean and prune, which take it only to delete.
func lockWithYes(body json.RawMessage) bool {
	var b struct {
		Yes bool `json:"yes"`
	}
	_ = json.Unmarshal(body, &b) // decoded strictly before the job started
	return b.Yes
}

// The automatic backup is looked for every lockWaitEvery, for up to lockWaitLimit. Vars,
// so a test can shorten them.
var (
	lockWaitEvery = 5 * time.Second
	lockWaitLimit = 10 * time.Minute
)

const lockWaitText = "Waiting for the automatic backup to finish"

// waitForLock calls run once the archive lock is free, showing j as blocked while
// another run holds it. A run that finds it taken after all, between the look and its
// own AcquireLock, is waited for again: every locking action takes the lock before it
// changes anything. After lockWaitLimit it fails with archive.ErrLockHeld. A cancelled
// ctx, the job removed or dropped while blocked, ends it before run is called.
func waitForLock(ctx context.Context, j *panel.Job, root string, run func() (any, error)) (any, error) {
	deadline := time.Now().Add(lockWaitLimit)
	for {
		if !archive.LockHeld(root) {
			j.Unblock()
			if err := ctx.Err(); err != nil { // removed while blocked: Unblock left it removed
				return nil, err
			}
			res, err := run()
			if !errors.Is(err, archive.ErrLockHeld) {
				return res, err
			}
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("waited %v for the archive lock: %w", lockWaitLimit, archive.ErrLockHeld)
		}
		j.Block(lockWaitText)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(lockWaitEvery):
		}
	}
}

// action makes a uiAction whose body decodes into B, strictly: a field the command's
// body does not have, such as one for --quiet, is refused.
func action[B any](label string, changes bool, run func(u *uiServer, b B, s streams) (any, error)) uiAction {
	return uiAction{Label: label, Changes: changes,
		Run: func(u *uiServer, body json.RawMessage, s streams) (any, error) {
			var b B
			if err := decodeBody(body, &b); err != nil {
				return nil, err
			}
			return run(u, b, s)
		},
		decode: func(body json.RawMessage) error {
			var b B
			return decodeBody(body, &b)
		},
	}
}

// decodeBody reads one JSON object into v, refusing unknown fields and anything after
// it; an empty body is {}. A body type with a check method is checked too.
func decodeBody(raw json.RawMessage, v any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	if c, ok := v.(interface{ check() error }); ok {
		return c.check()
	}
	return nil
}

// The bodies, one per action. Their fields are the command's flags in lowerCamelCase;
// no flag the command map exempts has one.
type (
	pushBody struct {
		DryRun      bool `json:"dryRun"`
		ScanHistory bool `json:"scanHistory"`
	}
	importBody struct {
		DryRun          bool   `json:"dryRun"`
		Update          bool   `json:"update"`
		NoWork          bool   `json:"noWork"`
		NoPlugins       bool   `json:"noPlugins"`
		UpdateProfile   bool   `json:"updateProfile"`
		Repoint         bool   `json:"repoint"`
		ProfileOnly     bool   `json:"profileOnly"`
		IncludeBareName bool   `json:"includeBareName"`
		SearchRoot      string `json:"searchRoot"`
		Depth           int    `json:"depth"` // 0 is the CLI's default, 3 (Ruling P39)
	}
	pullBody struct {
		DryRun        bool `json:"dryRun"`
		Update        bool `json:"update"`
		UpdateProfile bool `json:"updateProfile"`
		NoPlugins     bool `json:"noPlugins"`
		NoWork        bool `json:"noWork"`
	}
	restoreBody struct {
		Source          string `json:"source"`
		ProjectPath     string `json:"projectPath"`
		RewriteFrom     string `json:"rewriteFrom"`
		IncludeBareName bool   `json:"includeBareName"`
		DryRun          bool   `json:"dryRun"`
		Update          bool   `json:"update"`
	}
	renderBody struct {
		Force   bool     `json:"force"`
		Exclude []string `json:"exclude"`
		Include []string `json:"include"`
	}
	cleanBody struct {
		Yes      bool   `json:"yes"`
		PlanHash string `json:"planHash"` // the preview's; "" for none
	}
	pruneBody struct {
		OlderThanDays int           `json:"olderThanDays"` // 0 for none
		Projects      []string      `json:"projects"`
		IDs           []string      `json:"ids"`
		Yes           bool          `json:"yes"`
		Expect        []pruneExpect `json:"expect"` // the preview's list, to delete only what it showed
	}
	keepResult struct {
		Kept int `json:"kept"`
	}
	keepBody struct {
		IDs []string `json:"ids"`
	}
	undoBody struct {
		IDs []string `json:"ids"`
	}
	backupBody struct {
		Out    string `json:"out"`
		DryRun bool   `json:"dryRun"`
	}
	installBody struct {
		Every   int  `json:"every"` // minutes; 0 is the CLI's default, 30
		NoSweep bool `json:"noSweep"`
	}
	forgetBody struct {
		Name string `json:"name"`
	}
	configBody struct {
		Action string   `json:"action"`
		Args   []string `json:"args"`
	}
	noBody struct{}
)

// panelConfigActions are the config actions config -h lists, which the panel runs.
var panelConfigActions = []string{"show", "set-destination", "map", "unmap", "set-machine", "work", "work-placement",
	"map-folder", "unmap-folder", "exclude-folder", "unexclude-folder", "keep", "unkeep", "keep-days", "zip-sessions"}

// refusal is a body refused with a sentence the page shows as it is.
type refusal string

func (r refusal) Error() string { return string(r) }

// errChanged refuses a deleting run whose preview no longer holds: it waited in the
// queue while the archive changed.
var errChanged = refusal("Things changed while this waited. Preview again.")

// notFull refuses a relative path: the panel's working folder is no one's choice, so
// a path resolved against it lands where nobody picked.
const notFull refusal = "Give the full path, starting from the top of the drive or from ~."

// fullPath refuses p, when given, unless it is absolute here once ~ is expanded.
func fullPath(p string) error {
	if p != "" && !filepath.IsAbs(expandHome(p)) {
		return notFull
	}
	return nil
}

// projectRef refuses what prune --project and config keep resolve against the working
// folder: ".", ".." or a relative path. A project's name, or a path from any computer,
// stays.
func projectRef(p string) error {
	if p = expandHome(p); p == "." || p == ".." || !rewrite.AbsoluteAnywhere(p) && strings.ContainsAny(p, `/\`) {
		return notFull
	}
	return nil
}

func (b *restoreBody) check() error { return errors.Join(fullPath(b.Source), fullPath(b.ProjectPath)) }

func (b *backupBody) check() error { return fullPath(b.Out) }

func (b *importBody) check() error {
	for _, r := range strings.Split(b.SearchRoot, ",") { // as import splits it
		if err := fullPath(strings.TrimSpace(r)); err != nil {
			return err
		}
	}
	return nil
}

// errPreviewAgain refuses a panel delete that carries no preview fingerprint: the page
// always sends one, so a bare yes could delete what nobody was shown. The CLI is not
// asked for one.
const errPreviewAgain refusal = "Preview again."

func (b *cleanBody) check() error {
	if b.Yes && b.PlanHash == "" {
		return errPreviewAgain
	}
	return nil
}

func (b *pruneBody) check() error {
	if b.Yes && !sameIDs(b.IDs, b.Expect) {
		return errPreviewAgain
	}
	for _, p := range b.Projects {
		if err := projectRef(p); err != nil {
			return err
		}
	}
	return nil
}

// sameIDs is whether the ids and the preview's list name the same conversations, as prune
// lower-cases them: a delete must be of what the preview showed, nothing more.
func sameIDs(ids []string, expect []pruneExpect) bool {
	if len(ids) == 0 || len(ids) != len(expect) {
		return false
	}
	seen := map[string]int{}
	for _, id := range ids {
		seen[strings.ToLower(id)]++
	}
	for _, e := range expect {
		id := strings.ToLower(e.ID)
		if seen[id] == 0 {
			return false
		}
		seen[id]--
	}
	return true
}

func (b *configBody) check() error {
	if !slices.Contains(panelConfigActions, b.Action) {
		return fmt.Errorf("%q is not a config action", b.Action)
	}
	arg := func(i int) string {
		if i < len(b.Args) {
			return b.Args[i]
		}
		return ""
	}
	switch b.Action {
	case "set-destination":
		return fullPath(arg(0))
	case "map", "map-folder": // the folder here; map-folder's first is another computer's path
		return fullPath(arg(1))
	case "unexclude-folder": // as exclude-folder stored it, which may be another system's form
		if p := expandHome(arg(0)); p != "" && !rewrite.AbsoluteAnywhere(p) {
			return notFull
		}
	case "keep", "unkeep":
		return projectRef(arg(0))
	}
	return nil
}

// uiActions are the panel's actions by the name /api/run/<name> takes. Each passes its
// body to the command's runX as the CLI passes its flags; the string flags get the same
// leading ~ the CLI expands.
var uiActions = map[string]uiAction{
	"push": action("Back up now", true, func(u *uiServer, b pushBody, s streams) (any, error) {
		// Never Quiet (Ruling P35): a quiet push's watchdog exits the process.
		return runPush(s, u.root, "", pushOpts{DryRun: b.DryRun, ScanHistory: b.ScanHistory})
	}).lockedWhen(lockAlways),
	"import": action("Bring in work from another computer", true, func(u *uiServer, b importBody, s streams) (any, error) {
		res, err := runImport(s, importOpts{ClaudeDir: u.root, SearchRoot: expandHome(b.SearchRoot), Depth: b.Depth,
			DryRun: b.DryRun, BareName: b.IncludeBareName, Update: b.Update, UpdateProfile: b.UpdateProfile,
			NoPlugins: b.NoPlugins, NoWork: b.NoWork, Repoint: b.Repoint, ProfileOnly: b.ProfileOnly})
		if b.ProfileOnly { // what import --json prints
			return res.Profile, err
		}
		return res.Rows, err
	}).lockedWhen(lockAlways),
	"pull": action("Bring in work from another computer", true, func(u *uiServer, b pullBody, s streams) (any, error) {
		return runPull(s, pullOpts{ClaudeDir: u.root, DryRun: b.DryRun, Update: b.Update,
			UpdateProfile: b.UpdateProfile, NoPlugins: b.NoPlugins, NoWork: b.NoWork})
	}).lockedWhen(lockAlways),
	"restore": action("Bring in from a folder", true, func(u *uiServer, b restoreBody, s streams) (any, error) {
		return runRestore(s, restoreCmdOpts{ClaudeDir: u.root, Source: expandHome(b.Source), ProjectPath: expandHome(b.ProjectPath),
			RewriteFrom: expandHome(b.RewriteFrom), BareName: b.IncludeBareName, DryRun: b.DryRun, Update: b.Update})
	}).lockedWhen(lockAlways),
	"render": action("Readable pages", true, func(u *uiServer, b renderBody, s streams) (any, error) {
		// Split as the CLI splits its comma-separated flags.
		return runRender(s, renderOpts{ClaudeDir: u.root, Force: b.Force,
			Exclude: splitList(strings.Join(b.Exclude, ",")), Include: splitList(strings.Join(b.Include, ","))})
	}),
	"clean": action("Remove duplicate copies", true, func(u *uiServer, b cleanBody, s streams) (any, error) {
		res, err := runClean(s, cleanOpts{ClaudeDir: u.root, Yes: b.Yes, ExpectPlan: b.PlanHash})
		if res.Plan.Remove != nil { // the copies were compared, even when removing some failed
			var found int64
			for _, c := range res.Plan.Remove {
				found += c.Size
			}
			u.mu.Lock()
			u.lastClean = &cleanSummary{At: time.Now(), Copies: len(res.Plan.Remove) - res.Deleted, Bytes: found - res.Freed}
			u.mu.Unlock()
		}
		return res, err
	}).lockedWhen(lockWithYes),
	"prune": action("Delete conversations", true, func(u *uiServer, b pruneBody, s streams) (any, error) {
		o := pruneOpts{ClaudeDir: u.root, Projects: b.Projects, IDs: b.IDs, Yes: b.Yes, Expect: b.Expect}
		if b.OlderThanDays != 0 {
			o.OlderThan = fmt.Sprintf("%dd", b.OlderThanDays) // runPrune refuses one below 1
		}
		// A run that fails partway returns its counts with the error (Ruling P44).
		return runPrune(s, o)
	}).lockedWhen(lockWithYes),
	"prune-undo": action("Restore deleted conversations", true, func(u *uiServer, b undoBody, s streams) (any, error) {
		// Never nil, even with no ids: a nil Undo is a prune, not an undo (Ruling P44).
		return runPrune(s, pruneOpts{ClaudeDir: u.root, Undo: nonNil(b.IDs)})
	}).lockedWhen(lockAlways),
	// Config keep takes no archive lock, so this one has no Locks.
	"keep": action("Never delete", true, func(u *uiServer, b keepBody, s streams) (any, error) {
		kept := 0
		for _, id := range b.IDs { // stops at the first it refuses; the ones before stay kept
			if _, err := runConfig(s, configOpts{ClaudeDir: u.root, Action: "keep", Args: []string{id}}); err != nil {
				// The sentence reaches the page: how many were kept, and why the next was not.
				return nil, refusal(fmt.Sprintf("Kept %d of %d; the %s could not be kept: %s", kept, len(b.IDs), ordinalWord(kept+1), plainError(err)))
			}
			kept++
		}
		return keepResult{Kept: kept}, nil
	}),
	"backup": action("Full backup file", true, func(u *uiServer, b backupBody, s streams) (any, error) {
		return runBackup(s, backupOpts{ClaudeDir: u.root, Out: expandHome(b.Out), DryRun: b.DryRun})
	}),
	"install": action("Set up automatic backup", true, func(u *uiServer, b installBody, s streams) (any, error) {
		every := b.Every
		if every == 0 {
			every = 30 // install's --every default
		}
		return runInstall(s, installOpts{ClaudeDir: u.root, Every: every, NoSweep: b.NoSweep})
	}),
	"uninstall": action("Turn off automatic backup", true, func(u *uiServer, _ noBody, s streams) (any, error) {
		// The CLI's default, which the zero value is not: a PowerShell hook stays (Ruling P41).
		return runUninstall(s, uninstallOpts{ClaudeDir: u.root, KeepLegacy: true})
	}),
	"machines-forget": action("Forget a computer", true, func(u *uiServer, b forgetBody, s streams) (any, error) {
		return runForget(s, machinesOpts{ClaudeDir: u.root, Forget: b.Name})
	}),
	"config": action("Change a setting", true, func(u *uiServer, b configBody, s streams) (any, error) {
		res, err := runConfig(s, configOpts{ClaudeDir: u.root, Action: b.Action, Args: b.Args})
		if err == nil && b.Action == "set-machine" {
			resolveRoot(u.root) // reads the new name in, for /api/state and the jobs after this one
		}
		return res, err
	}),
	"doctor": action("Run full check", false, func(u *uiServer, _ noBody, s streams) (any, error) {
		// Every check, the write test too: Overview's health is the light one (Ruling P54).
		rep, err := runDoctor(s, doctorOpts{ClaudeDir: u.root})
		if errors.Is(err, errChecksFailed) {
			err = nil // failed checks are the report, not a failed run
		}
		return rep, err
	}),
	"open-log": action("Open the log file", false, func(u *uiServer, _ noBody, s streams) (any, error) {
		p := filepath.Join(u.root, "session-sync.log")
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) // a new profile has none yet
		if err != nil {
			return nil, err
		}
		f.Close()
		return nil, openBrowser(p)
	}),
}

const (
	maxRunBody = 64 << 10
	badRun     = "The panel asked for something this version can't do. Reload the page and try again."
)

// apiRun starts the action /api/run/<name> names, with the request's body, and answers
// {id, state, position}, or with ?wait=1 the job's final State, its lines and result included: that
// is for tests and scripts, the page reads lines from /api/jobs/events.
func (u *uiServer) apiRun(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/run/")
	a, ok := uiActions[name]
	if !ok && name == "test-sleep" && u.testDelay > 0 {
		a, ok = testSleep, true
	}
	if !ok {
		sendStatus(w, http.StatusNotFound, map[string]string{"error": badRun})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRunBody))
	if err == nil {
		err = a.decode(body)
	}
	if err != nil {
		u.logf("PANEL: %s: refused the request: %v", name, err)
		msg, r := badRun, refusal("")
		if errors.As(err, &r) {
			msg = string(r)
		}
		sendStatus(w, http.StatusBadRequest, map[string]string{"error": msg})
		return
	}
	label := a.Label
	if l, ok := lookLabels[name]; ok && (onlyLooks(name, body) || (name == "clean" || name == "prune") && !lockWithYes(body)) {
		label = l // a look-only run is not named after what its button then does
	}
	var j *panel.Job
	ready := make(chan struct{}) // closed once Start has returned j: fn may run before
	j, err = u.jobs.Start(name, label, body, func(ctx context.Context, log io.Writer) (any, error) {
		<-ready
		defer u.dropCaches()    // whatever it changed, even failing partway, shows on the next read
		time.Sleep(u.testDelay) // 0 unless the test variable is set
		run := func() (any, error) { return a.Run(u, body, streams{log, log}) }
		var res any
		var err error
		if a.Locks != nil && a.Locks(body) {
			res, err = waitForLock(ctx, j, u.root, run)
		} else {
			res, err = run()
		}
		if err == nil && a.Changes && !onlyLooks(name, body) {
			if text := activityText(name, res); text != "" {
				u.logf("UI: %s", text)
			}
		}
		return res, err
	})
	if err != nil { // ErrClosed, its only error: Stop was asked for (Ruling P22)
		sendStatus(w, http.StatusConflict, map[string]string{"error": "The panel is stopping, so it starts nothing new."})
		return
	}
	close(ready)
	if r.URL.Query().Get("wait") == "1" { // for tests: the page follows the event stream
		sendJSON(w, j.Wait()) // the full State, every line included
		return
	}
	sum := j.Summary()
	sendJSON(w, map[string]any{"id": sum.ID, "state": sum.State, "position": sum.Position, "label": sum.Label})
}

// testSleep is the slow action for checking the page by hand, there only while the
// test variable is set: it waits {"seconds": N} and changes nothing.
var testSleep = action("test-sleep", false, func(_ *uiServer, b struct {
	Seconds int `json:"seconds"`
}, _ streams) (any, error) {
	time.Sleep(time.Duration(b.Seconds) * time.Second)
	return nil, nil
})

// apiRemove takes a waiting job out of line. A started job has no safe cancel.
func (u *uiServer) apiRemove(w http.ResponseWriter, r *http.Request) {
	switch err := u.jobs.Remove(r.URL.Query().Get("id")); {
	case err == nil:
		sendJSON(w, map[string]bool{"removed": true})
	case errors.Is(err, panel.ErrStarted):
		sendStatus(w, http.StatusConflict, map[string]string{"error": "It has already started, so it runs to the end."})
	default:
		sendStatus(w, http.StatusNotFound, map[string]string{"error": "That action is no longer in line."})
	}
}

// onlyLooks reports whether a body asks only to look: a dry run, or a config action
// without arguments (show, or a list). A preview of clean or prune deletes nothing,
// which activityText sees in its result.
func onlyLooks(name string, body json.RawMessage) bool {
	var b struct {
		DryRun bool     `json:"dryRun"`
		Action string   `json:"action"`
		Args   []string `json:"args"`
	}
	_ = json.Unmarshal(body, &b) // decoded strictly before the job started
	return b.DryRun || name == "config" && (b.Action == "show" || len(b.Args) == 0)
}

// lookLabels is an action's name while it only looks, so a preview never reads as the deletion.
var lookLabels = map[string]string{
	"push": "Preview backup", "clean": "Check duplicate copies", "prune": "Preview deleting conversations",
	"import": "Preview bringing in", "pull": "Preview bringing in",
	"restore": "Preview filing from a folder", "backup": "Preview backup file",
}

// configActivity is what a config action changed, as Activity says it.
var configActivity = map[string]string{
	"set-destination":  "Changed the archive folder",
	"set-machine":      "Renamed this computer",
	"map":              "Changed where the other computers' folders go",
	"unmap":            "Changed where the other computers' folders go",
	"map-folder":       "Changed where the other computers' folders go",
	"unmap-folder":     "Changed where the other computers' folders go",
	"work":             "Changed work folder backup",
	"work-placement":   "Changed where work folders are filed",
	"exclude-folder":   "Stopped backing up a folder",
	"unexclude-folder": "Backing up a folder again",
	"keep":             "Added to Never delete",
	"unkeep":           "Removed from Never delete",
	"keep-days":        "Changed Delete automatically",
	"zip-sessions":     "Changed Compress old conversations",
}

// activityText is a successful changing run's line for Activity, or "" for none: push
// logs its own PUSH: line, and a run that changed nothing says nothing.
func activityText(name string, result any) string {
	switch r := result.(type) {
	case []importRow: // import and pull
		convs, work := 0, 0
		for _, row := range r {
			switch n := row.Filed + row.Updated; {
			case row.Kind != "work":
				convs += n
			case n > 0: // a folder placed again, unchanged, is no news
				work++
			}
		}
		switch {
		case work > 0:
			return "Brought in " + plural(convs, "conversation") + " and " + plural(work, "work folder")
		case convs > 0:
			return "Brought in " + plural(convs, "conversation")
		}
	case profileResult:
		if len(r.Files) > 0 {
			return "Brought in the newer rules and skills: " + plural(len(r.Files), "file")
		}
	case restoreResult:
		if n := r.Copied + r.Updated; n > 0 {
			return "Brought in " + plural(n, "conversation") + " from a folder"
		}
	case render.Result:
		switch {
		case r.Rendered > 0:
			return "Rebuilt " + plural(r.Rendered, "readable page")
		case r.Unpublished > 0:
			return "Removed " + plural(r.Unpublished, "readable page")
		}
	case cleanResult:
		if r.Deleted == 1 {
			return "Removed 1 duplicate copy and freed " + mb(r.Freed)
		} else if r.Deleted > 1 {
			return fmt.Sprintf("Removed %d duplicate copies and freed %s", r.Deleted, mb(r.Freed))
		}
	case pruneResult:
		switch {
		case r.Deleted > 0:
			return "Deleted " + plural(r.Deleted, "conversation") + " from the archive"
		case len(r.Undone) > 0:
			return "Restored " + plural(len(r.Undone), "deleted conversation")
		}
	case backupResult:
		return "Made a full backup file of " + plural(r.Transcripts, "conversation")
	case installResult:
		if r.SweepFailed != "" {
			return "Set up automatic backup after each reply; the scheduled backup could not be changed"
		}
		return "Set up automatic backup"
	case uninstallResult:
		if strings.HasPrefix(r.Sweep, "FAILED") {
			return "Turned off automatic backup after each reply; the scheduled backup could not be removed"
		}
		return "Turned off automatic backup"
	case forgetResult:
		return "Forgot the computer " + r.Forgot
	case configResult:
		return configActivity[r.Action]
	case keepResult:
		if r.Kept > 0 {
			return configActivity["keep"]
		}
	}
	return ""
}

// ordinalWord is "1st", "2nd", "3rd", "11th": the page's own ordinal form.
func ordinalWord(n int) string {
	suffix := "th"
	if t := n % 100; t < 11 || t > 13 {
		if d := n % 10; d >= 1 && d <= 3 {
			suffix = []string{"th", "st", "nd", "rd"}[d]
		}
	}
	return fmt.Sprintf("%d%s", n, suffix)
}
