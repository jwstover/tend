# Result: holders under launchd on macOS

**A holder survives the daemon's launchd job if it is started in a new session**
(`SysProcAttr{Setsid: true}`). It needs no launchd job of its own. The same works for
a plain `claude -p`. Details and the full table are in `README.md`, "macOS".

Tested 2026-12-28 on macOS 26.7.3, arm64, claude 2.1.358 (haiku).

## Criteria

- **The random-kill test passes on macOS: met.** `acph fuzz -rounds 25`, all ok.
- **Killing the daemon loses nothing, with real Claude: met.** Mid-reply, mid-tool,
  and a permission allowed and rejected; by SIGKILL from a terminal, and by
  `launchctl bootout` with the daemon as a launchd job.
- **A holder keeps running after the daemon's job is stopped: met.** 27 of 27 runs over
  nine ways of stopping it. The control, a plain child, died in all eight ways that
  end its process group, so the test can detect a death.
- **Results and the recommended way are in `README.md`: met.**
- **Design changes are listed: met,** below.
- **Sleep: partly tested.** A pending permission survived about 11 minutes asleep, and a
  reply survived about 12 seconds. A long sleep in mid-reply was not tested.
- **Logout, reboot and the background-item notice: not tested.** They need the user.

## What the design must change

The design gives each holder and each step a systemd or launchd unit of its own.

1. **On macOS, use no unit per holder or step.** Start both as children with
   `Setsid: true`. A launchd job each also works, but loses the environment, working
   directory and open files, and puts what it needs in a plist. Linux still needs
   `systemd-run`. (Logout could still change this: it is not tested.)
2. **Stopping a step differs by system.** On Linux, stop the scope. On macOS, SIGTERM
   the process group and wait; before a SIGKILL, list the descendants and kill them
   too, because Claude's commands run in sessions of their own.
3. **Identify a process by pid and start time,** and read a step's end from its `result`
   line: a later daemon cannot get its exit status.
4. **An upgrade must rename the new binary into place.** Written over in place while a
   holder runs, the new daemon is killed at every start.
5. **The every-minute job may start the daemon,** but only with `Setsid: true` (or
   `AbandonProcessGroup` in that job's plist).
6. **Resolve `node` and `claude` to real absolute paths** before a daemon started by
   launchd uses them. A version manager's shim fails on launchd's `PATH`.
