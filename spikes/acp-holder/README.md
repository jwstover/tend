# Spike: a holder process for ACP sessions (tend task #322)

**Verdict: use a holder.** With one, SIGKILLing the daemon costs nothing: turns
finish, permission requests wait, and no message is lost or repeated. Without
one the turn is lost, and Claude records a pending permission as rejected by
the user.

Tested 2026-12-16 on Linux: claude 2.1.348 (haiku),
`@agentclientprotocol/claude-agent-acp` 0.118.0, ACP v1 unless noted.
Tested 2026-12-28 on macOS under launchd: see [macOS](#macos). Logout and reboot
were not tested.

## Design

The adapter exits as soon as its stdin closes, so the daemon cannot own that
pipe. `acph hold` owns it instead, and does nothing else. It does not parse ACP.

- Every line crossing either pipe is one record in one append-only log. A
  daemon connects with the offset it has applied and gets the log from there.
- A daemon sends `<key> <json>`. A key already in the log is ignored, so
  resending after a crash is safe. Seeing its own line come back in the log is
  the daemon's receipt; there is no separate acknowledgement.
- Agent output goes to the file whether or not anyone is connected, so a slow or
  dead daemon never blocks the agent.
- The newest connection wins. A half line is dropped, never passed on.
- The daemon applies a record and moves its offset in one write. In tend that is
  one SQLite transaction.
- The daemon chooses JSON-RPC ids that are stable across restarts, and saves what
  it means to send before sending it. (The spike gets this from a fixed script.)

## Results

| Daemon killed | With a holder | Without: new adapter, `session/load` |
|---|---|---|
| Mid-reply | Turn finished while it was dead (4955 of 5469 bytes); all 250 lines applied once | Stopped at line 42; the partial reply is kept |
| Permission pending | Still waiting 5 s later; allow ran the command once, reject not at all | Request gone; the transcript says the user rejected the tool call |
| Tool running | Tool finished, ran once | Tool killed; Claude says it "may or may not have run" |

- **Fuzz:** 25 sessions against a fake agent, 712 daemons SIGKILLed at random and
  237 half-written lines. Every message in both directions arrived once, in
  order. The race detector was clean, over far fewer kills.
- **Dropped connection:** 10 drops in mid-reply; the daemon reconnected and nothing
  was taken for dead (the herdr-core #557 failure).
- **Killing the holder** is the right-hand column: the agent goes with it and
  leaves no processes behind.
- **ACP v2 without a holder:** resending the prompt under its `idempotencyKey` does
  not run it twice, but the turn does not continue and the permission is not asked
  again.
- **systemd:** `setsid` is not enough. Stopping the daemon's unit killed a holder
  started as its child. A holder started through `systemd-run --user` survived.
  On macOS `setsid` **is** enough.
- **Memory (RSS):** holder 12 MB, adapter 144 MB, claude 203 MB.

## macOS

macOS 26.7.3 (25G342), arm64, go 1.27.4, node 22.1.0, claude 2.1.358 (haiku), the
same adapter.

**Start the holder as an ordinary child in a new session, made at spawn:**
`SysProcAttr{Setsid: true}` in Go. It needs no plist, no launchd job of its own and
no key in the daemon's plist. When a job ends, launchd kills what is left of the
job's process group; a process in another session is not in it.

The holder itself works as on Linux: 25 of 25 fuzz rounds, and all five `holder-*`
tests with real Claude.

### Start method against way of stopping

Three runs of each, 162 in all, with the fake agent waiting for a permission. Each
waited 30 s after the stop. "Lives" means that holder and agent kept their pids, and
a new daemon then finished the conversation with every message once.

| | A: plain child | A + `AbandonProcessGroup` | B: `setsid`, by the holder or at spawn | B + `AbandonProcessGroup` | D: own launchd job |
|---|---|---|---|---|---|
| `bootout` | **dies** | lives | lives | lives | lives |
| `bootout`, SIGTERM ignored, `ExitTimeOut` 3 | **dies** | lives | lives | lives | lives |
| `kickstart -k` | **dies** | lives | lives | lives | lives |
| `kill -9` | **dies** | lives | lives | lives | lives |
| `kill -9` with `KeepAlive` | **dies** | lives | lives | lives | lives |
| Upgrade, new file renamed over the old | **dies** | lives | lives | lives | lives |
| Upgrade, old file written over | **dies** | lives, see below | lives, see below | lives, see below | lives, see below |
| Short job starts a daemon with `setsid`, exits | lives | lives | lives | lives | lives |
| Short job starts a plain daemon, exits | **dies** | lives | lives | lives | lives |

- **A short-lived job can start the daemon** if it starts it with `setsid`. As a
  plain child the daemon dies with the job; `AbandonProcessGroup` on that job also
  saves it.
- **Never write over the binary in place.** While a holder still runs from it, macOS
  kills every new process started from that file (`OS_REASON_CODESIGNING`), so the
  new daemon cannot start. The holder keeps running. Renaming a new file over it
  works, and also repairs it.
- **A new binary's first start is slow:** 1.3 s here, against 0.015 s after that,
  and many at once wait for each other.
- **D works but gains nothing here.** A plist outside `~/Library/LaunchAgents` can be
  bootstrapped. With `RunAtLoad`, `LaunchOnlyOnce` and no `KeepAlive` it was not
  started again, and launchd removed the job by itself when the holder ended. But
  the job gets launchd's environment, so what it needs must be written into a plist.

### Real Claude

Mid-reply, permission allowed, permission rejected and mid-tool all passed with the
daemon as a launchd job stopped by `bootout`, once each with `setsid` by the holder,
`setsid` at spawn, and D.

- **Environment:** a job gets `HOME`, `USER`, `LOGNAME`, `SHELL`, `TMPDIR`,
  `SSH_AUTH_SOCK` and a bare `PATH`. That is enough if the holder is given absolute
  paths. A version manager's shim is not one: asdf's `node` needs `asdf` on `PATH`,
  and failed. With the real `node` it worked with no variables added. Without
  `CLAUDE_CODE_EXECUTABLE` the adapter ran the Claude it bundles (2.1.347), not the
  installed one (2.1.358), so set it.
- **Login** worked, and no run stopped for a Keychain prompt.

### A plain `claude -p`

The same method works: started with `Setsid: true` and stdout on a file, it ran about
20 s past the `bootout` and ended with a successful `result` line, 3 of 3. So did a
launchd job of its own, 3 of 3.

| Kept from the starter | `setsid` at spawn | Own launchd job | `systemd-run --scope` |
|---|---|---|---|
| Environment | yes | no, only what the plist says | yes |
| Working directory | yes | no, `/` unless the plist says | yes |
| Open files | yes | no, only the plist's stdout and stderr paths | yes |
| Process id | yes, known at spawn | from `launchctl print` | yes |
| Exit status | only to the daemon that started it | `launchctl print`, while the job stays loaded | yes |

- **Find and check it later:** save its pid **and start time** (`ps -o lstart=`); a pid
  alone can be reused. A later daemon cannot get the exit status, so the `result`
  line has to say how it ended.
- **Stop it:** SIGTERM to its process group. Claude then stopped its running command
  and nothing was left, 3 of 3.
- **SIGKILL leaves the command running,** 6 of 6. Claude runs each command in a
  session of its own, so the signal to the group did not reach it, and launchd did not
  stop it either when claude had a job of its own. We found no equivalent of stopping
  a systemd scope: list the descendants (`ps -axo pid,ppid`) *before* a SIGKILL and
  kill those too.

### Sleep

One sleep, with two real Claude sessions, each with its daemon as a launchd job and
its holder started with `setsid` at spawn. Nothing was lost, and in both the journal
is exactly the log.

- **Permission pending, about 11 minutes asleep:** daemon, holder and agent kept their
  pids and the request was still waiting. Allowed after waking, the command ran once.
- **Mid-reply, about 12 seconds asleep:** the reply went on by itself and ended
  normally, all 2000 lines in order. macOS had woken in the background (a dark wake)
  after 12 s, and the reply finished before the long sleep began. So this does not
  show what a sleep long enough to drop Claude's connection does to a reply.

### Not tested on macOS

A long sleep in mid-reply, logout, reboot, and whether macOS shows a background-item
notice.

## Also learned

- The adapter's default mode came from the user's settings (`auto`). Set the mode on
  every new or loaded session, and check the reply: a rejected setting leaves it in
  `auto`, where tools run without asking.
- The adapter pushes `quota/status_update` with the five-hour and weekly limits, so
  a live session needs no `/usage` poll.
- The log holds everything, including the account's email. It needs 0600 and a
  retention rule.

## Not covered

Logout and reboot on macOS, log rotation, a full disk (the holder exits, which ends the
session), upgrading the holder's own protocol, and `session/cancel`.

## Run

    npm ci && go build -o acph .
    ./acph fuzz -rounds 25
    CLAUDE_CODE_EXECUTABLE=$(which claude) ./acph real -root /some/empty/dir
    CLAUDE_CODE_EXECUTABLE=$(which claude) python3 v2check.py /another/empty/dir

On macOS, under launchd (needs `node` itself on `PATH`, not a shim):

    go build -o /short/dir/a . && go build -ldflags '-X main.build=2' -o /short/dir/b .
    /short/dir/a matrix -root /short/empty/dir -new /short/dir/b
    CLAUDE_CODE_EXECUTABLE=$(which claude) /short/dir/a real -root /short/empty/dir2 -launchd spawn-setsid -only holder-
    CLAUDE_CODE_EXECUTABLE=$(which claude) /short/dir/a steps -root /short/empty/dir3

`real`, `steps` and `v2check.py` use your Claude login and a few short haiku turns.
