# Test instructions: holders under launchd on macOS

You are an agent on a Mac. Everything you need is in this file and this
directory. The task numbers below (#322, #329, #330) are in a task tracker on
another machine: don't look them up, and don't edit tasks that happen to have
those numbers here.

## The question

tend is a terminal task tracker that is getting a background daemon. AI agents
must survive that daemon being stopped, crashing or being upgraded. So each
agent runs under a **holder**, a small process that owns the agent's stdin and
stdout and logs both. Read `README.md` here first, then `holder.go`,
`daemon.go`, `fuzz.go` and `real.go`.

On Linux, a holder started as the daemon's child died when the daemon's systemd
unit stopped, even after `setsid`. `systemd-run --user` fixed it. Nothing has
been tried on macOS. Find out:

1. Does the holder itself work on macOS?
2. **How must a holder be started so that it outlives the daemon's launchd job?**
3. Does the same method work for a plain `claude -p` process?
4. What do logout, sleep and reboot do, and does macOS show the user a
   background-item notice?

This is a test, not production code. "It can't be done" is a valid answer if
you can show it.

## Rules

- **The repository is public.** Never commit `agent.log`, `journal.jsonl`, raw
  `launchctl print` output or anything else from a real run: they hold the
  account's email, the environment and local paths. Commit code and summaries.
- Change only files in `spikes/acp-holder/`. It is its own Go module.
- Name every launchd job `com.github.jwstover.tend.spike.<something>`. Never
  touch `com.github.jwstover.tend.schedule-tick`, a real `tend` daemon, or
  tend's database (`~/.local/share/tend`).
- Stop only processes and jobs you started, by pid or exact label. No `pkill` or
  `killall` on `claude`, `node` or `tend`.
- Use haiku and tiny prompts for real Claude runs.
- Don't log the user out, sleep or reboot the machine yourself.
- Report what you saw. If a check could not run, say so; don't count it as passed.

## Setup

You need Go (the version in `go.mod` or later), Node 22 or later, and `claude`
installed and logged in. If one is missing, stop and tell the user.

    git fetch origin && git switch spike/acp-holder
    cd spikes/acp-holder
    npm ci && go build -o acph .

Record `sw_vers`, `uname -m`, `go version`, `node --version` and
`claude --version` for the results.

If you are Claude Code, your shell has variables that mark it as inside a
session. Unset these for every test process: `CLAUDECODE`,
`CLAUDE_CODE_ENTRYPOINT`, `CLAUDE_CODE_SESSION_ID`, `CLAUDE_CODE_CHILD_SESSION`.
Keep `CLAUDE_CODE_EXECUTABLE`, which the commands below set.

Known problems on macOS, from reading the code on Linux:

- `children()` in `real.go` reads `/proc`. On macOS it finds nothing, so "0 of
  its 0 child processes left" proves nothing. Replace it with `pgrep -P` or `ps`
  before trusting the `none-*` tests.
- A Unix socket path is limited to about 103 bytes. `real` adds about 31 to its
  `-root`, so keep the root short.
- `real` exits 0 even when a test fails. Read its PASS and FAIL lines.
- `real` finds the adapter relative to the current directory: run it from here.
- The holder refuses an existing log, so give `real` a new, empty root each time.
- `date +%s%N` may print a literal `N`. Harmless: only lines are counted.

## Part 1: the holder on macOS, from a terminal

    ./acph fuzz -rounds 25
    mkdir -p ~/acph && R=$(mktemp -d ~/acph/r.XXXX)
    CLAUDE_CODE_EXECUTABLE=$(which claude) ./acph real -root "$R"

Expected: all 25 fuzz rounds say `ok`, and all five `holder-*` tests say PASS.
The `none-*` tests show what happens without a holder; they report rather than
pass or fail, so compare them with the table in `README.md`.

If something fails, find out whether macOS or the test is at fault, fix the
spike if it is the test, and record both.

## Part 2: surviving launchd

**The existing commands don't test this.** `acph daemon` never starts a holder;
`fuzz` and `real` do, from your terminal. Running `acph daemon` as a launchd job
and stopping it would prove nothing.

Add a subcommand (say `acph job`) that runs *as the launchd job*, starts a holder
by a chosen method unless one is already running in its state directory, and then
drives it as `daemon` does. For most of this use the fake agent: with `-perm ask`
and no `answer` file, it stays alive with a permission request pending, costs
nothing, and finishes once you write `allow` to `answer` in the state directory.

`internal/launchd/launchd.go` in this repository shows how tend writes a plist
and loads it today (`launchctl bootout` and `bootstrap` in `gui/<uid>`).

### Ways to start the holder

| | Method |
|---|---|
| A | Plain child, **without** `setsid`. The control: `holdCmd` always calls `Setsid`, so add a way to skip it |
| B | Child with `setsid`, as now |
| C | A and B again with `AbandonProcessGroup` set to true in the daemon's plist |
| D | The holder as a launchd job of its own, with its own label, loaded by the daemon |

Add others if you find a better idea. For D, also find out: whether a plist
outside `~/Library/LaunchAgents` can be bootstrapped, how the job is removed once
the holder exits, and that it is never restarted (a restarted holder would be a
new agent).

Guesses to check, not facts: launchd may kill the job's process group when it
ends, which would kill A, and spare B and C. `bootout` may go further than an
ordinary exit.

### Ways the daemon goes away

1. `launchctl bootout`
2. `launchctl kickstart -k`
3. `kill -9` of the daemon, with and without `KeepAlive`
4. An upgrade: `bootout`, replace the binary with a rebuilt one, `bootstrap`.
   Replace it by renaming a new file over it, and separately by writing over it
   in place, while the holder still runs from the old one
5. A short-lived job that starts the daemon as a detached process and exits.
   tend has a job that runs every minute and can start the daemon this way

### For every combination

1. Before: record pid, ppid, pgid and session of daemon, holder and agent
   (`ps -o pid,ppid,pgid,sess,stat,command -p ...`).
2. Do it, then wait at least 30 seconds, since launchd can kill late (its default
   `ExitTimeOut` is 20 seconds). Set `ExitTimeOut` low in some runs and have the
   daemon ignore SIGTERM in one, to see the forced kill as well.
3. After: are holder and agent alive, with the same pids?
4. Start a new daemon on the same state directory, write `allow` to `answer`, and
   let it finish. `checkJournal` must pass, and the agent must have received each
   message once.

Run each combination at least three times. Method A dying in at least one case
shows that the test can detect a death. If nothing ever dies, first suspect the
test.

### With real Claude, started from launchd

With the best method, repeat the mid-reply, permission (allow and reject) and
mid-tool tests with the daemon running as a launchd job and `bootout` instead of
SIGKILL. launchd gives a job a bare PATH and a different environment from your
terminal, so check in particular:

- which variables the job needs (`PATH`, `HOME`, `CLAUDE_CODE_EXECUTABLE`, ...)
- that Claude's login works there, including any Keychain prompt

## Part 3: a plain `claude -p`

tend also runs workflow steps as plain `claude -p` processes with no holder. Start
one from the launchd job by the best method, with stdout going straight to a file:

    claude -p --model haiku --output-format stream-json --verbose "<a short prompt that takes ~20 s>"

`bootout` the job midway. The file must still end with a `"type":"result"` line.

On Linux this uses `systemd-run --scope`, which keeps the starter's environment,
working directory, open files, process id and exit status. Say which of those the
macOS method keeps, and how a daemon can find, check and stop the process and all
its children later.

## Part 4: logout, sleep and reboot (needs the user)

Do this last, because it can end your own session. First commit and push the
results so far, and write a "Resume here" section at the end of this file: what is
running, its pids and state directory, and the exact commands to run afterwards.
Keep the state under `~/acph`, since `/tmp` may be cleared.

Then ask the user to do each of these, one at a time, and check afterwards:

- **Sleep** for a few minutes with a session waiting for permission, and once in
  mid-reply. Does the session go on after waking?
- **Log out and in.** Do holder and agent survive? Does the daemon's job return?
- **Reboot.** Nothing should survive. Check that a stale socket or a leftover job
  doesn't confuse the next start.

Also ask the user whether macOS showed a background-item notice ("... can run in
the background"), for which method, what name it gave, how often, and what appears
in System Settings > General > Login Items. You can't rely on seeing it yourself.
If the user would rather not do some of these, record them as not tested.

## Reporting back

1. Update `README.md`: a macOS section with the versions, a table of start method
   against way of stopping, **the recommended way to start a holder** with the
   plist keys or calls it needs, the `claude -p` answer, and what was not tested.
   Correct the places that say macOS was not tested.
2. Add `MACOS-RESULT.md`, a summary to paste into the task tracker, with:
   - each criterion below marked met, not met or not tested, and how it was checked
   - what tend's design must change, if anything. The design says each holder and
     each step gets its own systemd or launchd unit
3. Remove your launchd jobs and plists, stop your processes, and delete `~/acph`.
   Confirm with `launchctl list | grep tend.spike`.
4. Commit on `spike/acp-holder` and push it. You have permission to push this one
   branch. Plain git is fine. No force-push, no other branches, no pull request.
   Use a subject like `test: run the holder spike under launchd` and end the
   message with a `Tend-Task: 330` trailer.

Criteria:

- [ ] The random-kill test passes on macOS.
- [ ] Killing the daemon mid-reply, mid-tool and with a permission waiting loses
      nothing, with real Claude.
- [ ] A holder keeps running after the daemon's launchd job is stopped, or we know
      that it can't.
- [ ] The results and the recommended way to start a holder are in `README.md`.
- [ ] If the design has to change, `MACOS-RESULT.md` says how.

## Resume here

Parts 1 to 3 and the sleep tests of Part 4 are done (2026-12-28); see `README.md`,
"macOS", and `MACOS-RESULT.md`. Left in Part 4: a long sleep in mid-reply (skipped; turn
the network off first, or macOS may wake by itself), logout, reboot, and the
background-item notice. Logout matters most: it could change the recommendation.
Nothing is running and no launchd job is loaded. `~/acph` on the Mac still holds the
raw logs of these runs: never commit them, and delete the directory once Part 4 is
done or dropped. After Part 4, update both files.
