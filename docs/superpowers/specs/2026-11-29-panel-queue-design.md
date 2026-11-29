# Panel: one queue for every action: design

Date: 2026-11-29. Status: approved by the owner 2026-11-29 ("go", on the short summary).
Based on the audit of 2026-11-29 (findings H1–H3, M1, M2, L1). The audit report is kept
outside the repo.

## Why

The owner's rule, 2026-11-29: the panel works like a queue. If you click a button and leave
before it finishes, the panel still shows it as working or waiting when you come back.

The panel today (v0.7.6) breaks that rule:
- **It runs one action at a time and refuses a second click.** The refusal says "Another
  action is running: X. It will finish first." The refused action never runs.
- **Only Overview and Bring in notice their own running action when you come back.**
- **Settings, Storage, Conversations and Delete old conversations forget their action** as
  soon as you leave. When you come back the button is enabled, nothing says "running", and
  a result that arrived meanwhile is lost: the full check's report, the backup file's
  location, page counts.
- **Nothing lists what is waiting, or what finished while you were away.**

## Decisions already made by the owner (2026-11-29)

- **The panel server keeps the queue,** not the page. That was the owner's option 1, of three.
- **A deleting action re-checks just before it starts.** If what it previewed no longer
  holds, it does not run and says "Things changed while this waited. Preview again."
- **Order:** the Bring in quick fix first (done, commit bb779fb), then this queue, then the
  Bring in picker (`2026-11-29-bring-in-picker-design.md`), which runs its preview and
  bring-in through the queue.

## Goals

1. **Every click is accepted.** It runs now or waits its turn, first in, first out. One
   action runs at a time, as today.
2. **No duplicates.** If the same action with the same request is already waiting or
   running, a second click joins it instead of adding another.
3. **Every screen shows its own actions when it opens.** That means each one that is:
   - running, with progress where the action gives any;
   - waiting, with its place in line and "Remove from line";
   - finished since this tab last showed it, with its result shown once.
4. **The whole panel shows the queue.**
   - The strip says "Running: X · 2 waiting".
   - The rail gets a short **Recent** list: done, failed or waiting, with the time and a
     link to the action's screen.
5. **Reloads and second tabs see the same queue,** because it comes from the server.
6. **Deleting actions re-check before they start** (owner's decision).
   - **Remove duplicate copies** (`clean --yes`) carries the list of copies it previewed.
     When its turn comes it plans again. If the plan differs, it stops and says why. Today
     it runs whatever it plans at run time.
   - **Delete conversations** (`prune` with `ids`, on both Conversations and Delete old
     conversations) carries each listed conversation's fingerprint as shown (size and last
     change). If any of them changed or is gone when its turn comes, **nothing is deleted**:
     the job fails with "Things changed while this waited. Preview again." This is
     all-or-nothing, per the owner's rule. (Review question 1; my call.)
7. **An action waits for the automatic backup instead of failing.** Today an action that
   finds the archive lock held fails with "Another backup or import is running on this
   computer. Try again in a minute."
   - Instead, it shows "Waiting for the automatic backup to finish" and tries again every
     few seconds, for up to 10 minutes.
   - Only then does it fail with today's sentence.
   - This is my call: it follows the owner's "should not miss that it is pending".
8. **Stopping the panel accounts for the queue.**
   - "Stop the panel" stops after the running action, as today.
   - Any waiting actions are removed, and its message names them: "Stopped. 2 waiting
     actions were not run: …".
   - "Idle", as used by install's panel replacement and the shortcut's 10-minute stop,
     means nothing running and nothing waiting.

## Non-goals

- **Running two actions at once.** One at a time stays: the archive lock, and the
  pause-and-check rule for deleting actions, depend on it.
- **Keeping the queue across a panel restart.** It lives in the panel's memory. A restart
  drops waiting actions and says so if a tab is open (see Stopping).
- **Queueing terminal commands or the automatic backup.** They keep using the archive lock;
  the panel waits for it (goal 7).
- **A redesign of the screens.** Each screen keeps its layout. Only the button states, the
  status lines and the strip/rail change.

## Anti-goals

- **A click that silently does nothing.**
- **A deleting action that does something other than what was previewed.**
- **A queue that hides a failure.** A failed action stays in Recent, marked failed, until
  it is seen. Its screen shows the error when next opened.

## How it works

### Server: the runner becomes a queue

`internal/panel/jobs.go`'s `Runner` keeps its single worker, but `Start` no longer returns
`ErrBusy`:
- **A job is created as waiting** and appended to the queue. The worker takes the oldest
  waiting job when the current one ends.
- **Job states:** waiting, running, done, failed, removed.
  - `State` and `Summary` gain the state, the place in line, and start and end times.
  - They also gain the request body as decoded. It is already decoded before the job
    starts, so the Bring in screen can draw a followed preview's options from the server,
    not only from sessionStorage.
- **Duplicates:** the same action name and the same request bytes as a waiting or running
  job gives back that job.
- **Removing:** a waiting job can be removed. A running one can't, because actions have no
  safe cancel today.
- **Keeping:** the last 20 ended jobs are kept, as today (`jobsKept`).
- **Waiting on the lock:** a job whose action returns `archive.ErrLockHeld` before doing
  anything is retried after a short wait. Meanwhile its state shows the waiting text. It
  gives up after 10 minutes.
  - The builder must confirm that each action takes the archive lock before it changes
    anything, so a retry never repeats half a run. Any action where this isn't true is not
    retried.

### Server: the API

| Request | Today | New |
|---|---|---|
| `POST /api/run/<name>` | `{id}`, or 409 when busy | always `{id, state, position}`; 409 only while stopping |
| `POST /api/run/<name>?wait=1` | waits for the end | waits through the queue to the end (tests, scripts) |
| `GET /api/state` | `job`: the running job's summary | `job` kept for compatibility, plus `queue` (running and waiting, in order) and `recent` (ended jobs, newest first, without logs) |
| `GET /api/jobs/events?id=` | lines, progress, done | the same, plus `waiting` events with the place in line, then lines once it starts |
| `POST /api/jobs/remove?id=` | — | removes a waiting job. Same key and Origin checks as every POST. |

### Page: one shared helper

`app.js` gets one helper that every screen uses. It replaces each screen's own `wait:true`
and `follow` code:
- **A screen names the actions it owns.** The inventory is in the audit; for example,
  Storage owns `clean` and the `zip-sessions` setting.
- **On open,** it reads `queue` and `recent` from `/api/state`, and draws each owned action
  as idle, waiting, running or finished-unseen.
- **Running:** it follows the job's events, with lines and progress as today.
- **Waiting:** it shows the place in line from the `waiting` events.
- **Finished-unseen:** a result shows once per tab, and only for a job that ended after the
  tab opened. Point 3 below gives the reason.
- **On leaving,** it closes the stream. The job goes on, and the strip shows it.
- **Bring in** draws a followed preview's options from the job's body. This replaces the
  quick fix's sessionStorage copy, though the quick fix's behaviour stays.

### Page: what the owner sees

```
Settings › Backup file
  [ Create backup file ]   Waiting — 2nd in line   (Remove from line)

Settings › Health
  [ Run full check ]       Running…  (log box fills as today)

Strip (top):   Running: Run full check · 1 waiting
Rail › Recent: ✔ Preview backup        10:31
               ✔ Check duplicates      10:29
               ✘ Delete conversations  10:12  "Things changed while this waited. Preview again."
```

- Buttons keep their label. The state is the status line next to them.
- A waiting button is not clickable again; goal 2 makes that safe anyway.
- **The "Another action is running … It will finish first" toast goes away.** A click
  instead shows a short toast naming the action: "Create backup file: 2nd in line."
- Screen-reader text and live regions follow the panel's existing pattern: `aria-busy`, and
  one announcement per state change, not per progress tick.

### Screens and their actions

| Screen | Actions it owns |
|---|---|
| Overview | `push` (back up, preview backup) |
| Bring in | `import`, `pull`, `restore`, `config map` / `map-folder` |
| Settings | `machines-forget`, `config` (rename, exclude, include, add), `install`, `uninstall`, `import --update-profile`, `render`, `backup`, `open-log`, `doctor` |
| Storage | `clean` (check, remove), `config zip-sessions` |
| Conversations | `config keep`, `prune` (ids), `prune-undo` |
| Delete old conversations | `prune` (preview, delete), `prune-undo`, `config` (keep-days, unkeep) |

When two screens own the same action name, the page tells them apart by the request.
`config` is the main case: each screen matches on its `action` field. `prune` is the
other: Conversations sends ids, Delete sends a preview selection.

## Testing

- **Go, the runner:**
  - first in, first out;
  - the duplicate rule;
  - removing a waiting job;
  - Close with waiting jobs;
  - a lock-held retry that later succeeds, and one that times out;
  - `jobsKept` trimming never drops a waiting or running job.
- **Go, the API:**
  - `/api/run` answers with the state and position;
  - `/api/state` lists the queue and recent jobs;
  - remove;
  - 409 only while stopping;
  - `?wait=1` through a queue.
- **Go, deleting actions:**
  - `clean --yes` with a stale previewed plan doesn't delete, and says why;
  - `prune` with a listed conversation that changed or is gone deletes nothing, and says why.
- **Browser:** the 8 tests listed in the audit, on every screen.
  - Real actions finish in under 2 s on the owner's archive, so add a **test-only slow
    action**. Register it only when a test environment variable is set, never in a normal
    panel. Then "running" and "waiting" can be observed reliably.
  - Run the checks with the existing Playwright/CDP approach and record them in a report.

## Constraints

- **The panel's security checks stay as they are** (key, Origin, method). The new POST has
  the same checks.
- Go 1.21 compatibility. `GOOS` vet for macOS, Linux and Windows.
- **The repo is public:** no machine, person or employer names in code, tests or docs.
- **The CLI's own behaviour doesn't change.** The queue is the panel's only.

## Approaches considered

1. **The panel server keeps the queue. Chosen by the owner.**
   - Good: it survives leaving a screen, a reload and a second tab, and fixes every finding
     in one place.
   - Cost: the biggest change, a runner and API change plus every screen moving to one
     helper.
2. **The page keeps the queue.**
   - Good: smaller.
   - Bad: lost on reload or when the tab closes, and every tab has its own line, which
     breaks the owner's rule.
3. **No queue.** Grey out every action while one runs, and fix the screens that forget.
   - Good: simplest.
   - Bad: you must come back and click again, which is not a queue.

## Settled after the builder review (2026-11-29, my calls)

1. **Deleting actions are all-or-nothing.** See goal 6.
   - `clean --yes` carries a fingerprint (hash) of the previewed plan, not the plan itself,
     because the run body is limited to 64 KiB.
   - `prune` carries per-conversation fingerprints.
   - The `prune` test becomes: a changed or missing listed conversation means nothing is
     deleted, and the job says why.
2. **Waiting for the automatic backup.** Before starting an action that takes the archive
   lock, the runner checks the lock.
   - While the lock is held, the job stays at the head of the line, in the state "Waiting
     for the automatic backup to finish". Later jobs wait behind it, so the line stays
     first in, first out.
   - It can be removed from the line, and Stop drops it at once, because it has changed
     nothing yet.
   - After 10 minutes it fails with today's sentence.
   - Every locking action takes the lock before changing anything (checked by the
     reviewer), so the retry is safe for all of them. This covers push, import, pull,
     restore, `clean --yes`, and `prune --yes` and undo.
3. **A screen replays only results that ended while the tab was open.**
   - A tab records when it opened, and a screen replays a result once, only for a job that
     ended after that.
   - A job that ended while no tab was open is still visible in the rail's Recent list, with
     its time and its result or failure. It is never replayed on its screen, so an old
     "Deleted 5 conversations" with Restore can't pop up hours later.
   - Recent shows the last 10 jobs, so a failure stays visible there.
4. **"Add N to Never delete" is one job.** The panel gets one action that runs the existing
   `config keep` code for each id in turn, and stops at the first failure, as the page's loop
   does today. The CLI is unchanged.
5. **Bring in's automatic preview never queues itself.**
   - It starts only when nothing is running or waiting.
   - Otherwise the screen says "Preview first when you are ready: N actions are in line",
     and the button queues it like any click.
6. **Gaps found in the screens table:**
   - Settings also runs `push` with `scanHistory`.
   - Delete old conversations also runs `config keep <project>`.
   - Both are told apart by their request body.
7. **Testing aid:** besides the slow test-only action, there is a test-only delay. Set by
   the same test variable, it holds every action for a few seconds before it starts, so a
   real screen's own action can be observed running.

## Left to the builder

- Field names, the event names, and the text of each status line within the panel's
  existing voice.
- How the shared helper is split, and how the six screens move onto it, one screen per
  commit.
- The retry interval for the lock wait, a few seconds.
- The test variable's name for the slow action.
