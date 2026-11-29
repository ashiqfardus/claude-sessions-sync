# Bring in: pick conversations, and one conversation per handoff: design

Date: 2026-11-29. Status: approved by the owner 2026-11-29 ("approve as written"). Build after the panel queue. A builder review
on 2026-11-29 raised nine questions. Each is settled in the text, marked "Reviewer
question N; my call".
Layout: the owner chose option A, "one list, newest first", from three mockups on
2026-11-29. The mockups were local only. The screen is described under "The panel".

## Why

The owner's work moves from computer to computer: A, then B (which brings in A's work),
then C (which brings in A's and B's). The owner rarely uses one conversation on two
computers at the same time.

Bring in today does all of this in one go, and the owner can't see or choose what comes in:
- **Preview** shows a row for each project and each work folder, with counts like
  `0 filed, 130 already present`. It never names a conversation, so the owner can't tell
  what will arrive.
- **Preview hides updates and forks.** A conversation that is already here always counts
  as "already present", even when the real run will update it or file a fork (issue #13).
- **Nothing can be chosen.** Neither the panel nor the CLI can bring in only some
  conversations.

What happened on 2026-11-29:
1. Computer B brought in a conversation from A, but got an old copy.
2. B's editor reopened that copy and appended 4 automatic entries. Nobody typed in them.
3. The next Bring in found the copies "continued on both" and filed A's copy as a second
   conversation with a new id.
4. The owner had to merge them by hand.

The preview had shown none of this.

## Goals

1. **Preview lists conversations, not projects.** It has one row per conversation that is
   not here, or that differs from the copy here, from any number of other computers,
   newest first. Each row has a tag:
   - **New:** not on this computer.
   - **Newer there:** this computer's copy is behind.
   - **Continued on both:** each side has real turns the other lacks.
   - **May still be downloading:** see "Still downloading" below; my call.
2. **Pick, then bring in.** Each row has a tick box. Bring in files only the ticked rows.
3. **One engine.** The preview and the run use the same code, so the list never promises
   what the run won't do. That was the owner's choice of approach.
4. **A conversation shows once.** When several other computers hold the same
   conversation, it is listed once, from the copy that holds all the others. Today, C
   bringing in from A and B can file A's older copy, and then B's copy either updates it
   or is skipped, depending on bucket order and `--update`.
5. **Automatic entries don't fork, in either direction.** A copy whose only additions over
   another copy are automatic entries (defined below) counts as *behind* that copy.
   - When this computer's copy is the one with automatic additions, the row is **Newer
     there**. The other copy replaces it, and this computer's copy is backed up first. No
     second conversation.
   - When an archived copy is the one with automatic additions, for example B's old copy
     reopened and pushed, it counts as behind. It is never listed and never chosen as
     "the copy that holds the others". Without this rule the 2026-11-29 incident would
     simply happen again on A or C. (Reviewer question 1; my call.)
6. **Real turns on both sides: the owner chooses.** The choices are keep mine, use theirs,
   or keep both. "Keep both" is today's fork. The default is keep both, which is my call:
   nothing is hidden and nothing is lost.
7. **Work folders: one box.** "Also bring the folders you worked in" is on by default and
   brings all of them. That was the owner's decision. There is no per-folder picking.
8. **The CLI can do all of it.** The owner's standing rule is that everything the panel
   does, the terminal does too. Selecting, choosing and the per-conversation list all get
   flags.
9. **The preview stays fast.** Only conversations present on both sides, whose archived
   copy changed since it was last compared, are read in full. Everything else comes from
   the index shards and file stats.

## Non-goals

- **Writing two branches into one transcript.** It was tested on 2026-11-29 with Claude
  Code 2.1.332: one transcript held two branches from the same point, and
  `claude -p --resume` was run on it.

  | Branch last in the file | Newest branch | Branch Claude Code continued |
  |---|---|---|
  | BANANA | BANANA | BANANA |
  | APPLE | BANANA | **APPLE** |

  Claude Code continues the branch that is last in the file. The other one stays in the
  file but the conversation can't see it. So a "merge" here always means one copy wins
  and the other is backed up, never both in one file. The `/resume` picker and the
  VS Code list were not tested with such a file.
- **Picking individual work folders, rules, skills or plugins.** Their checkboxes stay as
  they are today.
- **Changes to `clean`, `prune` or the archive layout.** Import still only reads the
  archive. `push` gets exactly two small changes, both described below: a last-uuid field
  in index rows, and overwriting its own archived copy after a replacement.

## Anti-goals

- **The list and the run disagree.** The preview must not show something different from
  what the run then does.
- **Turns are lost silently.** Every local transcript that is replaced, or set aside by
  "use theirs", is backed up first.
- **The preview gets slower.** It should not be slower than today's on a streamed Drive,
  where reading a file downloads it.

## How it works

### Which copy and which tag (the import engine)

For each conversation id in the matched projects of other computers:

1. **Collect every archived copy of it.** That means every bucket, including a zipped
   copy and, on a shared layout, `forks/<bucket>/<id>/<machine>`.
2. **Choose the copy that holds all the others** (`claude.Compare` returns Extends or Same
   against each). Other computers' copies only go to a full comparison when their sizes
   or dates differ.
   - If no copy holds all the others, because two other computers forked from each other,
     list each branch as its own row. Today's import would file the second one as a fork
     anyway, and this design doesn't change that.
3. **Compare the chosen copy with this computer's copy.**

| This computer | Result of the comparison | Tag | Ticked by default |
|---|---|---|---|
| no copy | (not compared) | New | yes |
| has a copy | Same | not listed; counted as "N up to date" | (not listed) |
| has a copy | archived copy Extends local | Newer there | yes |
| has a copy | local Extends archived copy (Behind) | not listed; push sends it | (not listed) |
| has a copy | Forked, local-only entries all automatic | Newer there | yes |
| has a copy | Forked, a real turn on both sides | Continued on both | yes, with "keep both" |
| has a copy | Unknown (no uuids to compare) | today's date-and-size rule decides | as today |

### Automatic entries

The entries in this computer's copy that the archived copy lacks are **automatic** when
none of them is a typed prompt or a real model reply.

Counted as automatic, judged on the 2026-11-29 transcripts:
- **Entries that are not turns:** `queue-operation`, `attachment`, `last-prompt`,
  `cost-state`, `mode`, titles, `history-suppression` and similar.
- **User entries that nobody typed:**
  - content that is only `tool_result` blocks;
  - `origin.kind` of `task-notification` or `peer`;
  - `promptSource` of `system` or `sdk`.
- **Assistant entries with `model: "<synthetic>"`,** for example "No response requested."

Not automatic:
- A user entry with text content and either no `origin` or `origin.kind == "human"`.
- An assistant entry from a real model.

**Anything not recognised counts as real.** The test is conservative: when unsure, the
conversation goes to the owner as "Continued on both" instead of being replaced.

**A queued prompt is real.** That is an `attachment` of type `queued_command`, which
`fork.go`'s `queuedPrompt` already treats as the user's own turn: the user typed it, even
if it never ran. (Reviewer question 6; my call.)

The same test runs wherever two copies are compared: this computer's copy against the
archive's, and archived copies against each other when choosing the copy that holds the
others.

### Still downloading (my call; the owner can drop it)

The archived transcript can be smaller than the size its owner's index shard records for
it. That may mean the sync client hasn't finished downloading it. In that case:
- tag the row **May still be downloading**;
- leave it **unticked but pickable**, so a false alarm never blocks a conversation;
- say: "Your Drive may still be downloading this one. Preview again in a minute."

This was the likely cause of the old copy on 2026-11-29, though that wasn't confirmed. The
check is cheap, because the index row and a stat are enough.

Skip the check where the index can't speak for the file:
- zipped copies;
- on a shared layout, a conversation whose own copy lives in `forks/`.

(Reviewer question 8; my call.)

### Keeping the preview fast

- **New:** the index row plus "no local file with this id". Nothing is read.
- **Push records each transcript's last entry uuid in its index row** (new field). Reading
  the tail of a transcript push is already copying is cheap.
- **Present on both sides, same last uuid:** if the index row's last uuid equals the last
  uuid of this computer's copy, the pair is Same. Nothing in the archive is read. This
  covers most imported conversations, because path rewriting changes bytes but not uuids.
- **Present on both sides, last uuids differ:** compare as described above. Cache the
  archived copy's size and mtime and the result, per conversation, in this computer's
  `~/.claude` (beside the existing import records), so an unchanged pair reuses the
  result.
- **Rows written before this change have no last uuid.** For them the preview falls back
  to comparing. So the first preview after upgrading can be slow on a streamed Drive,
  until each other computer has pushed once on the new version. The preview says so in
  its progress line ("comparing 37 conversations; faster once the other computers
  update"). (Reviewer question 5; my call.)
- **Progress:** lines as today, counted per conversation compared.

### Bringing in

- **The run gets the ticked rows** and files or updates only those. A conversation that
  isn't ticked is left alone, on disk and in the import records.
- **"Update conversations that continued on another computer" stays, and keeps today's
  meaning.** It is the panel box, on by default, and `--update` on the CLI, off by
  default.
  - Without it, nothing already on this computer is touched.
  - Rows that would change an existing conversation are still listed, but unticked and
    unpickable, with the reason: "Tick 'Update conversations…' to bring this in" in the
    panel, and "needs --update" on the CLI.
  - So the list still says exactly what the run will do.
  - It still controls memory files, fork refresh and work-folder updates, as today.
  - (Reviewer question 2; my call: keep existing behaviour.)
- **Backups only when something would be lost.**
  - A plain "Newer there", where the archived copy only extends this one, needs no
    backup, as today.
  - An automatic-only replacement or "use theirs" first moves this computer's transcript,
    plus its session folder if it changes, to a dated folder under `~/.claude`.
    `repoint-backup` is the existing precedent; the builder chooses the name. Then the
    archived copy is filed as today's update does.
  - Backups older than 30 days are deleted at the start of the next import, with a log
    line.
  - (Reviewer question 9; my call.)
- **In use.** A conversation whose local transcript changed in the last 10 minutes is
  probably open in Claude or VS Code. An editor that keeps writing to the old copy after
  a replacement would chain new entries onto a branch that no longer exists.
  - The row gets the note "Close this conversation in Claude or VS Code first". It stays
    pickable, because the owner's normal flow is to close it and bring it in right away.
  - Right before writing, the run checks that the transcript is unchanged since the
    preview. If it changed, the run skips it and says why.
  - (Reviewer question 4; my call.)
- **Keep mine:** nothing is written. The choice is recorded with the archived copy's last
  uuid, so the row stops showing until the other computer adds turns.
- **Keep both:** today's `fileFork`, unchanged.
- **After a replacement, push replaces this computer's own archived copy.** The local copy
  is now the other computer's copy. Today push sees Forked and another bucket holding all
  of the local copy's turns, so it writes nothing, and the abandoned branch stays in this
  computer's bucket. The other computers would then be offered it.
  - Import records each conversation it replaced.
  - The next push overwrites this computer's own archived copy of exactly those, or
    drops it when another bucket holds the whole local copy, and clears the record.
  - The local backup keeps the abandoned branch.
  - (Reviewer question 3; my call.)
- **Work folders, plugins, rules and skills:** each behaves as its checkbox does today.

### The panel (option A)

What the owner sees on Bring in, after Preview:

```
Bring in work from another computer
[All computers v] [All projects v]   9 conversations from 2 computers · 214 up to date
[x] Select all
--------------------------------------------------------------------------------
[x] /mcp                                  B · Home folder     today 09:29   1.3 MB  New
[x] continue the branch review…           B · web-app         today 08:57   115 MB  Newer there
[x] today did lots of tests…              B · Home folder     27 Nov 16:08   60 MB  New
[x] fix the report export…                B + C · api         27 Nov 13:31   22 MB  New (also on C)
[x] change of plan for the deploy…        C · web-app         26 Nov 19:04   10 MB  Continued on both [Keep both v]
[ ] large data import notes               C · api             25 Nov 10:12   48 MB  May still be downloading
--------------------------------------------------------------------------------
[x] Update conversations that continued on another computer              (as today)
[x] Also bring the folders you worked in (28 have changes)
    Plugin settings · Rules and skills · Fix file paths · Advanced        (as today)
[Bring in 5 conversations]   [Preview again]
```

- **Columns:** title (the index's first prompt), the computer or computers, the project
  here, last activity, size, tag. A row is one line on a desktop and stacks on a phone.
- **Long lists** use the existing `pager.js`.
- **Filters** narrow the list. "Select all" applies to what the filters show.
- **Ticks don't need a new preview.** Changing an option still does, as today ("Options
  changed: preview again").
- **The project table becomes a short summary,** "Where things go (12 projects) >". It
  opens by itself when a project needs a folder chosen, or has several candidates. Those
  rows stay as they are today.
- **The Bring in button** names how many conversations it will bring. After the run, the
  result line names what came in and the backups made.

### The CLI

- **`import --dry-run`** prints one line per listed conversation: tag, title, computer(s)
  and project. This fixes issue #13 for the CLI too.
- **`--json`** returns a `conversations` array:
  `id, title, project, localPath, computers, updated, size, status, choice`.
- **`import --only <id,...>`** brings in only these conversations. Without it, everything
  listed that the options allow is brought in, as today.
- **`--use-theirs <id,...>` and `--keep-mine <id,...>`** answer "Continued on both".
  Without them, a conversation in that state is kept both.
- **A row is named by its conversation id, or by `id@computer`** when one conversation has
  more than one listed branch, because two other computers forked from each other.
  - A bare id that matches several rows is an error that lists the `id@computer` names.
  - At most one "use theirs" per conversation: the panel offers it as a choice of
    computer for that conversation, not per row.
  - (Reviewer question 7; my call.)
- **`pull`** takes the same flags, because it runs the same engine.

## Constraints

- The panel and the CLI share the engine. The panel adds no logic of its own.
- Go 1.21 compatibility, because CI has a 1.21 job. Check macOS, Linux and Windows with
  `GOOS=... go vet`.
- The repo is public: no machine, person or employer names in code, tests, fixtures or
  docs.
- Streamed Drive: never read the whole archive to draw the list.

## Approaches considered

1. **The import engine builds the list. Chosen by the owner.** The preview is the real
   run without writing, and it returns per-conversation rows.
   - Good: the list and the run can't disagree.
   - Cost: the preview has to compare conversations that are on both sides. The
     comparison cache keeps that to the changed ones.
2. **The panel builds the list from the index shards.**
   - Good: instant.
   - Bad: a second implementation decides the tags, so it can disagree with the run,
     which is the problem in issue #13.
3. **Keep the project table and add a per-project drop-down.**
   - Good: the smallest change.
   - Bad: still project-first, which is what the owner finds hard to read.

## Left to the builder

- Flag names, the JSON field names, the name of the backup folder, and where the
  comparison cache lives.
- Ordering ties, and the exact phone layout.
- How the "Keep mine" record is stored.
- The wording of progress lines.
