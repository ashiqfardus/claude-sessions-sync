# Panel Queue Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every panel action is queued on the server, and every screen shows its own
running, waiting or just-finished actions, even after you leave it, reload it or open a
second tab.

**Architecture:** `internal/panel.Runner` becomes a first-in, first-out queue with one
worker. Jobs move through these states: waiting, blocked (waiting for the archive lock),
running, done, failed, removed. The UI server exposes the queue in `/api/state`, adds a
remove endpoint, and wraps locking actions in a lock wait. Deleting actions carry a
fingerprint of what was previewed and refuse when it no longer holds. On the page, a
new `queue.js` helper replaces each screen's own `wait:true` and `follow` code. `app.js`
draws the strip and a Recent list in the rail.

**Tech Stack:** Go 1.21+ standard library; vanilla ES modules served from the embedded
`internal/panel/static`; Server-Sent Events.

**Spec:** `docs/superpowers/specs/2026-11-29-panel-queue-design.md`, including its "Settled
after the builder review" section. The screen inventory and the 8 browser tests are in the
audit `~/SQL/sessions_panel_queue_20261129/REVIEW_PANEL_AUDIT_20261129-1021.md`, which is
outside the repo.

## Global Constraints

- Go 1.21 compatible. Before each commit that touches Go:
  - `GOTOOLCHAIN=go1.21.13 go test ./...`
  - `for os in linux darwin windows; do GOOS=$os go vet ./...; done`
- **Public repo:** no machine, person or employer names in code, tests, fixtures, docs or
  commit messages.
- **The CLI's own behaviour doesn't change.** New fields are reachable only from the
  panel.
- **The panel's security checks don't change:** key cookie, Origin and method checks. The
  new POST goes through the same guard as the other `/api` POSTs.
- **One action runs at a time.** `jobsKept = 20` ended jobs. Recent shows 10.
- **Exact copy from the spec:**
  - `Waiting — 2nd in line` (an ordinal of the place in line)
  - `Remove from line`
  - `Waiting for the automatic backup to finish`
  - `Running: <label> · <n> waiting` (with no waiting jobs: `Running: <label>`)
  - toast `<label>: 2nd in line.`
  - `Things changed while this waited. Preview again.`
  - `Preview first when you are ready: <n> actions are in line`
  - `Stopped. <n> waiting actions were not run: <label>, <label>.`
- **Lock wait:** check every 5 s; give up after 10 minutes with today's sentence, "Another
  backup or import is running on this computer. Try again in a minute."
- **Test hook:** the environment variable `CLAUDE_SESSIONS_PANEL_TEST_DELAY`, a Go duration.
  When it is above 0, every action waits that long before it starts, and the action
  `test-sleep` (body `{"seconds": N}`) is registered. Otherwise neither exists.
- **Browser checks** of deleting actions run only in a sandbox: a `--claude-dir` whose
  `session-sync.json` names a scratch archive. Never on the real archive.

## Review Focus

1. **Two tabs, or a double click, start the same action at the same moment.** Both must get
   the same job id, and it must run once. (Task 2: `TestQueueDedupeConcurrent`.)
2. **The panel restarts while a tab is open.** That tab's waiting or running jobs are
   unknown to the new panel. The screen must say "This action was not finished: the panel
   restarted." and not spin forever. (Task 7: an events 404 on a tracked id.)
3. **A remove that races the job's start.** The job must end up either removed or run,
   never both, and the API answer must match. (Task 2: `TestQueueRemoveRacesStart`.)
4. **Stop while a job waits for the lock.** It must stop now, list the blocked job as not
   run, and never take the lock afterwards. (Task 4: `TestStopDropsBlockedJob`.)
5. **Trimming to `jobsKept` while 25 jobs are queued** must never drop a waiting or running
   job. (Task 2: `TestQueueTrimKeepsUnended`.)

---

### Task 1: A read-only lock check

**Files:**
- Modify: `internal/archive/lock.go` (beside `AcquireLock`)
- Test: `internal/archive/lock_test.go`

**Interfaces:**
- Produces: `func LockHeld(claudeRoot string) bool`. It reports what `AcquireLock` would
  report, without taking, breaking or touching the lock.

- [ ] **Step 1: Write the failing tests**
  - `TestLockHeldFreeWhenNoFile`: no lock file gives `false`.
  - `TestLockHeldWhileTaken`: after `AcquireLock`, `true`; after `Release`, `false`.
  - `TestLockHeldStaleIsFree`: a lock file older than `StaleLockAfter`, or with a dead pid,
    gives `false`, and the file still exists afterwards.
- [ ] **Step 2: Run** `go test ./internal/archive -run LockHeld`. Expected: FAIL, undefined
  `LockHeld`.
- [ ] **Step 3: Implement `LockHeld`.** Use the same stale rule as `AcquireLock`: age below
  `StaleLockAfter`, and either no pid or `processAlive(pid)`. Share that rule through one
  small helper, so the two can't drift.
- [ ] **Step 4: Run** the same tests. Expected: PASS.
- [ ] **Step 5: Commit:** "archive.LockHeld tells a held lock without taking it".

### Task 2: The runner becomes a queue

**Files:**
- Modify: `internal/panel/jobs.go`
- Test: `internal/panel/jobs_test.go`. Replace `TestRunnerOneAtATime`; keep the rest.

**Interfaces:**
- Produces:
  - `type Func func(ctx context.Context, log io.Writer) (any, error)`
  - `func (r *Runner) Start(action, label string, body json.RawMessage, fn Func) (*Job, error)`.
    It returns `ErrClosed` only. Same action with equal body bytes as a waiting, blocked or
    running job gives that job.
  - `func (r *Runner) Remove(id string) error`. It returns `ErrNotFound`, or `ErrStarted`
    when the job is running. A blocked job is removed by cancelling its ctx.
  - `func (r *Runner) Close() (running *Job, dropped []*Job)`. `running` is nil when the
    current job was only blocked.
  - `func (r *Runner) Queue() []Summary`: the current job first, then the waiting ones.
  - `func (r *Runner) Recent(n int) []Summary`: ended jobs, newest first.
  - `func (r *Runner) Busy() bool`: true when a job is current or waiting.
  - `func (j *Job) Block(text string)` and `func (j *Job) Unblock()`.
  - `ErrBusy` is deleted.
  - State values: `"waiting"`, `"blocked"`, `"running"`, `"done"`, `"failed"`, `"removed"`.
  - `Summary` gains:
    - `State string \`json:"state"\``
    - `Position int \`json:"position"\``: 0 for the current job, n for the nth waiting one
    - `Wait string \`json:"wait,omitempty"\``
    - `OK bool \`json:"ok"\``
    - `Error string \`json:"error,omitempty"\``
    - `Body json.RawMessage \`json:"body,omitempty"\``
    - `QueuedAt time.Time \`json:"queuedAt"\``
    - `EndedAt *time.Time \`json:"endedAt,omitempty"\``
  - `Running` stays: true for running or blocked.
  - `State` (the full one) gains the same fields.
  - `ServeEvents` sends `event: state` with `data: {"state":…,"position":n,"wait":"…"}` on
    every change while the job hasn't ended (waiting → blocked → running, a place change, a
    wait-text change), alongside today's `line`, `progress` and `done` events. (Ruling R5.)

- [ ] **Step 1: Write the failing tests**
  - `TestQueueRunsInOrder`: A blocks on a channel, then B and C are started. Check that `B`
    and `C` have `Summary().State == "waiting"` and positions 1 and 2. Release A. Check
    that the end order is A, B, C.
  - `TestQueueDedupeConcurrent`: 20 goroutines `Start("clean","x",body,fn)` with equal
    bodies. Check that all get the same `*Job` and `fn` ran exactly once.
  - `TestQueueDedupeDifferentBody`: equal action, different bodies give two jobs.
  - `TestQueueRemoveWaiting`: `Remove` gives nil, the state becomes `"removed"`, `Wait()`
    returns, and `fn` never ran.
  - `TestQueueRemoveRunning`: gives `ErrStarted`. `TestQueueRemoveUnknown` gives
    `ErrNotFound`.
  - `TestQueueRemoveBlocked`: `fn` calls `j.Block("w")` and waits on `ctx.Done()`. `Remove`
    gives nil, and the state is `"removed"`.
  - `TestQueueRemoveRacesStart`: 200 loops of starting B behind a quick A and removing B at
    once. Each loop ends with B either `"removed"` and `fn` not run, or not removed (an
    error from `Remove`) and `fn` run.
  - `TestQueueCloseDropsWaiting`: `Close` returns the running job and the waiting jobs as
    `dropped`, all `"removed"`. A later `Start` gives `ErrClosed`.
  - `TestQueueTrimKeepsUnended`: 25 jobs queued behind a blocked one. Check that
    `len(Queue()) == 26` and `Get` finds every one.
  - `TestQueueRecentNewestFirst`: `Recent(10)` holds only ended jobs, newest first.
  - `TestServeEventsWaiting`: a waiting job's stream gives `state` events (waiting, position
    2, then waiting, position 1, then running), then `line`, then `done`.
- [ ] **Step 2: Run** `go test ./internal/panel -run 'Queue|ServeEventsWaiting'`. Expected:
  FAIL.
- [ ] **Step 3: Implement.**
  - The worker goroutine takes the queue head, sets the state to running, and calls
    `fn(ctx, jobLog{j})`.
  - A removed blocked job ends as `"removed"` (fn's ctx error).
  - `notify()` every waiting job when the queue moves.
  - Trim only ended jobs past `jobsKept`.
- [ ] **Step 4: Run** `go test ./internal/panel`. Expected: PASS. Then update
  `cmd/claude-sessions` for the new `Start` signature (pass `ctx` through,
  `json.RawMessage(body)`), so that `go build ./...` passes.
- [ ] **Step 5: Commit:** "The panel's runner queues actions instead of refusing them".

### Task 3: The API: run answers its place, state lists the queue, remove

**Files:**
- Modify: `cmd/claude-sessions/ui_actions.go` (`apiRun`) and `cmd/claude-sessions/ui.go`
  (`apiState`, routes, the `panelClient` status, `replaceOtherVersion`)
- Test: `cmd/claude-sessions/ui_internal_test.go`

**Interfaces:**
- Consumes: Task 2's `Start`, `Remove`, `Queue`, `Recent`.
- Produces:
  - `POST /api/run/<name>` answers `{"id","state","position"}`, and 409 only after Close.
  - `GET /api/state` adds `queue` (`Queue()`), `recent` (`Recent(10)`) and `now` (the
    server time, RFC 3339). `job` stays as `queue[0]` when it is running or blocked.
  - `POST /api/jobs/remove?id=` answers:
    - 200 `{"removed":true}`;
    - 409 `{"error":"It has already started, so it runs to the end."}`;
    - 404 `{"error":"That action is no longer in line."}`.
  - Another version's panel counts as busy when `job != nil || len(queue) > 0`.

- [ ] **Step 1: Write the failing tests**, using `newTestUI`, `login` and `send`:
  - `TestRunAnswersPlaceInLine`: hold a first action (a test `fn` blocked on a channel),
    then POST a second. Check 200 with `state:"waiting"` and `position:1`. There is no 409.
  - `TestStateListsQueueAndRecent`: check that `queue` holds both in order, and after both
    end, that `recent` holds them newest first and `now` parses.
  - `TestRemoveEndpoint`: 200 for a waiting job, 409 for the running one, 404 for an
    unknown id. Without the key cookie it gives 403, as other POSTs do.
  - `TestRunAfterStopIs409`.
- [ ] **Step 2: Run** `go test ./cmd/claude-sessions -run 'PlaceInLine|ListsQueue|RemoveEndpoint|AfterStop'`.
  Expected: FAIL.
- [ ] **Step 3: Implement** the handlers above. Delete the `ErrBusy` branch and its "It
  will finish first" text from `apiRun`.
- [ ] **Step 4: Run** `go test ./cmd/claude-sessions`. Expected: PASS. Existing tests that
  expected 409-when-busy are rewritten to expect waiting.
- [ ] **Step 5: Commit:** "/api/run queues; /api/state shows the queue and recent jobs; jobs can be removed".

### Task 4: Waiting for the automatic backup, stop, and the test hook

**Files:**
- Modify: `cmd/claude-sessions/ui_actions.go`:
  - `uiAction` gains `Locks bool`, set for `push`, `import`, `pull`, `restore`, `clean`,
    `prune` and `prune-undo`;
  - the job fn in `apiRun`.
- Modify: `cmd/claude-sessions/ui.go` (`apiStop`, `stopSoon`, reading the test variable in
  the UI server's constructor)
- Test: `cmd/claude-sessions/ui_internal_test.go`

**Interfaces:**
- Consumes: `archive.LockHeld` (Task 1); `Job.Block` and `Job.Unblock`, and `Close` (Task 2).
- Produces:
  - `func waitForLock(ctx context.Context, j *panel.Job, root string, run func() (any, error)) (any, error)`
  - `var lockWaitEvery = 5 * time.Second` and `var lockWaitLimit = 10 * time.Minute`
    (vars, for tests)
  - `POST /api/stop` answers `{"stopping":"now"|"after","label":…,"dropped":[labels]}`
  - the `test-sleep` action when the test variable is set

- [ ] **Step 1: Write the failing tests**
  - `TestLockWaitBlocksThenRuns`: hold the lock with `archive.AcquireLock`, and set
    `lockWaitEvery` to 10 ms. Start `clean` as a preview. Check that the job's
    `Summary().State == "blocked"` and `Wait == "Waiting for the automatic backup to finish"`.
    Release the lock. Check that the job runs and ends `done`.
  - `TestLockWaitGivesUp`: `lockWaitLimit` set to 50 ms gives `failed` with today's
    sentence.
  - `TestLockWaitRetriesARace`: a `run` that returns `archive.ErrLockHeld` once, then
    succeeds, ends `done`.
  - `TestStopDropsBlockedJob`: a blocked job plus one waiting. `POST /api/stop` gives
    `stopping:"now"`, and both labels are in `dropped`. The lock is never taken by the
    blocked job afterwards.
  - `TestStopAfterRunning`: running plus waiting gives `stopping:"after"` and `dropped`
    holding the waiting label.
  - `TestTestHookOffByDefault`: without the variable, `/api/run/test-sleep` is 404.
  - `TestTestHookDelays`: with `CLAUDE_SESSIONS_PANEL_TEST_DELAY=200ms`, a job stays
    `running` for at least 200 ms before its `fn` is called.
- [ ] **Step 2: Run** `go test ./cmd/claude-sessions -run 'LockWait|Stop|TestHook'`.
  Expected: FAIL.
- [ ] **Step 3: Implement.**
  - `waitForLock` loops on `LockHeld`, calling `Block` and sleeping, or stopping on
    `ctx.Done()`.
  - Then it calls `Unblock` and `run`.
  - On `errors.Is(err, archive.ErrLockHeld)` before the limit, it loops again.
  - Only actions with `Locks` use it.
- [ ] **Step 4: Run** `go test ./cmd/claude-sessions`. Expected: PASS.
- [ ] **Step 5: Commit:** "Panel actions wait for the automatic backup; Stop names what it drops".

### Task 5: Deleting actions refuse a changed preview, and "Never delete" takes several ids

**Files:**
- Modify: `cmd/claude-sessions/clean.go`:
  - `cleanOpts.ExpectPlan string`;
  - `cleanResult.PlanHash string \`json:"planHash"\``;
  - `func planHash(p cleanPlan) string`.
- Modify: `cmd/claude-sessions/prune.go`:
  - `type pruneExpect struct { ID string \`json:"id"\`; LastAt time.Time \`json:"lastAt"\`; Size int64 \`json:"size"\` }`;
  - `pruneOpts.Expect []pruneExpect`.
- Modify: `cmd/claude-sessions/ui_actions.go`:
  - `cleanBody.PlanHash`;
  - `pruneBody.Expect`;
  - a new action `"keep"`, labelled "Never delete", with body `{ "ids": [] }`;
  - `var errChanged = refusal("Things changed while this waited. Preview again.")`.
- Modify: `cmd/claude-sessions/ui.go`: `plainError` returns a `refusal`'s own text.
- Test: `clean_internal_test.go`, `prune_test.go`, `ui_actions_internal_test.go`

**Interfaces:**
- Produces:
  - **`planHash`:** the lowercase hex SHA-256 of `plan.Remove`, sorted by
    `(Bucket, ID, In)`, each written as `bucket\x00id\x00in\x00size\n`.
  - **Preview results carry `planHash`.**
  - **A clean `--yes` with a different `ExpectPlan` deletes nothing** and returns
    `errChanged`.
  - **A prune `--yes` with `Expect`:** if any listed id is missing from the plan, or has a
    different `LastAt` (by `Equal`) or `Size`, it deletes nothing and returns `errChanged`.

- [ ] **Step 1: Write the failing tests**
  - `TestPlanHashStable`: the same copies in a different order give the same hash, and a
    changed size gives a different one.
  - `TestCleanYesRefusesChangedPlan`: preview, then add one duplicate, then `--yes` with the
    old hash. Check that the error is `errChanged` and every copy is still there.
  - `TestCleanYesWithSameHashDeletes`.
  - `TestPruneYesRefusesChangedConversation`: a listed conversation grows after its
    preview, so nothing is deleted. `TestPruneYesRefusesMissingConversation`.
  - `TestKeepActionManyIDs`: three ids are all kept. A bad second id stops there, leaving the
    first kept and the third not.
  - `TestPlainErrorShowsRefusal`.
- [ ] **Step 2: Run** `go test ./cmd/claude-sessions -run 'PlanHash|CleanYes|PruneYes|KeepAction|PlainErrorShowsRefusal'`.
  Expected: FAIL.
- [ ] **Step 3: Implement.**
  - Check after planning and before any delete.
  - `keep` calls `runConfig(s, configOpts{ClaudeDir: u.root, Action: "keep", Args: []string{id}})`
    for each id in turn.
- [ ] **Step 4: Run** `go test ./cmd/claude-sessions`. Expected: PASS.
- [ ] **Step 5: Commit:** "Deleting from the panel refuses a preview that no longer holds; Never delete takes several".

### Task 6: The page's queue helper, strip and Recent list

**Files:**
- Create: `internal/panel/static/js/queue.js`
- Modify: `internal/panel/static/js/app.js`:
  - `poll()` draws the strip and Recent from `state.queue` and `state.recent`;
  - `api.run` returns `{id, state, position}`;
  - the `wait` option is removed.
- Modify: `internal/panel/static/index.html` and `panel.css`: a `Recent` list in the rail
  foot, in the rail's existing style.
- Test: `go test ./internal/panel` (the static checks) and `node --check` on each changed
  file.

**Interfaces:**
- Produces, from `queue.js`:
  - `ordinal(n: number): string`, giving `1st`, `2nd`, `3rd`, `4th`, … `11th`, `12th`,
    `13th`, `21st`.
  - `enqueue(name: string, body: object): Promise<Summary>`. It toasts
    `<label>: <ordinal> in line.` when the position is above 0.
  - `track({ owns, button, status, doing, onLine, onProgress, onDone, signal })`.
    - **Purpose:** called on mount and after `enqueue`. It draws the tracked job's state,
      follows its events (`state`, `line`, `progress`, `done`), and calls `onDone(state)` once per tab, only for jobs ended
      after the tab opened.
    - **`owns(summary)`:** a predicate, true for the screen's own jobs.
    - **The status line:** while waiting, `Waiting — <ordinal> in line` with a
      `Remove from line` button; while blocked, `summary.wait`; while running, `doing`.
    - **An events 404** on a tracked id gives
      `This action was not finished: the panel restarted.`
    - **The tab's opening time** is the first `/api/state.now` it saw, kept in
      sessionStorage as `cs.tabOpened`. Shown ids are kept as `cs.shown`.
  - `screenOf(summary): string`. It maps an action, and for `config` the `body.action`, to
    a route hash, for Recent's links:

    | Action | Screen |
    |---|---|
    | `push` with `scanHistory`, `render`, `backup`, `open-log`, `doctor`, `install`, `uninstall`, `machines-forget`, `import` with `profileOnly`, and `config` for `set-destination`, `set-machine`, `work-placement` | Settings |
    | `push` otherwise | Overview |
    | `import`, `pull`, `restore`, and `config` for `map` or `map-folder` | Bring in |
    | `clean`, and `config` for `zip-sessions` | Storage |
    | `keep`, and `prune` without `olderThanDays` | Conversations |
    | `prune` with `olderThanDays`, `prune-undo`, and `config` for `keep-days`, `unkeep` or `keep` | Delete old conversations |

- [ ] **Step 1: Run `node --check`** on the new and changed files. Expected: PASS.
- [ ] **Step 2: Check it live.**
  - Build: `go build -o "$TMPDIR/cs-dev" ./cmd/claude-sessions`.
  - Start: `CLAUDE_SESSIONS_PANEL_TEST_DELAY=4s "$TMPDIR/cs-dev" ui --no-open --port 49561`.
  - In Playwright, `POST /api/run/test-sleep {"seconds":6}` twice, with different bodies.
  - Expected: the strip reads `Running: test-sleep · 1 waiting`, and Recent then lists both
    with ✔.
- [ ] **Step 3: Commit:** "The page reads the queue: strip, Recent, and a helper every screen uses".

### Tasks 7–12: Each screen moves onto the helper

Same shape for each. **Files:** the screen's `js/<screen>.js`. Every action the screen
starts goes through `enqueue` plus `track`. `wait:true` and per-screen `follow` calls are
gone. On mount, the screen calls `track` for its owned actions.

**Live check for each screen** (test delay 4 s; sandbox for deleting actions):
1. Click the action, leave the screen within 2 s, and come back. Expected: running.
2. Click it while another action runs. Expected: `Waiting — 2nd in line` and the toast.
   Leave and come back: still waiting. Press `Remove from line`: gone.
3. Let it finish while away, and come back. Expected: its result is shown once. A second
   return doesn't show it again.
4. Reload while it runs. Expected: running.

Commit each screen separately.

- **Task 7, Settings:**
  - It owns the Settings actions in the `screenOf` table.
  - The full check's log box fills from the followed job, including after a return.
  - The backup file's location and the page counts show on return.
  - "Stop the panel" shows `Stopped. <n> waiting actions were not run: …` when `dropped`
    is not empty.
- **Task 8, Storage:**
  - It owns `clean` and `config zip-sessions`.
  - "Remove N copies" sends the preview's `planHash`.
  - On `errChanged`, the duplicates line shows the sentence, and "Check now" is enabled.
- **Task 9, Conversations:**
  - Delete first queues `prune {ids}` as a dry run. The confirm dialog lists its plan. Then
    it queues `prune {ids, yes, expect}`, with `expect` taken from that plan's items.
  - "Add N to Never delete" queues one `keep {ids}`.
  - Restore stays on the result toast and is tracked like the others.
- **Task 10, Delete old conversations:**
  - It owns `prune` with `olderThanDays`, `prune-undo` and its `config` actions.
  - Delete sends `expect` from the shown preview's items.
- **Task 11, Overview:** it moves its `push` tracking onto the helper. Its behaviour is
  unchanged: it already re-attached.
- **Task 12, Bring in:**
  - A followed preview's options are drawn from the job's server `body`, using `draw()`
    from bb779fb. The sessionStorage copy is removed.
  - The automatic preview on open starts only when `state.queue` is empty. Otherwise the
    result line reads `Preview first when you are ready: <n> actions are in line`.
  - Re-run the three quick-fix cases from bb779fb: return with default options, return with
    changed options, and reload.

### Task 13: Full browser check, changelog, report

**Files:**
- Modify: `CHANGELOG.md`, under `## [Unreleased]`.
- Create: the report
  `~/SQL/sessions_panel_queue_20261129/REVIEW_PANEL_E2E_<YYYYMMDD-HHMM>.md`, following the
  owner's report naming rule, with `Follows: REVIEW_PANEL_AUDIT_20261129-1021`. Add one
  line to `~/SQL/REVIEW_INDEX.md`.

- [ ] **Step 1: Run the audit's 8 browser tests on every screen** with the test delay.
  Deleting actions run in the sandbox. Record each result in the report.
- [ ] **Step 2: Run the full checks.**
  - `GOTOOLCHAIN=go1.21.13 go test ./...` and `go test ./...`
  - `for os in linux darwin windows; do GOOS=$os go vet ./...; done`
  - Expected: all PASS.
- [ ] **Step 3: Write the CHANGELOG entry.** One entry for the queue, one for deleting
  actions re-checking, one for waiting for the automatic backup. Plain words, in the
  file's existing voice.
- [ ] **Step 4: Commit:** "CHANGELOG: the panel queues actions".
