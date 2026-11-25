# coordinate-parallel-agents

One coordinator agent splits a large task across several parallel execution agents ("lanes"), keeps them moving, and accepts the result. This skill is drawn from bot-chat P0 to P3 (2026-11). Its later goal is to become working guidance for Sous's supervisor 主管 and project leads 负责人, who run their own sub-agents.

## When to use

- A task spans several packages or apps and can be split by file boundaries.
- The coordinator decides, plans, and accepts. The lanes research, code, and verify.

## Prerequisites

- A written plan (`work/specs/<slug>/`). For each lane it gives the files the lane owns, the interfaces it depends on, and how to accept its work.
- A way to message each lane and to read its queue before sending (for BaoCode: `session_send`, `session_read`).

## Steps

1. **Split by file ownership, not by feature.** Each file has one owner lane. A lane never edits another lane's files unless the coordinator reassigns them. Shared assembly files (wiring, routers) are the usual bottleneck. Give them to a lane with little else to do, and reassign early if that lane falls behind.
2. **Write each brief so it stands alone.** State the goal, the files the lane owns, what is already decided, what is out of scope, which tests to run, and the report format. Start with a guard line: if the lane is in read-only mode, it stops and says so.
3. **Fix decisions in the spec before work starts.** Give rules with both a positive and a negative case (for example "non-Git: every Git field empty plus a digest; Git: every pin complete"). Leave UI copy, sizes, and icons out of the executors' hands: write the final values in the spec, and tell them to stop and ask about anything the spec does not cover.
4. **One instruction in one place.** Send a must-act task as exactly one message. Replies to a lane's report also land in its queue, so keep them to one line. A busy lane reads nothing until its turn ends. Before resending anything, read its queue: the lane has probably not read it yet. If the queue has gone stale, send one message saying "以此为准，之前的作废" and ask the user to delete the stale items.
5. **Relay cross-lane dependencies yourself.** Lanes cannot reliably message each other. "I told G2" often means nothing arrived. When lane X finishes something lane Y waits for, read Y's queue, and if the notice is not there, forward it with the exact facts Y needs (state codes, test names, error codes).
6. **Keep the shared build green.** A lane must not leave half-done edits that break compilation for the others. It lands work in steps that compile, or keeps the work out of the shared tree until it compiles.
7. **Run targeted tests during development.** Lanes run `-run <name>` on the packages they touched, kept to a few minutes. One full 30-minute suite blocks that lane's queue for the whole run. Run the full suite (with race) once, on the final tree, by one lane.
8. **Keep reports short.** At most 10 lines: what changed (file:line), the exact commands, and the results. No pasted logs. A long report costs the coordinator tokens on every read.
9. **Verify evidence yourself.** Read the screenshot, the cited line, the test name. A screenshot labelled "scrolled to bottom" may not be. Ask for a measurable assertion in a test (for example `scrollTop === scrollHeight - clientHeight`, then click the control and check its effect) instead of a visual claim.
10. **Correct your own mistakes in one message.** When a lane flags that one of your rules is wrong, check it, then send every affected lane one corrected rule that covers both cases.
11. **Self-check the process on a cadence**: about every 5 lane reports or every 45 minutes, whichever comes first. Check at once when:
    - a lane has waited on another for more than 20 minutes;
    - a queue holds more than 2 items;
    - the same issue has bounced back twice;
    - one test run takes more than 10 minutes;
    - a lane is idle while work it could do is blocked.
    
    Then cut or reassign dependencies, narrow long test runs, prune work that is not essential into the backlog, and shorten reports. Tell the user only about changes in scope or the estimate.
12. **Prune to ship sooner.** Move hardening that has a fallback already, nice-to-have display detail, and later phases to `work/specs/backlog.md`. Write down why each is safe to defer.
13. **Separate pre-existing flakes from regressions.** When a test fails only under a full loaded run, rerun it alone and on a clean HEAD. If it also fails there, it is not this change's fault. Record it in the backlog with the first error and do not block on it. Never fix it by only raising timeouts.
14. **Watch lanes that report "done" before they have read their queue.** Their queue still holds old instructions they will work through. Reply with just what is left, so they do not redo finished work.

## Done when

- Every task box in the spec is checked, backed by evidence that cites file:line and test commands.
- One full test and race run on the final tree passes, and the flakes it shows are recorded in the backlog.
- `wok check` passes, scratch directories are deleted, and the lasting conclusions are moved into `docs/`.
- Every lane is told to stand by, and none is left with queued work.
