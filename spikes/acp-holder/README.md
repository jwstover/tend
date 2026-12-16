# Spike: a holder process for ACP sessions (tend task #322)

**Verdict: use a holder.** With one, SIGKILLing the daemon costs nothing: turns
finish, permission requests wait, and no message is lost or repeated. Without
one the turn is lost, and Claude records a pending permission as rejected by
the user.

Tested 2026-12-16 on Linux: claude 2.1.348 (haiku),
`@agentclientprotocol/claude-agent-acp` 0.118.0, ACP v1 unless noted.
**macOS and launchd were not tested.**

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
- **Memory (RSS):** holder 12 MB, adapter 144 MB, claude 203 MB.

## Also learned

- The adapter's default mode came from the user's settings (`auto`). Set the mode on
  every new or loaded session, and check the reply: a rejected setting leaves it in
  `auto`, where tools run without asking.
- The adapter pushes `quota/status_update` with the five-hour and weekly limits, so
  a live session needs no `/usage` poll.
- The log holds everything, including the account's email. It needs 0600 and a
  retention rule.

## Not covered

macOS and launchd, log rotation, a full disk (the holder exits, which ends the
session), upgrading the holder's own protocol, and `session/cancel`.

## Run

    npm ci && go build -o acph .
    ./acph fuzz -rounds 25
    CLAUDE_CODE_EXECUTABLE=$(which claude) ./acph real -root /some/empty/dir
    CLAUDE_CODE_EXECUTABLE=$(which claude) python3 v2check.py /another/empty/dir

`real` and `v2check.py` use your Claude login and a few short haiku turns.
