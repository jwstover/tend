# AGENTS.md — `tend`, a terminal-native personal task tracker

> The project is named `tend` (binary `tend`, module `github.com/jwstover/tend`). Capture dumps tasks in; the TUI is where you *tend* to them.
> This document orients a Claude Code session on the tech stack, architecture, and purpose of the project as they exist today. It is not a roadmap — planned and in-progress work lives in `tend` itself, not here.

---

## 0. How to work on this project

- Keep the tree compiling and green: run `go build ./...` and `go test ./...` after every meaningful change; run `make lint` (`golangci-lint`) before considering work done.
- Prefer the standard library. The non-stdlib dependencies in §3 are each a deliberate, justified exception, not a precedent for adding more casually.
- When a decision isn't specified here, choose the simplest option that respects the layering in §4 and leave a `// TODO(owner):` note rather than inventing scope.
- This is a personal, single-user tool. It gets used daily, so correctness and a fast capture path matter more than generality.

---

## 0.1 Commit convention (Conventional Commits)

Releases are automated. Every commit subject **must** follow Conventional Commits:

```
<type>(<optional scope>): <imperative subject>
```

- **Types:** `feat` (user-visible feature → minor bump), `fix` (bug fix → patch bump), `refactor`, `docs`, `test`, `chore`, `ci`, `build`, `perf`. Only `feat`, `fix`, and breaking changes appear in the CHANGELOG and trigger a release.
- **Scopes** (optional, lowercase): `tui`, `cli`, `store`, `task`, `workflow`, `runner`, `agent`, `sessions`, `mcp`, `jira`, `vcs`, `ci`. Omit when a change spans layers.
- **Breaking changes:** append `!` after the type/scope (`feat(cli)!: …`) or add a `BREAKING CHANGE:` footer. Pre-1.0, these bump the **minor** version, not the major.
- **Keep the existing body style:** a narrative body explaining the *why*, plus the `Co-Authored-By:` trailer. Conventional Commits only constrains the subject line.
- **Releases run via release-please** (see §11): merging to `main` updates a release PR with the CHANGELOG and version bump; merging that PR tags and publishes. **Never hand-edit `CHANGELOG.md` or create tags manually.**

---

## 1. What this is

A fast, keyboard-driven, terminal-native personal task/project tracker for a single user who lives in the command line. It started as a todo.txt-style TUI (inspired by `webstonehq/tuxedo`) with a real data model — long-form descriptions, sub-tasks, a custom workflow — and has since grown a second, closely related purpose: giving Claude Code agent sessions a durable, task-shaped home to work from.

Concretely, `tend` now does four things:

1. **Tracks tasks.** One local SQLite file, one user, no multi-user sync. A node daemon (tend task #325, design #322) runs the agent workflows and the agent sessions over ACP (§8, "The daemon", "Sessions over ACP"); tracking tasks never needs it. Every task belongs to exactly one **project** (a workspace) and carries zero or more **tags** (labels).
2. **Manages Claude Code sessions bound to those tasks.** It launches, backgrounds, and resumes `claude` sessions tied to a task (via `tmux`), observes their status, logs a recap when one ends, and exposes the bound task's read/write surface to the running session over MCP.
<<<<<<< HEAD
3. **Runs multi-step agent workflows on those tasks.** A workflow is a reusable, authored-in-the-TUI graph of steps — agent steps, each a session over ACP on Claude or Codex, and human gates — joined by edges keyed on outcome (`done`, `approve`, `reject`, …). Running one on a task has the daemon drive the steps in turn, hands each step's deliverable to the next, parks at gates, and can be paused, taken over interactively, resumed after a crash, or cancelled — all from the TUI, with every bit of state in the same SQLite file (§8, "Workflows").
4. **Schedules workflow runs.** A schedule is a cron timer on a workflow run bound to a task: when it is due, `tend schedule tick` has the daemon create an ordinary pending run, so a recurring job (a morning review, a weekly sweep) needs no one at the keyboard. The tick is a one-shot process fired every minute by a launchd agent (`tend schedule install`), with the TUI's own ticker as a backup while it is open (§8, "Schedules").
=======
3. **Runs multi-step agent workflows on those tasks.** A workflow is a reusable, authored-in-the-TUI graph of steps — headless `claude -p` agent steps and human gates — joined by edges keyed on outcome (`done`, `approve`, `reject`, …). Running one on a task has the daemon drive the steps in turn, hands each step's deliverable to the next, parks at gates, and can be paused, taken over interactively, resumed after a crash, or cancelled — all from the TUI, with every bit of state in the same SQLite file (§8, "Workflows").
4. **Schedules workflow runs.** A schedule is a cron timer on a workflow run bound to a task: when it is due, `tend schedule tick` has the daemon create an ordinary pending run, so a recurring job (a morning review, a weekly sweep) needs no one at the keyboard. The tick is a one-shot process fired every minute by a launchd agent on macOS or a systemd user timer on Linux (`tend schedule install`), with the TUI's own ticker as a backup while it is open (§8, "Schedules").
>>>>>>> origin/main

It also makes one narrow, non-blocking outbound network call: expanding a pasted Jira issue URL into a real title. That call — and everything the Claude Code integration shells out to — always degrades quietly on failure; nothing in `tend`'s own workflow blocks on the network or on an external binary being present.

## 2. The core design principle (read this twice)

The system this replaces always failed for one reason: **capture was too slow, so the task list stayed incomplete, so it stopped being trusted, so it got abandoned.**

Therefore the entire design obeys one rule:

> **Capture is a dump. Organization is a separate, later act.**

Concretely:

- Capturing a task requires **nothing** — no project, no due date, no state. A bare title is a complete, valid task (it lands in the default `Unsorted` project).
- The capture command (`tend add`) **does not start the TUI**. It opens the DB, inserts a row, and exits — sub-100ms, perceptually instant. A pasted Jira URL still returns fast: the summary lookup is a best-effort enrichment, not a gate.
- All richness — long-form body, sub-tasks, links, state, project, tags, agent sessions — is added **later**, in the TUI, when the user is *processing*, not when they're *capturing*.
- Captured items land in an `inbox` state. Triage (processing the inbox) is a first-class, batched TUI flow, because an un-triaged inbox is just a graveyard with a friendlier name.

Every feature decision defers to this principle. If a feature adds friction to capture, it goes behind capture.

## 3. Tech stack

**Language / toolchain**
- Go `1.26.4` (see `go.mod`).

**TUI layer — Charm, v2 line:**
- `charm.land/bubbletea/v2` — the framework (The Elm Architecture: Model / Update / View).
- `charm.land/lipgloss/v2` — styling and layout.
- `charm.land/bubbles/v2` — prebuilt components (`list`, `viewport`, `textinput`, `key`).
- `charm.land/glamour/v2` — renders the markdown body to styled ANSI for the detail pane. Pure (same input → same output), so it's safe inside the Update/View loop.

**Data layer**
- `modernc.org/sqlite` — pure-Go SQLite, no cgo. This gives a single static, cross-compilable binary. Do not use a cgo driver.
- `sqlc` — a dev tool / code generator, not a runtime dependency. Write SQL in `internal/store/queries`, run `sqlc generate` (or `make generate`, which also writes the daemon API's `openrpc.json`), get type-safe Go in `internal/store/gen`. No ORM, no query builder.
- `github.com/pressly/goose/v3` — embeds `.sql` migrations (`internal/store/migrations`, via `embed.FS`) and applies them on startup.

**CLI layer**
- `github.com/spf13/cobra` — the command tree.

**Agent-session layer (Claude Code integration)**
- No Go dependency here — `internal/agent` shells out directly to two external binaries, each treated as an optional capability, not a hard requirement:
  - `claude` — the Claude Code CLI. Launched/resumed via `exec.Cmd` built by `internal/agent`, handed to the TUI's `tea.ExecProcess` for the terminal handoff.
  - `tmux` — wraps `claude` so a session can be backgrounded and later reattached (including from a second `tend` process). Runs on a dedicated `-L tend` socket with a generated config; never touches the user's own tmux server or config.
- `github.com/modelcontextprotocol/go-sdk` — the official Go MCP SDK, used by `internal/mcpserver` to expose task read/write tools to a running `claude` session over stdio.
- `terminal-notifier` (optional) — makes the `notify` step tool's desktop notifications clickable (`-open <url>`, or `-activate <bundle id>` to bring the terminal forward). Without it `internal/notify` falls back to `osascript`, which still notifies but whose click does nothing useful. After every `brew install`/`brew upgrade` it must be registered once, or macOS never lists it under Notifications and refuses to send (Homebrew's build is ad-hoc signed): `/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -f "$(brew --prefix)/Cellar/terminal-notifier/<version>/terminal-notifier.app"`.

**Version-control layer (diff adapter)**
- No Go dependency — `internal/vcs` shells out to `git` and, in a GitButler workspace, `but`, each an optional capability: a missing binary surfaces as `vcs.ErrNoGit` / `vcs.ErrNoBut` and callers degrade quietly. Read-only commands only (`status`, `diff`); never `but push` or any write.
- The `D` handoff to an external diff tool (§7) also runs whichever of `delta`, `difft`, `tig`, `diffnav`, `nvim` (diffview), `lazygit`, `but` or `less` the `diff_tool` setting names, each optional; `internal/vcs/difftool.go` only builds the command.

**Jira integration**
- `net/http` (stdlib) — a single GET per pasted issue URL, bounded by a short timeout.
- The workflow runner's step-telemetry receiver (`internal/telemetry`) is plain stdlib `net/http` + `encoding/json` — no OpenTelemetry SDK, no new dependency.
- `github.com/zalando/go-keyring` — stores Jira credentials in the OS keychain, never in a config file.
- `golang.org/x/term` — reads the API token from a terminal without echoing it.

**Daemon**
- `golang.org/x/sys/unix` — for reading a Unix socket peer's uid, which the standard library cannot do on macOS, and for making a holder a child subreaper on Linux.

**Explicitly rejected:** any ORM (GORM/ent), any cgo, any web framework. Go composes libraries; it does not need a Phoenix-style framework here.

### A note on Bubble Tea

Bubble Tea is The Elm Architecture: a `Model`, `Update(msg) (Model, Cmd)`, and `View()`. The single most important rule: **`Update` stays pure; all side effects are `tea.Cmd`s that return a `Msg`.** A DB read, a `claude`/`tmux` invocation, or a Jira lookup is never a blocking call inside `Update` — it's a `Cmd` that runs off the loop and sends a message back (e.g. `tasksLoadedMsg`, `sessionFinishedMsg`, `pollTickMsg`). Keep the Model thin: it holds UI state and dispatches to `store`/`task`/`agent`; business logic does not live in `Update`.

## 4. Project structure

```
tend/
├── cmd/
│   └── tend/
│       └── main.go          # entrypoint: wires the concrete Store/MCP-Store/TUI runner into cli.Execute. THIN — wiring only.
├── internal/
│   ├── task/                 # DOMAIN — types + rules, zero I/O. Depends on nothing.
│   │   ├── task.go           #   Task, State, priority/date normalization, tags
│   │   ├── project.go        #   Project — the per-task workspace grouping
│   │   ├── session.go        #   Session, SessionStatus — a Claude Code session bound to a task
│   │   ├── event.go          #   Event (activity log), Summarize (standup aggregation)
│   │   ├── log.go            #   LogEntry (manual standup notes), StandupMarkdown rendering
│   │   ├── branch.go          #   BranchLink — a task's explicit link to a branch in a repo; Normalize*
│   │   └── brief.go          #   SessionBrief + SessionSystemPrompt — the task-context block an interactive session's system prompt carries
│   ├── workflow/              # DOMAIN — agent workflows: types + rules, zero I/O. A sibling of task, not a tenant (own vocabulary).
│   │   ├── workflow.go        #   Workflow, Step (StepKind agent/gate), Edge, Run (RunState + Terminal), StepRun; Normalize*; the Err* values
│   │   ├── agents.go          #   which agents a step can run on and what settings each has; SettingProblems, AgentProblems
│   │   ├── prompt.go          #   RenderPrompt / ValidatePrompt — prompt_md is a Go text/template over PromptData (Task, Cwd, Input, Feedback, Iteration, Outcomes, Subtasks)
│   │   ├── graph.go           #   Preview (text graph for the authoring view) + Validate (unreachable steps, unrouted outcomes, unbounded loops, agent steps with no permission mode, …)
│   │   ├── handoff.go         #   StepSystemPrompt / NudgePrompt / FallbackAllowed; the exact step-tool ids (mcp__tend__finish_step, …)
│   │   ├── status.go          #   RunState.SessionStatus — maps a live run into the agent-session status vocabulary the TUI renders
│   │   ├── cron.go            #   ParseCron / Next: the five-field cron expression, evaluated in local time
│   │   └── schedule.go        #   Schedule, ScheduleClaim, ScheduleRunContext (what a scheduled run knows of its schedule), ErrScheduleBusy
│   ├── api/                    # DAEMON API — the node daemon's local API as Go types (tend tasks #322, #326); zero I/O, imports nothing from tend
│   │   ├── api.go / methods.go    #   frames, ids, the Access mark; every method with its params/result and whether it is local only
│   │   ├── records.go / events.go / streams.go / errors.go   #   records and their enums, events, stream kinds, error kinds
│   │   ├── schema.go              #   OpenRPC(): the schema generated from those types; openrpc.json is its checked-in output
│   │   ├── compat.go              #   Breaking(released, current): what would break an older client
│   │   ├── openrpcgen/            #   the generator `make generate` runs
│   │   └── released/              #   one vX.Y.Z.json per release, added by the release workflow; never edited
│   ├── request/                # DOMAIN — a change asked of the daemon as it is saved (`Record`, `State`, `Tx`, `Retention`); zero I/O, stdlib only
│   ├── wire/                   # I/O EDGE — what daemon and client share: frames and JSON-RPC messages, socket/lock/log paths, peer-uid check (depends on api only)
│   ├── daemon/                 # I/O EDGE — the node daemon: lock + socket, hello and daemon.*, events, streams, saved requests (`daemon.go` server, `conn.go` one client's queues, `requests.go` actions and recovery)
│   ├── runhost/                  # the daemon's workflow side: `control.go` (the rules behind run.* and approval.*, all database writes), `host.go` (drives live runs with runner; crash recovery), `api.go` (actions, handlers, run.log)
<<<<<<< HEAD
│   ├── unit/                     # I/O EDGE — the only package that runs systemd-run/systemctl: a process in a scope of its own (stdlib only)
│   ├── holder/                    # I/O EDGE — the process that keeps one agent alive without the daemon (tend task #331, §8 "Holders")
│   │   ├── proto.go               #   the log's records, the socket protocol and its version, a holder directory's files
│   │   ├── hold.go                #   Run: `tend hold <dir>` — the agent's pipes, the one append-only log, the socket, the teardown
│   │   ├── client.go              #   Holder.Attach / Conn.Next / Conn.Send — the daemon's end; reads the file once the holder is gone
│   │   ├── manager.go             #   Manager: Start, Lookup, Find, Recover; Holder.Stop / Remove
│   │   └── proc.go                #   the process table (/proc, else ps); subreaper_linux.go
│   ├── transcript/                # I/O EDGE — saved conversations (tend task #333, §8 "Transcripts"): the files (`file.go`), the fold of a stream into items (`conversation.go`), a step run's usage (`stepusage.go`) and its lines for `workflow logs` (`render.go`); imports api and usage only
│   │   └── fromacp/                 #   holder records → api.TranscriptItem: pure, no clock, no I/O
│   ├── acp/                      # the Agent Client Protocol messages tend sends and reads (`acp.go`): pure types, no I/O, stdlib only
│   ├── acpagent/                 # I/O EDGE — what differs between agents (command, mode, sign-in) and installing the pinned adapters with npm (`agent.go`)
│   ├── sessionhost/              # the daemon's sessions over ACP (tend task #332, §8): `steps.go` (workflow steps as sessions, #335), `api.go` (session.*, permissions), `transcript.go` (saving), `stream.go` (session.transcript), `driver.go` (one per holder), `conversation.go` (a holder's log folded), `work.go` (recovery, events), `host.go`
│   ├── daemonclient/           # I/O EDGE — the one daemon client for TUI and CLI: autostart, restart of an older daemon, reconnect (`client.go`, `events.go`, `stream.go`, `transcript.go`, `sessions.go` (the session.* calls), `version.go`)
=======
│   ├── unit/                     # I/O EDGE — the only package that runs systemd-run: a process in a scope of its own, stopped with systemctl (stdlib only)
│   ├── daemonclient/           # I/O EDGE — the one daemon client for TUI and CLI: autostart, restart of an older daemon, reconnect (`client.go`, `events.go`, `stream.go`, `version.go`)
>>>>>>> origin/main
│   ├── settings/              # DOMAIN — the registry of user-facing preferences stored in the settings table: zero I/O, stdlib only (`settings.go`: Entry/Kind/Section, Entries/Lookup, Validate)
│   ├── store/                 # PERSISTENCE — the ONLY place SQL lives.
│   │   ├── migrations/        #   *.sql, embedded via embed.FS, applied by goose on startup
│   │   ├── queries/           #   *.sql — input to sqlc (tasks, projects, tags, sessions, events, logs, settings, workflows)
│   │   ├── gen/                #   sqlc OUTPUT — generated; never hand-edited
│   │   ├── store.go            #   Store: wraps generated Queries, returns domain types, owns transactions
│   │   ├── schedules.go          #   schedules CRUD, DueSchedules, ClaimSchedule (the CAS that turns a due schedule into a pending run), StartScheduleNow, ScheduleRunContext
│   │   ├── requests.go           #   api_requests: Request/SaveRequest/FinishRequest/UnfinishedRequests/PruneRequests, and WriteRequest (a write in the request's own transaction)
│   │   ├── branches.go          #   task_branches: LinkBranch/UnlinkBranch/TaskBranches/RelinkBranch
│   │   ├── projects.go / tags.go / dependencies.go / workflows.go   #   per-area Store methods (dependencies.go: AddDependency with the cycle check, Blockers/Blocking, BlockerCounts; workflows.go: definitions, runs, step runs, ClaimRun, FinishStepRun, …)
│   │   └── watch.go            #   Watcher: PRAGMA data_version poller behind the TUI's live reload
│   ├── agent/                  # I/O EDGE — the only package that shells out to `claude`/`tmux`
│   │   ├── agent.go             #   LaunchCmd/ResumeCmd — builds the exec.Cmd; never runs it
│   │   ├── headless.go           #   what is left of `claude -p` steps: ParseStream and the old step/runner log paths
│   │   ├── stream.go             #   RenderStream: an old step's stream-json → display lines (assistant text, tool calls); skips the noise
│   │   ├── tmux.go               #   dedicated-socket tmux wrapping: wrap/attach/has-session/kill/capture-pane; CommandFitsTmux (the 16KB client→server cap)
│   │   ├── hooks.go              #   Claude Code hook payload parsing + injected --settings generation
│   │   ├── quota.go              #   FetchQuota — `claude -p /usage` → the subscription limits the header's quota segment shows
│   │   ├── status.go             #   ClassifyPane — capture-pane text → "working", for the one status no hook reports
│   │   ├── mcp_config.go          #   per-session --mcp-config file pointing at `tend mcp --task-id <id>` (+ `--step-run-id` for a workflow step)
│   │   ├── system_prompt.go       #   WriteSystemPrompt — per-session --append-system-prompt-file for the task brief, which inline would blow tmux's 16KB command cap
│   │   ├── runner.go              #   RunnerSessionName (`tend-wf-<run-id>`), the tmux session of a runner from before the daemon
│   │   └── session_id.go           #   UUIDv4 generation for --session-id
│   ├── runner/                   # WORKFLOW RUNNER — drives one run step to step; run by the daemon (runhost)
│   │   ├── runner.go               #   Runner.Run: claim, pick next step by edge, exec agent steps / wait at gates, crash resume
│   │   ├── proc.go                 #   ProcExec — only finds, waits for and stops the `claude -p` steps a daemon from before #335 left running
│   │   ├── restart.go              #   RestartStep: disown an unfinished step run (session id → '') so the step is started over
│   │   ├── schedule.go             #   Tick: claim every due schedule and launch its runner (the one function the installed timer and the TUI both call); TickGuard, QuotaGuard
│   │   └── prompt_schedule.go      #   PromptSchedule data for a scheduled run's templates ({{.Schedule.*}}), built from Store.ScheduleRunContext
│   ├── launchd/                 # I/O EDGE — the only package that writes the launchd plist and runs launchctl (macOS; stdlib only)
│   │   └── launchd.go             #   Plist (StartInterval 60, RunAtLoad) / Install / Uninstall for the `tend schedule tick` agent
│   ├── systemd/                 # I/O EDGE — the only package that writes systemd user units (Linux; stdlib only); launchd's sibling
│   │   └── systemd.go             #   ServiceUnit (oneshot) / TimerUnit (OnCalendar=minutely) / Install / Uninstall for the `tend schedule tick` timer
│   ├── vcs/                     # I/O EDGE — the only package that runs `git`/`but`; read-only (stdlib only)
│   │   ├── vcs.go                 #   Client (Runner exec seam): IsGitButler, Branches, Base, BranchExists, CommittedDiff, UncommittedDiff; ErrNoGit/ErrNoBut/ErrBranchNotFound/ErrNotARepo
│   │   ├── diff.go                #   Diff/File/Hunk/Line — domain-free diff model
│   │   ├── parse.go               #   ParseUnified: `git diff` output → Diff
│   │   ├── butjson.go             #   ParseButDiff: `but diff <id> --json` → Diff
│   │   └── trailers.go            #   TaskCommits/TaskCommitDiffs: a task's commits found by their `Tend-Task: <id>` trailer, one diff per commit (the fallback when a linked branch is gone)
│   ├── jira/                    # I/O EDGE — the only package that talks to the Jira REST API / keychain
│   │   ├── jira.go               #   URL parsing, issue summary fetch (bounded timeout, degrades to the bare key)
│   │   └── keyring.go             #   credential storage via the OS keychain
│   ├── notify/                  # I/O EDGE — the only package that posts a desktop notification (terminal-notifier, else osascript; macOS only)
│   │   └── notify.go             #   Send(Message{Title, Body, URL, Activate}): -open URL or -activate bundle id; degrades to ErrUnsupported off macOS
│   ├── telemetry/               # OTLP/HTTP-JSON decoding + a localhost receiver for a workflow step's claude telemetry: stdlib only, imported by runner
│   ├── usage/                   # Claude's own token accounting, read-only: no SQL, no exec, stdlib only
│   │   ├── usage.go              #   Tokens/Entry + Sum/Since/GroupBy — the shapes every rollup is built from
│   │   ├── parse.go              #   ParseLine/Parse/ParseFile/Dedup; TranscriptRoot, ScanTranscripts, FingerprintTranscripts (the stat-only change check)
│   │   ├── window.go             #   Summarize: the 5h / 7d / all-time rollup
│   │   └── reset.go              #   ParseResetTime — `/usage`'s "resets Sep 15, 3:30pm (America/New_York)" clause as a time
│   ├── mcpserver/                # MCP tool surface — third consumer of Store, alongside tui and cli
│   │   ├── server.go               #   builds the MCP server bound to one task, runs the stdio transport
│   │   ├── tools.go                 #   tool schemas + handlers (get_current_task, create_subtask, set_task_state, ...). No log-entry tool: log entries are the user's; agents write to the task body
│   │   ├── steps.go                 #   get_workflow_step + finish_step, registered only when bound to a workflow step run
│   │   ├── workflows.go             #   workflow authoring tools (list/get/create/update workflow, add/update/reorder/delete steps, set prompt, add/delete edges), registered for every session; every mutation returns the whole graph + preview + problems
│   │   ├── runs.go                  #   run inspection tools (list_workflow_runs, get_workflow_run, get_step_run_usage), registered for every session, read-only
│   │   ├── schedules.go              #   schedule authoring tools (list/create/update/delete_schedule), registered for every session; no run-now tool
│   │   ├── notify.go                 #   the `notify` step tool and the Notifier seam `tend mcp` installs (SetNotifier)
│   │   └── store.go                  #   mcpserver's own narrow Store interface
│   ├── tui/                       # PRESENTATION — Bubble Tea
│   │   ├── app.go                   #   root Model (Init/Update/View), message wiring
│   │   ├── list.go                   #   grouped/tree list view, project column
│   │   ├── detail.go                  #   detail pane: glamour body, sub-tasks, SESSIONS, WORKFLOWS, LOG
│   │   ├── triage.go                   #   inbox processing view
│   │   ├── standup.go                   #   standup view: notes + activity summary, yank to clipboard
│   │   ├── workflows.go                  #   workflows authoring view: workflows + steps, prompt in $EDITOR
│   │   ├── sessions.go                   #   launch/resume/background tea.Cmds, session picker, recap + status polling
│   │   ├── chat.go / chatrender.go / chatdetail.go / chatfollow.go   #   the chat view of a session over ACP: state, keys and layout; rendering items; what a permission asks; following the transcript
│   │   ├── chatmessages.go / chatdiff.go / chatscroll.go / chatcommands.go / chatpreview.go   #   what the agent reports beside the items (commands, options, running tasks); edit diffs; scrolling and folding; slash completion, mode and model
│   │   ├── chatstart.go / chatclient.go   #   starting one (agent picker, install on first use, cwd); the daemon and adapter seams
│   │   ├── workflowrun.go                #   `w`: run a workflow on a task (picker, cwd prompt, runner launch)
│   │   ├── runview.go                    #   `v`: watch a run — WORKFLOWS rows, RUNS sidebar, step list + tail-followed log, pause/cancel/gate
│   │   ├── takeover.go                   #   `t`: pause the run, open the step's conversation, then the continue/hand-back/rerun/abandon picker
│   │   ├── schedules.go                  #   `X`: schedules view (pause/resume, run now, open last run) + the backup schedule ticker
│   │   ├── agents.go                     #   `A`: agents view — a project's sessions across its tasks; join, kill, task detail or tailed step log
│   │   ├── projects.go / projectpicker.go   #   projects column + the project picker overlay
│   │   ├── parentpicker.go / dependencypicker.go   #   `m`: move-to-parent picker; `b`: the multi-select "blocked by" picker
│   │   ├── picker.go / fuzzy.go              #   the shared fuzzy chooser overlay every picker is built from (picker[T]) and its fuzzyFilter
│   │   ├── palette.go / urlpicker.go / whichkey.go / modal.go / help.go   #   supporting overlays
│   │   ├── quota.go                      #   header's centered quota segment: the once-a-minute /usage poller and its rendering
│   │   ├── keys.go                       #   key bindings (source of truth — see the in-app `?` help too)
│   │   └── styles.go                      #   lipgloss styles, status glyphs
│   └── cli/                        # cobra commands
│       ├── root.go                   #   command tree, Store/MCPStoreFactory/TUIRunner interfaces, --db resolution
│       ├── add.go / ls.go / log.go / standup.go   #   fast, scriptable one-shots
│       ├── usage.go                    #   `tend usage` — quota, 5h/7d/all-time token totals, breakdowns; --json for diffing
│       ├── projects.go                 #   `tend projects` — list/add/rename/rm/archive/unarchive/cwd
│       ├── auth.go                    #   `tend auth jira {login,status,logout}`
│       ├── daemon.go                    #   hidden `tend daemon` and its status/stop/restart
│       ├── mcp.go                      #   `tend mcp [--task-id <id>] [--step-run-id <id>]`, spawned by a launched claude session (or, unbound, added by the user to any other session's MCP config)
│       ├── workflow.go                 #   `tend workflow` group: ls/start/status/approve/reject/decide/pause/resume/cancel
│       ├── schedule.go                 #   `tend schedule` group: ls/add/rm/pause/resume/run-now/tick
<<<<<<< HEAD
│       ├── schedule_install.go         #   `tend schedule install|uninstall`: the launchd agent that runs the tick
│       ├── workflow_logs.go            #   `tend workflow logs <run-id> [--step N] [-f] [--raw] [--runner]` — a step's conversation (or old stream-json log) or runner.log, tail-followed
=======
│       ├── schedule_install.go         #   `tend schedule install|uninstall`: the launchd agent (macOS) or systemd timer (Linux) that runs the tick
│       ├── workflow_logs.go            #   `tend workflow logs <run-id> [--step N] [-f] [--raw] [--runner]` — a step's stream-json log or runner.log, tail-followed
>>>>>>> origin/main
│       └── agent_hook.go                #   hidden `tend agent-hook <event>`, spawned by Claude Code's own hooks
│   └── version/                    # String(): ldflags-stamped release version, else runtime/debug build info
├── CHILD-ROW-PARITY.md            # scratch backlog note on list-row rendering; not required reading to orient
├── sqlc.yaml
├── go.mod
└── Makefile                       # build, test, lint, generate, install, snapshot, release-check
```

**Dependency direction points inward and must never be violated:**

```
cli ──┬──→ store ──→ task, workflow ──→ (nothing)
      ├──→ mcpserver ──→ task, workflow   (its own Store interface, satisfied by *store.Store)
      ├──→ runner ──→ agent, workflow, telemetry, task   (its own Store interface; the one package that *runs* claude/tmux commands)
      ├──→ agent   (process control: claude/tmux, hook parsing, session-id/mcp-config generation)
      ├──→ runhost ──→ runner, daemon, unit (wired in main; its own Store interfaces)
      ├──→ sessionhost ──→ acp, acpagent, holder, daemon, transcript, agent, runner (it is the runner's Exec), workflow, telemetry, usage (wired in main; its own Store interface)
      ├──→ transcript ──→ api, usage (store imports it to delete a deleted task's files; transcript/fromacp also imports holder)
      ├──→ acpagent (the agents run over ACP; depends on nothing; also behind `tend agent`)
      ├──→ holder ──→ unit, wire   (`tend hold`; the daemon's side is wired in main. Never opens the database)
      ├──→ daemonclient ──→ wire ──→ api   (starts and talks to the daemon; `tend daemon` itself is served by daemon, wired in main)
      ├──→ api     (the daemon API's types and schema; depends on nothing)
      ├──→ request (the saved-request record, shared by store and daemon; depends on nothing)
      ├──→ settings (preference registry + validation; depends on nothing, may import vcs later for the diff-tool presets)
      ├──→ vcs     (git/but diff adapter; depends on nothing)
      ├──→ launchd (the schedule-tick launchd agent: plist + launchctl)
      ├──→ systemd (the schedule-tick systemd user timer: units + systemctl)
      ├──→ notify  (desktop notifications; wired into mcpserver by `tend mcp`)
      └──→ jira    (REST + keychain)

tui ──┴──→ store, agent, jira, vcs, workflow, usage, runner (TickVia/QuotaGuard for the backup schedule ticker), daemonclient, acpagent, acp, transcript   (same rules — tui never touches SQL, exec, or HTTP directly outside these)
```

- `task` and `workflow` (the two domain packages) know nothing about SQLite, exec, or HTTP. `workflow` is a sibling of `task`, not part of it: a workflow has its own vocabulary (Step, Edge, Run, StepRun) and is bound to a task only per run.
- `daemon` and `daemonclient` share only `api` and `wire`. `daemon` imports neither `store` nor `cli`: `main` hands it a function that opens the database and returns a `daemon.Database` (a `ChangeWatcher` and the `Requests` store).
- `api` is the wire format of the daemon's API and depends on nothing else in the module; it declares the domain's enums again so the format stays put when the domain moves (`parity_test.go` catches a value it is missing). Its rules: `omitempty` means optional, a pointer field must say it, every method and event says whether it is local only, and a change may only add (`internal/api/api.go`). After editing its types run `make generate`; a test fails while `openrpc.json` is out of date, and another when it breaks a released copy.
- `store` is the only package that imports the generated SQL code or builds queries; it returns `task.*` and `workflow.*` values.
- `agent` is the only package that builds `claude`/`tmux` commands or parses Claude Code hook payloads; it never runs a command itself, so it stays testable without a real terminal.
- `telemetry` decodes the OTLP JSON claude exports and serves it on `127.0.0.1` (`Listen`, a `Sink` per export, the step run id and a random token in the URL path). It imports only the standard library — never `store`, `workflow` or `agent` — so `runner.StepEvent` does the mapping to `workflow.StepEvent`; the receiver is `sessionhost`'s, for as long as the daemon runs.
- `usage` reads claude's own on-disk artifacts — session transcripts and a step's log — and imports only the standard library, so `agent`, `tui` and `cli` may all import it. It never shells out: running `claude` is `agent`'s job.
- `runner` drives a run from step to step. How an agent step is executed is behind its `Exec` seam (in the daemon, `sessionhost.Host.Steps()`: a session over ACP), so its transition logic is tested against a fake. It declares its own `Store` interface and depends on `agent`, `workflow` and `task`, never on `store`, `tui` or `cli`.
- `vcs` is the only package that runs `git` or `but`; it is read-only, returns its own `Diff` model, and imports only the standard library. Like `agent` it takes an exec seam (`Runner`) so parsing and argv building are tested without real binaries.
- `jira` is the only package that calls the Jira REST API or touches the OS keychain.
- `mcpserver` depends on `task` and declares its own `Store` interface (same "accept interfaces, return structs" convention as `cli`) rather than importing `store` directly.
- `tui` and `cli` consume `store`/`agent`/`jira`/`mcpserver` through interfaces they declare, plus `task` types. They never touch SQL, exec, or HTTP directly.
- `internal/` is used because the Go compiler forbids imports from outside the module — correct for an application's guts.

## 5. Data model (SQLite)

```sql
CREATE TABLE states (
  name              TEXT PRIMARY KEY,
  sort_order        INTEGER NOT NULL,
  is_terminal       INTEGER NOT NULL DEFAULT 0,  -- done-like; excluded from the live view
  hidden_by_default INTEGER NOT NULL DEFAULT 0   -- e.g. someday/backlog; excluded from the live view
);
-- Seed rows: inbox(0), todo(1), review(2), doing(3), blocked(4), done(5,terminal), someday(6,hidden), canceled(7,terminal+hidden; migration 00019 — closed without being done)
-- (review arrived in migration 00014; the list view shows it above doing)

CREATE TABLE tasks (
  id           INTEGER PRIMARY KEY,
  title        TEXT NOT NULL,
  body_md      TEXT NOT NULL DEFAULT '',         -- long-form description + links + notes; rendered with glamour
  state        TEXT NOT NULL DEFAULT 'inbox' REFERENCES states(name),
  parent_id    INTEGER REFERENCES tasks(id) ON DELETE CASCADE,  -- sub-tasks via self-reference. Writable: Store.SetParent
                                                 -- re-parents a task (nil = top level), refusing cycles in Go and
                                                 -- re-projecting the sub-tree when the new parent is in another project.
  project_id   INTEGER NOT NULL DEFAULT 1,       -- added by migration 00007; points at projects(id), row 1 = 'Unsorted'.
                                                 -- Deliberately NO `REFERENCES` clause (SQLite rejects a non-NULL-default
                                                 -- FK column add); integrity for project deletes lives in Store.DeleteProject.
  priority     INTEGER,                          -- nullable; 1 (highest, "A") .. 4 ("D")
  due          TEXT,                              -- ISO 8601 date, nullable
  snooze_until TEXT,                               -- ISO date; while set and in the future, hidden from the live view
  created_at, updated_at, completed_at TEXT
);
-- completed_at is the "closed at" stamp: set when state becomes done OR canceled, cleared on reopen.

CREATE TABLE projects (          -- a workspace; every task belongs to exactly one (migration 00007). The TUI's
  id, name TEXT NOT NULL          -- third column scopes the list to the selected project.
    UNIQUE COLLATE NOCASE,
  sort_order INTEGER NOT NULL DEFAULT 0,  -- 'Unsorted' is seeded as id 1, sort_order -1 (pinned first); it is the
  archived_at TEXT,                        -- default capture target and the fallback every delete path reassigns to,
  cwd TEXT NOT NULL DEFAULT '',            -- so Store.DeleteProject refuses to delete it. archived_at hides a project.
  created_at, updated_at                    -- cwd (migration 00010) is the default working directory a new Claude
);                                          -- session on one of its tasks is offered; '' = unset.

CREATE TABLE tags (              -- free-form labels; multi-valued per task. The old flat `tasks.project` string
  id, name TEXT NOT NULL          -- was migrated into here as one tag per task by 00007.
    UNIQUE COLLATE NOCASE
);
CREATE TABLE task_tags (         -- many-to-many join, both sides ON DELETE CASCADE.
  task_id, tag_id, PRIMARY KEY (task_id, tag_id)
);

CREATE TABLE task_dependencies ( -- "task_id cannot be worked on until depends_on_id is done" (migration 00016).
  task_id, depends_on_id          -- A many-to-many like task_tags, both sides ON DELETE CASCADE, so a deleted
    REFERENCES tasks ON DELETE CASCADE,   -- task stops blocking anything. CHECK (task_id <> depends_on_id); longer
  created_at,                     -- cycles are refused in Go by Store.AddDependency/SetDependencies. Deliberately
  PRIMARY KEY (task_id, depends_on_id)    -- NOT tied to the `blocked` state: the state is what the user says, the rows
);                                -- are what the graph says, and the TUI derives "waiting on N" from them.

CREATE TABLE task_branches (     -- explicit task <-> branch links (migration 00020), the only source the diff views
  id, task_id                      -- trust: no branch-name detection. Cascades with the task, like agent_sessions.
    REFERENCES tasks ON DELETE CASCADE,
  repo_path TEXT NOT NULL,         -- absolute path of the repo (or worktree) the branch lives in; filepath.Clean'd
  branch TEXT NOT NULL,            -- trimmed branch name
  created_at,
  UNIQUE (task_id, repo_path, branch)
);                                 -- TODO(owner): merge-base + head SHAs, so a merged branch's diff stays viewable.

CREATE TABLE approvals (         -- a gate's question and its answer (migration 00025). Triggers on
  id INTEGER PRIMARY KEY,         -- workflow_step_runs keep it: a gate step run opens one, and finishing the step
  kind, run_id, step_run_id UNIQUE, task_id, title, detail,   -- run (by whoever) answers it, so the step run stays
  option_id, message, device_id,  -- the decision and the first answer wins. Open = no answered_at, with the run
  created_at, answered_at         -- waiting_review at that step.
);

CREATE TABLE api_requests (      -- every change asked of the daemon, saved before it acts (migration 00024, §8 "The daemon").
  device_id TEXT NOT NULL DEFAULT '',  -- paired device that sent it (tend task #341); '' = this machine
  request_id TEXT NOT NULL,            -- chosen by the client; PRIMARY KEY (device_id, request_id)
  method, params TEXT NOT NULL,        -- params as canonical JSON
  state TEXT NOT NULL DEFAULT 'pending'
    CHECK (state IN ('pending','done','refused','outcome_unknown')),
  result TEXT NOT NULL DEFAULT '',     -- JSON: the result, or the error
  created_at, finished_at TEXT         -- a finished row is deleted 30 days after finished_at
);

CREATE TABLE settings (          -- key/value bag for state that must outlive a TUI process: internal state
  key TEXT PRIMARY KEY,           -- (active_project_id, so a bare-shell `tend add` can read the last TUI selection)
                                  -- and user preferences. The preferences are listed by internal/settings (diff_tool,
                                  -- notify_activate_bundle_id: the terminal a click brings forward; unset = Ghostty);
                                  -- internal keys are not in that registry. Store.Setting/SetSetting/ClearSetting are
                                  -- generic and never validate; internal/settings.Validate does.
  value TEXT NOT NULL
);

CREATE TABLE task_events (       -- append-only activity log behind `tend standup`; not a foreign key to tasks —
  id, task_id, task_title,        -- the log must outlive the tasks it describes. Populated by AFTER INSERT/UPDATE/DELETE
  kind TEXT CHECK (kind IN         -- triggers on `tasks`, not Go-layer writes, so OLD/NEW state is free and
    ('created','state','deleted',  -- cascade-deleted sub-tasks still get an event. The exceptions are 'project'
     'project','parent')),         -- (00008) and 'parent' (00015): the store writes those, one row per user action,
  old_value, new_value, created_at -- because a move also re-projects the sub-tree and a trigger would log every row.
);

CREATE TABLE log_entries (        -- manual standup notes (TUI `U`/`N`, or `tend log`); task_id is optional
  id, task_id, body, created_at    -- context, not a foreign key, for the same reason as task_events.
);

CREATE TABLE agent_sessions (
  id, task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,  -- unlike the two logs above, a session
  external_id TEXT NOT NULL,        -- the claude --session-id UUID       has no reason to outlive its task.
  cwd, label TEXT NOT NULL,          -- working dir; label is the task title snapshotted at launch, then
                                       -- overwritten by an auto-generated per-session label (see §8).
  tmux_session TEXT NOT NULL DEFAULT '',   -- name of the wrapping tmux session; empty = not attachable
  host         TEXT NOT NULL DEFAULT '',   -- the program hosting the terminal when not tend (`devhub`; migration 00021)
  needs_recap INTEGER NOT NULL DEFAULT 0,   -- set when backgrounded rather than exited; drained once really over
  status TEXT NOT NULL DEFAULT 'unknown',    -- unknown/starting/working/idle/blocked/ended — a cache of an
  status_updated_at TEXT,                     -- out-of-band observation (hooks + polling), not a workflow;
  started_at, last_active_at TEXT NOT NULL,    -- nullable status_updated_at distinguishes "never observed"
                                                -- from "observed at row creation".
  workflow_step_run_id INTEGER REFERENCES workflow_step_runs(id) ON DELETE SET NULL
                                    -- migration 00009: set when the session ran a workflow step, so the SESSIONS
                                    -- section and agents view can say which step (task.Session.StepRunID; Headless()
                                    -- = step run set, tmux_session '' and agent '': a `claude -p` step). NULL for an ordinary session. SET NULL,
                                    -- not CASCADE: the session and its transcript outlive the run record.
  -- migration 00026, for sessions the daemon runs over ACP (§8); agent = '' is a tmux or hosted session:
  agent, model, mode TEXT,          -- 'claude' | 'codex', and what the agent confirmed
  started_by TEXT,                  -- paired device; '' = this machine
  holder TEXT, log_offset INTEGER,  -- the holder keeping its agent ('' = none running) and how far its log is applied
  error TEXT,                       -- why it last failed
  prompted, unrecapped, ending INTEGER,  -- has had a prompt (only then resumable); turns not yet recapped; stop asked
  start_request TEXT UNIQUE         -- the session.start that made it
);

CREATE TABLE session_prompts (      -- a prompt accepted for an ACP session; at most one unfinished per session
  id, session_id REFERENCES agent_sessions ON DELETE CASCADE, device_id, request_id, body,
  state TEXT,                       -- queued/taken/done/failed
  result TEXT,                      -- how a finished turn ended, as JSON (00028): stop reason, text, denials
  cancel INTEGER, created_at, UNIQUE (device_id, request_id)
);

CREATE TABLE session_permissions (  -- an agent's permission request; approval id "p<id>", first answer wins
  id, session_id REFERENCES agent_sessions ON DELETE CASCADE, holder, rpc_id, title, detail,
  options TEXT, option_id, device_id, created_at, answered_at, UNIQUE (holder, rpc_id)
);

CREATE TABLE session_transcripts (  -- migration 00027: how far each holder's log is saved in its session's
  holder TEXT PRIMARY KEY,          -- transcript (§8 "Transcripts"). Triggers on agent_sessions.holder add the
  session_id REFERENCES agent_sessions ON DELETE CASCADE,   -- row, which outlives that column being cleared.
  position INTEGER, done INTEGER,   -- log offset whose items are saved; done = saved to the log's end
  generation INTEGER                -- counts reuses of a finished holder name; the trigger then resets position and done
);
-- agent_sessions.transcript_size: the bytes of the session's file that are committed.

-- Agent workflows (migration 00009 + 00011/00012/00013): three DEFINITION tables and two RECORD tables.
-- Definitions are rows behind sqlc, not files, and are read live at each step start (no snapshot) — so what
-- actually ran is copied onto workflow_step_runs at the time it ran. Deleting a workflow or step still
-- referenced by a non-terminal run is refused by the Store (workflow.ErrInUse), as DeleteProject stands in
-- for a foreign key.

CREATE TABLE workflows (            -- a named, reusable procedure; not bound to a project or task (binding is per run)
  id, name TEXT NOT NULL UNIQUE COLLATE NOCASE,
  description TEXT NOT NULL DEFAULT '',
  created_at, updated_at
);
CREATE TABLE workflow_steps (       -- a node: kind 'agent' (a session over ACP given prompt_md) or 'gate' (a pause for a
  id, workflow_id REFERENCES workflows ON DELETE CASCADE,        -- human decision; prompt_md is the reviewer's text)
  name TEXT NOT NULL,
  kind TEXT NOT NULL DEFAULT 'agent' CHECK (kind IN ('agent','gate')),
  prompt_md TEXT NOT NULL DEFAULT '',        -- a Go text/template (workflow.RenderPrompt); validated at authoring time
  agent TEXT NOT NULL DEFAULT 'claude',      -- which agent runs it: 'claude' or 'codex' (00028)
  model, permission_mode, advisor_model              -- '' = inherit the agent's own; the agent's names (workflow/agents.go)
    TEXT NOT NULL DEFAULT '',                        -- (advisor_model is claude's --advisor, 00017)
  sort_order INTEGER NOT NULL DEFAULT 0,     -- AUTHORING order only; execution order is defined by the edges
  created_at, updated_at
);
CREATE TABLE workflow_edges (       -- keyed by outcome: the edges leaving a step ARE its allowed outcomes, and an outcome
  id, from_step_id, to_step_id       -- with no edge ends the run. One primitive covers handoff (done -> next), review
    REFERENCES workflow_steps ON DELETE CASCADE,   -- verdicts (approve/reject) and loop-back with feedback (reject -> an
  outcome TEXT NOT NULL COLLATE NOCASE,            -- earlier step). Outcomes are normalised (trimmed, lower-cased) by the
  max_iterations INTEGER,                          -- Store. max_iterations bounds how often a run follows THIS edge
                                                   -- (visits to the target over other edges don't count); NULL = unbounded.
  UNIQUE (from_step_id, outcome)
);
CREATE TABLE workflow_runs (        -- one execution of a workflow against a task; cascades with the task (like a session)
  id, workflow_id, task_id            -- AND with its workflow (a finished run's history is history of that definition).
    REFERENCES ... ON DELETE CASCADE,
  cwd TEXT NOT NULL,
  state TEXT NOT NULL DEFAULT 'pending'          -- pending/running/waiting_review/paused | done/failed/cancelled (terminal).
    CHECK (state IN (...)),                      -- Unlike agent_sessions.status this IS a workflow the runner moves rows
  current_step_run_id INTEGER                    -- through, so the schema pins the set. Terminal is final, except failed -> paused (RetryRun).
    REFERENCES workflow_step_runs(id) ON DELETE SET NULL,   -- where the runner is (or paused at); crash resume re-enters here
  tmux_session TEXT NOT NULL DEFAULT '',         -- the RUNNER's tmux session (`tend-wf-<run-id>`), '' before one starts
  error TEXT NOT NULL DEFAULT '',                -- why it failed (00011): the runner's pane dies with it, so the message lives here
  schedule_id INTEGER                            -- migration 00018: the schedule that started this run; NULL for one started by hand
    REFERENCES schedules(id) ON DELETE SET NULL,
  started_at, ended_at                           -- ended_at is set exactly when state becomes terminal
);

-- Schedules (migration 00018): a timer on a workflow run.
CREATE TABLE schedules (            -- binds a workflow to a task (its home) with a cron expression
  id, name TEXT NOT NULL UNIQUE COLLATE NOCASE,
  workflow_id REFERENCES workflows ON DELETE CASCADE,   -- deleting the workflow or the task deletes its schedules;
  task_id REFERENCES tasks ON DELETE CASCADE,           -- the runs it already started stay, with schedule_id set NULL
  cwd TEXT NOT NULL,                              -- the working directory every run it starts gets
  cron_expr TEXT NOT NULL,                        -- five fields, local time (workflow.ParseCron)
  enabled INTEGER NOT NULL DEFAULT 1,             -- paused = 0
  overlap_policy TEXT NOT NULL DEFAULT 'skip'     -- CHECK-pinned to 'skip' today
    CHECK (overlap_policy IN ('skip')),
  last_run_id INTEGER REFERENCES workflow_runs ON DELETE SET NULL,   -- the previous run, which a template can read back
  next_run_at TEXT NOT NULL,                      -- UTC, datetime('now') layout so `next_run_at <= ?` compares as text; indexed with enabled
  created_at, updated_at
);
CREATE TABLE workflow_step_run_events (  -- OpenTelemetry events claude exported during a step run (migration 00023, tend task #31):
  id, step_run_id REFERENCES workflow_step_runs ON DELETE CASCADE,   -- api_request / api_error / tool_result / session.count. Written only
  name, session_id, model, query_source, agent_name, skill_name,      -- by the runner's receiver. ENRICHMENT: forward-only and lossy (a step
  mcp_server_name, input/output/cache_read/cache_creation_tokens,     -- can exit before its exporter flushes); the usage columns on
  cost_usd, duration_ms, status_code,                                 -- workflow_step_runs stay authoritative. `attributes` is every attribute
  attributes TEXT NOT NULL DEFAULT '{}',                              -- as a JSON object, for what is not promoted.
  occurred_at, received_at
);
CREATE TABLE workflow_step_runs (   -- one execution of one step within a run: one claude session for an agent step, a
  id, run_id REFERENCES workflow_runs ON DELETE CASCADE,        -- pause for a gate. The DB stores paths, not logs.
  step_id REFERENCES workflow_steps ON DELETE CASCADE,
  iteration INTEGER NOT NULL DEFAULT 1,          -- how many times this step has run within the run (max_iterations, {{.Iteration}})
  session_external_id TEXT NOT NULL DEFAULT '',  -- the claude --session-id; '' for a gate, or for an unfinished step nobody
                                                 -- owns (runner.RestartStep cleared it: the next runner starts it over)
  prompt_rendered, agent, model, permission_mode,    -- what ACTUALLY ran (the definition is read live; agent 00028)
    advisor_model TEXT NOT NULL DEFAULT '',
  system_prompt TEXT NOT NULL DEFAULT '',        -- the runner's hand-off block, appended to the agent's (00013); '' for a gate
  input TEXT NOT NULL DEFAULT '',                -- the previous step's deliverable
  feedback TEXT NOT NULL DEFAULT '',             -- what a loop-back edge carried here (00012); '' when reached going forward
  outcome, deliverable TEXT NOT NULL DEFAULT '', -- what this step handed off; outcome is '' until finished, never after
  log_path TEXT NOT NULL DEFAULT '',             -- the step session's transcript; a `claude -p` step's is its stream-json file
  started_at, ended_at                           -- ended_at is the authoritative "finished" marker (workflow.StepRun.Finished)
);
```

Semantics:
- **Sub-tasks** are `parent_id` self-references; the UI computes child completion for a progress indicator and gives sub-tasks the same detail-pane functionality as top-level tasks (body, log, sessions).
- **Projects** are a hard grouping: every task has exactly one `project_id`, defaulting to `Unsorted` (id 1). Deleting a project reassigns its tasks to `Unsorted` inside a transaction (`Store.DeleteProject`); `Unsorted` itself cannot be deleted.
- **Tags** are the soft, multi-valued labelling mechanism (`task_tags`), and are what the pre-00007 flat `project` string became.
- **Dependencies** (`task_dependencies`) say a task waits on other tasks: each blocker must be closed (done or canceled) before the task can be worked on. A task can wait on several tasks, in any project, and several can wait on one. The store refuses self-dependency and cycles (`task.ErrSelfDependency`, `task.ErrDependencyCycle`); `Store.SetDependencies` is the wholesale replace (the `SetTags` shape) and `Store.BlockerCounts` the batch `{Open, Total}` map the list view renders from (the `ChildCounts` shape). Nothing changes a task's *state* automatically: `blocked` stays the user's call, and a task whose blockers are all done simply reads as free to start. Over MCP (`internal/mcpserver/tools.go`), `create_task` and `create_subtask` take an optional `depends_on` id list, `set_task_dependencies` replaces the list wholesale, `add_task_dependency` / `remove_task_dependency` edit one edge, and every task the tools return carries `depends_on`, `blocks` and a derived `is_blocked`.
- **Branch links** (`task_branches`) say which branches a task's work is on, in which repo. Links are explicit: `Store.LinkBranch` (idempotent; returns the existing link), `UnlinkBranch`, `TaskBranches` (oldest first) and `RelinkBranch` (the "branch is missing, re-link" flow, refusing a name the task already links with `task.ErrBranchLinkTaken`). `task.BranchLink` normalizes on the way in (`NormalizeBranch` trims, `NormalizeRepoPath` trims and cleans; blanks are `task.ErrEmptyBranch`/`ErrEmptyRepoPath`). Linking writes no `task_events` row (a new `kind` would mean a table rebuild).
- **Long-form body** is the re-entry-cost killer: a task carries its own context so resuming it is free.
- **`snooze_until`** defers a task out of the live view until its wake date.
- **Live view** = tasks whose state has `is_terminal = 0` AND `hidden_by_default = 0` AND (`snooze_until` is null OR in the past).
- **Agent sessions** are per-task, not per-project: a task can have many sessions (e.g. one per repo it touches), each independently launchable/resumable/backgroundable. See §8 for the full lifecycle.
- **Workflows** are global definitions; a **run** binds one to a task, and a **step run** is one execution of one step inside a run (one claude session for an agent step). Execution order comes from `workflow_edges`, never `sort_order`: the runner picks every step after the first by looking up the previous step run's outcome among the edges leaving its step. The Store owns the transitions (`ClaimRun` is a compare-and-swap from `pending` or `paused`, `SetRunState` refuses a terminal run with `workflow.ErrRunEnded`, `RetryRun` is the one way out of a terminal state — `failed` back to `paused`, refusing anything else with `workflow.ErrRunNotFailed` — and `FinishStepRun` is one-shot and refuses an outcome the step's edges don't route). `workflow_runs.error` describes the state a run is in, not its history: `FailRun` writes it, `RetryRun` keeps it as the reason the run is paused, and `ClaimRun`/`SetRunState` clear it. See §8, "Workflows".
- **Schedules** (`schedules`) fire a workflow on a task by cron. A schedule only ever creates an ordinary `pending` run (with `workflow_runs.schedule_id` set) and the runner takes it from there, so a scheduled run is watched, paused, taken over and gated exactly like a hand-started one. `Store.ClaimSchedule` is the transition: it advances `next_run_at` by a compare-and-swap as the transaction's first write, so a racing tick matches no row and claims nothing, then inserts the run in the same transaction. `next_run_at` is computed from *now*, so intervals missed while the machine slept merge into one run, and `resume` starts from now with no catch-up. The overlap policy is `skip`: while the schedule's last run is still live the tick starts nothing (`ScheduleClaim.Skipped`) but `next_run_at` still advances. A disabled schedule is never due; `Store.StartScheduleNow` (run-now) ignores both enabled and due but refuses a live last run (`workflow.ErrScheduleBusy`). See §8, "Schedules".

### Connection / DSN

SQLite is single-writer. `tend add`, the TUI, `tend mcp`, and `tend agent-hook` may all open the file concurrently, so it's opened in WAL mode with a busy timeout:

```
file:<path>?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)
```

DB path: `${XDG_DATA_HOME:-$HOME/.local/share}/tend/tend.db` by default, overridable via `--db` or `TEND_DB`. The directory is created if missing.

### sqlc config (`sqlc.yaml`)

Schema in `internal/store/migrations`, queries in `internal/store/queries`, generated Go in `internal/store/gen` (package `gen`, with `emit_interface: true`). Regenerate with `sqlc generate` or `make generate` — never hand-edit the output.

## 6. Command surface

| Command | Behavior |
| --- | --- |
| `tend` | Launch the TUI (the no-arg path) |
| `tend add "<text>"` / `tend a` | Instant capture to `inbox` in the default (`Unsorted`) project. No TUI. Reads stdin too (`echo "..." \| tend a`). `-p/--project <name>` targets one project for that invocation. `--parent <id>` captures sub-tasks of that task instead (`Store.AddChild`, in its project; not with `--project`). `--json` prints the new tasks as `{tasks}` (as `tend ls --json` does) instead of the confirmation. A pasted Jira issue URL is expanded to a real title via one bounded, best-effort REST call. |
| `tend ls` | Plain-text dump of the live view across every project to stdout (scriptable, no TUI). `-p/--project <name>` narrows it ; `--closed` adds done, canceled and someday tasks (the TUI's completed section; snoozed stay hidden); `--json` prints `{tasks, projects}` instead (tasks without bodies, each with `children_done`/`children_total` over all its sub-tasks as the TUI's N/M counts them and `sessions`, the ids of its sessions that have not ended, newest first; every project, with `live_count` as the TUI's projects column shows it) |
| `tend show <id>` | One task as JSON: body and its `body_version`, project, `default_cwd` (`task.DefaultCwd`), parent, sub-tasks, dependencies both ways, sessions, linked branches, log (`internal/cli/task.go`, over `cli.TaskStore`) |
| `tend body <id> --expect <version>` | Replace a task's body with stdin, only if it is still the body whose `body_version` (`task.BodyVersion`, a hash; `show` prints it) is `<version>` (`Store.SetBodyIfUnchanged`, conditional on the old body in SQL). Refused, writing nothing, when the body changed since, e.g. an agent's `append_task_body`. Prints the task as `show` does |
| `tend state <id> <state>` / `tend append <id> [text]` | The two edits a front end makes most: move a task to a state (`Store.SetState`, so the move is in its activity) or append markdown to its body (`Store.AppendBody`; stdin when no text). Both print the task as `show` does |
| `tend session prepare <id> --host <name> --dir <dir> [--cwd <dir>] [--resume <session>]` / `tend session discard <session>` | A Claude session another program hosts (devhub runs it in its own terminals): `prepare` writes a `starting` row with `host` set (`Store.CreateHostedSession`) and the session's MCP config, hook settings and brief into `<dir>/<session>` (`agent.WriteSessionFiles`, not temp files: tend never sees the session end), and prints `{session, cwd, mcp_config, settings, system_prompt_file}`. Without `--cwd` it starts where the TUI would (`task.DefaultCwd`: the task's latest session's directory, else its project's), and fails asking for `--cwd` when neither says. `--resume` rewrites the files for that hosted session. `discard` takes the row back when the host could not start it (only a hosted row still `starting`) |
| `tend projects` | List projects with live task counts |
| `tend projects add\|rename\|rm\|archive\|unarchive` | Manage projects. `add --json` prints the new project as `{project}`. `rm` never deletes work — its tasks move to the default (`Unsorted`) project |
| `tend log "<note>"` | Capture a standup note instantly, no TUI |
| `tend standup` | Print a standup summary of recent activity as markdown |
| `tend usage [--json] [--no-quota]` | Print Claude usage: the subscription quota (`claude -p /usage`; skipped with `--no-quota`, silently absent for an API-key login or a missing `claude`), 5h / 7d / all-time token totals with cache-hit ratio over every transcript under `~/.claude/projects` (`CLAUDE_CONFIG_DIR` honoured), and breakdowns by project cwd, model and main vs sub-agent. `--json` emits every token field (input, output, cache creation/read, ephemeral 5m/1h) so readings can be diffed between runs. Reads no SQLite. |
| `tend auth jira login/status/logout` | Manage Jira credentials in the system keychain |
| `tend workflow` / `tend workflow ls` | The workflow command group (`internal/cli/workflow.go`): the scriptable surface over the same store as the TUI, mirroring `tend projects`. Bare or `ls` lists workflows with their step counts. Authoring stays in the TUI (§7, `W`); names resolve, never create. |
| `tend workflow start <workflow> --task <id> [--cwd <dir>]` | The CLI counterpart of the TUI's `w` chord: same pre-flight (steps exist, prompts render, each step's agent can be run), same cwd default (task's last session, then project default, then the shell's), then `run.start`. No daemon, no run. |
| `tend workflow status [<run-id>]` | Live runs: id, workflow, task, state, current step, elapsed, and `runner gone` for a run left by a tmux runner that is no longer there. Starts a daemon again when live runs have none. With a run id: the run in full — steps in `status` order with outcome or live state, a failed run's error, a permission a step is waiting for, and the input a waiting gate is reviewing plus the commands to decide it. |
| `tend workflow approve <run-id> [--feedback ...]` / `reject <run-id> --feedback ...` / `decide <run-id> <outcome> [--feedback ...]` | Decide the gate a run is waiting at (`approval.answer`, as the TUI's `a`/`A`/`x`); the first answer wins and a later one is told it. `--feedback` is the gate's deliverable — a message for the next step — and `runner.nextStep` hands it on as that step's `{{.Feedback}}` either way: on a loop-back edge (reject) the target keeps its input and reworks against the text; on a forward edge (approve with a message, tend task #322) the text rides *alongside* the reviewed deliverable, which stays the next step's `{{.Input}}`. So `reject` requires non-blank feedback, and `approve` leaves it out by default so the gate passes its input through alone, as the TUI's `a` does. `decide <run-id> <outcome>` is the same call for a gate whose edges route other outcomes (a "Needs human" gate routing `continue`/`stop`, the TUI's `o` picker): the outcome is normalized as edges are stored (trimmed, lower-cased), and `status <run-id>` hints `decide` per routed outcome for such a gate. Refused, naming why, for a run not waiting for review, a current step that is not a gate, a gate already decided, or an outcome the gate's edges do not route. |
| `tend workflow pause <run-id>` / `cancel <run-id>` | `run.pause` / `run.cancel`: the step is stopped (a paused step's session stays resumable). Pausing a `pending` run, or anything on an ended run, is refused. |
| `tend workflow logs <run-id> [--step N] [-f] [--raw] [--runner]` | A step's conversation rendered as lines (`transcript.Renderer`; a `claude -p` step's stream-json log, `agent.RenderStreamLine`; `--raw` for the file's JSON lines). `--step N` is the step's number in `status <run-id>`, default the current step; a gate has no log. `-f` follows `run.log` until the step finishes or the run ends. `--runner` tails `runner.log` instead. |
| `tend workflow resume <run-id>` | `run.resume`: a paused run, or one a tmux runner left behind, goes back to the daemon. Refuses a run that has ended or that something is still driving (`runner.ErrRunnerAlive`). |
| `tend workflow retry <run-id> [--fresh]` | Re-enter a failed run at the step that failed (`run.retry`): the failure stays on the row for the runner to read. Without `--fresh` the failed step's session is continued with `workflow.RetryPrompt` quoting the failure; with it the step starts over on a new session (`runner.RestartStep`). Same step run and iteration either way, and the step runs with the model, permission mode and advisor model its step has now, so fixing the step first is enough. `status <run-id>` prints both forms under a failed run. Refuses a run that has not failed (`workflow.ErrRunNotFailed`; a paused run is `resume`d) or that something is still driving. |
| `tend schedule` / `tend schedule ls` | The schedule command group (`internal/cli/schedule.go`; aliases `schedules`, `sched`). Bare or `ls` lists schedules with their next and last run. |
| `tend schedule add <name> --workflow <name\|id> --task <id> --cron "<expr>" [--cwd <dir>]` | Create a schedule. `--cron` is five fields in local time; the cwd defaults as for `tend workflow start`. Names are unique, case-insensitively. |
| `tend schedule rm <schedule>` / `pause` / `resume` | `rm` deletes the schedule (its past runs stay); `pause` sets `enabled` to 0; `resume` re-enables from now, with no catch-up runs. |
| `tend schedule run-now <schedule>` | Start one run of the schedule's workflow now, whether the schedule is paused or due. Refused while its last run is live. |
<<<<<<< HEAD
| `tend schedule tick` | Fire every due schedule once (`runner.TickVia`): `run.start` with the schedule, report started/skipped/failed. Run every minute by the launchd agent; guarded by `runner.QuotaGuard` (§8, "Schedules"). |
| `tend schedule install [--print]` / `uninstall` | Write and load (or unload and remove) the launchd agent `com.github.jwstover.tend.schedule-tick` that runs `tend --db <path> schedule tick` every 60s and at load, logging to `schedule.log` beside the database. `--print` prints the plist and installs nothing. macOS only. |
=======
| `tend schedule tick` | Fire every due schedule once (`runner.TickVia`): `run.start` with the schedule, report started/skipped/failed. Run every minute by the launchd agent or systemd timer; guarded by `runner.QuotaGuard` (§8, "Schedules"). |
| `tend schedule install [--print]` / `uninstall` | Set up (or remove) what runs `tend --db <path> schedule tick` every minute, logging to `schedule.log` beside the database: on macOS the launchd agent `com.github.jwstover.tend.schedule-tick` (every 60s and at load), on Linux the systemd user timer `tend-schedule-tick.timer` and its oneshot service. `--print` prints the plist or units and installs nothing. Refused on any other OS. |
| `tend workflow run <run-id>` | Hidden. The runner the releases before the daemon hosted in tmux, one per run. Nothing starts it now; `--takeover` re-enters a run a dead runner left. |
>>>>>>> origin/main
| `tend mcp [--task-id <id>] [--step-run-id <id>]` | Runs tend's MCP server over stdio, bound to one task when `--task-id` is given (spawned by a launched `claude` session). With no `--task-id` it is unbound, for a Claude session tend did not launch (`claude mcp add --scope user tend -- tend mcp`, or devhub's `~/.config/devhub/agent/mcp.json`): the workflow, schedule, project, run and by-id task tools work, and a tool that defaults to the bound task (`get_current_task`, an omitted `task_id`) refuses with a not-bound error (`internal/mcpserver/unbound.go`); `create_task` lands in Unsorted. A step prompt edited over MCP reaches a live run's next step run. Task tools: `get_current_task`, `get_task`, `list_subtasks`, `create_task`, `create_subtask`, `set_task_title`, `update_task_body`, `append_task_body`, `set_task_state`, `set_task_project`, `move_task`, `set_task_tags`, `set_task_priority`, `set_task_due`, `get_current_project`, `list_projects`. `--step-run-id` (set by the workflow runner) adds the step tools `get_workflow_step`, `finish_step` and `notify` for that step run. Workflow authoring tools, available to every session regardless of flags: `list_workflows`, `get_workflow`, `create_workflow`, `update_workflow`, `add_workflow_step`, `update_workflow_step`, `set_step_prompt`, `reorder_workflow_steps`, `delete_workflow_step`, `add_workflow_edge`, `delete_workflow_edge` (no `delete_workflow` — that stays in the TUI). Schedule authoring tools, also for every session: `list_schedules`, `create_schedule`, `update_schedule` (name, cron, cwd, `enabled`), `delete_schedule` (no run-now tool — firing a run is the user's call, from the CLI or TUI). Run inspection tools, also available to every session (tend task #327): `list_workflow_runs`, `get_workflow_run`, `get_step_run_usage`. Branch-link tools, also for every session (tend task #793): `link_branch(branch, repo_path?, task_id?)` (`repo_path` defaults to the server's cwd, which is claude's), `unlink_branch`, `list_task_branches`; each returns the task's full link list. |
| `tend agent` / `tend agent ls` / `tend agent install <claude\|codex> [-y]` | The agents the daemon runs over ACP: whether each can be run (and what to do if not), and installing its pinned adapter with npm into `${XDG_DATA_HOME}/tend/adapters` after asking (§8, "Sessions over ACP"). |
| `tend agent-hook <event>` | Hidden. Records a Claude Code hook event (session status) against its session — spawned by Claude Code itself via injected `--settings`. |
| `tend hold <dir>` | Hidden. A holder (§8, "Holders"): runs the one agent `<dir>/spec.json` describes. Started by the daemon; opens no database. |
| `tend daemon` | Hidden. Serves this database's daemon in the foreground until `daemon.stop` or SIGINT/SIGTERM (`internal/daemon`). Clients start it themselves (§8, "The daemon"). `tend daemon status` / `stop` never start one; `restart` replaces the running one, or starts one, from this program. |
| `tend version` | Print the version |

Global flag: `--db <path>`.

There is no `tend done` and no delete: `tend state` exists for front ends that present tend elsewhere (devhub's panel), but triage and task management live in the TUI.

> **The shell holds no project state.** A bare `tend add` always lands in the default project and
> `tend ls` always shows every project, so the same command behaves identically in every terminal.
> Only the TUI, which has a visible selection, captures into a specific project without being told
> (it persists that selection through the `settings` table's `active_project_id`).

## 7. TUI

Built on Bubble Tea v2 + Bubbles v2 + Lip Gloss v2; Glamour v2 renders the body.

- **List view (default).** A grouped/tree view of the live view (sub-tasks nest under their parent), with vim-style navigation, an app-owned `/` filter (`filter.go`: the query is applied to the task slice before `groupTasks`, so the filtered view keeps its headings, tree, detail pane and keys; case-insensitive substring match on title + tags, every space-separated word must match, not fuzzy and not the body; live as you type, ⏎ keeps it, esc clears it, it shows in the header and survives project switches; Bubbles' own list filtering is off), a `:`/`Ctrl-P` command palette, and quick add. Tasks group by state by default; the `g` chord regroups by priority or by latest agent-session status (`gg` stays "top of list"), and `gt` opens a go-to-task modal (`gototask.go`): type an id and the list lands on that task with the detail pane open, moving the project column to its project, showing completed tasks, and expanding its ancestors as needed (a task under a snoozed top-level task has no row, and says so). `gf` opens the **task search overlay** (`search.go`): type a query and every task in every project, done and canceled included, whose title, tags or body contains each word (case-insensitive substring, first three words, `Store.SearchTasks`) is listed with its id, state, project and a body snippet; ⏎ jumps there through `gt`'s path. It is separate from `/`, which only narrows the current view. A project column scopes the list to the selected project (or shows all); `A` in the column archives the selected project, which drops out of the column but keeps its tasks, and `C` there shows the archived projects as a marked, dimmed shelf under the active ones so `A` can restore one (the `P` picker never offers an archived project as a destination). Archiving and `dd` deleting a project both stop at a which-key panel that names the project (and, for a delete, how many live tasks move to Unsorted) and go ahead only on `y`; restoring is immediate, being the undo. `dd` on a task (and the palette's delete) stops the same way, naming the task and how many sub-tasks cascade with it (`confirm.go`). `m` opens a move-to-parent picker (fuzzy-filtered over the breadcrumb paths) that re-parents the selected task and its sub-tree under another task in the project, or promotes it to the top level (the `(top level)` row). `b` opens the **dependency picker** (`dependencypicker.go`, fuzzy over title and project): every open task across every project, the ones the selected task already waits on checked and listed first; ⏎ or a digit toggles a row (`AddDependency`/`RemoveDependency`) and the picker stays open, so several blockers are set in one visit; a refused edge (a cycle) shows in the status line and leaves the row unchecked. The list row carries a dependency cell after the sub-task count: `⊘N` in the blocked colour while N blockers are still open, a green check once every blocker is done (the task is free to start), blank when it waits on nothing. `L` (or the palette's "Link branch…") opens the **branch link picker** (`linkpicker.go`): the branches of the task's repos (its links' repos, then its last session's cwd or the project cwd; `ctrl+o` types another path) under repo headings, fuzzy type-to-filter, linked ones checked and first; ⏎ or a digit toggles `LinkBranch`/`UnlinkBranch` and the picker stays open. A branch named `task-<id>`/`sub-<id>` sorts first as a hint and is never linked automatically. A link whose branch is gone reads `missing`; ⏎ on it, then on a branch, calls `RelinkBranch`. The TUI reaches git/but through the `VCS` interface in `vcsclient.go`; no git or not a repo is a status-line flash.
- **External diff tool (`D`, `internal/tui/difftool.go`).** `D` in the list or detail pane hands the terminal to an external tool showing the selected task's linked branch against `vcs.Base`, like `e` does for `$EDITOR` (`tea.ExecProcess`, no tmux). The tool is the `diff_tool` setting: a preset name from the single table in `internal/vcs/difftool.go` (`delta`, `difftastic`, `tig`, `diffnav`, `diffview`, `lazygit`, `but`, `less`, also the Settings view's choices) or a `sh -c` template with shell-quoted `{base}`, `{head}`, `{repo}`, run in the repo. Unset, it uses the first preset whose binary is on `$PATH`; a set preset that is missing falls back the same way with a flash. With several links the newest is used (flashed). External tools see refs only, so they show committed work only. No link flashes a hint to `L`.
- **Detail pane.** A `Task | Diff` tab bar tops it (`diffpane.go`); the chosen tab is one app-level field and survives moving to another task. With the pane focused (or full-width) `tab`/`shift+tab` switch tabs, claimed in a guard ahead of the global key switch so they never reach the list's expand toggle. The Diff tab shows the selected task's linked branch (`+N −M` in the tab bar): `diffPane` holds the links, rows (`BuildRows`), a line cursor kept 3 rows from the edges, and loads through a Cmd (`loadDiffCmd`: `TaskBranches`, `BranchExists`, committed + uncommitted diff) that returns a `diffLoadedMsg` carrying the task id, dropped if that task is no longer selected. It reloads on `dbChangedMsg` (via the reload's `syncDetail`) and on every poller tick (an idle tick sends `sessionsPolledMsg{changed: false}`), skipping while a load is in flight; the cursor survives a reload by `Anchor`/`FindRow`, never by row index, and keeps its screen position. Keys there: `j`/`k`, `ctrl+d`/`ctrl+u`, `g`/`G` (top/bottom; `g` is not the group chord on this tab), `B` cycles the linked branch (a selector line shows when there are several), `L` opens the link picker, `l` is a no-op, `h` goes back to the list, and `D` opens the selected link in the external tool. States: no link, branch missing, no git/not a repo each show a one-line message. Per-file folding and jumps: `h` on any row of an unfolded file folds it and lands on its header, `h` on a folded header gives focus back to the list (`HandleKey` reports it as `focusList` and the guard lets the global `h` run), `l` unfolds a folded header and does nothing elsewhere, `Z` folds every file or unfolds all when all are folded, `}`/`{` jump to the next/previous hunk header and `J`/`K` to the next/previous file header (no-ops past the ends). Fold state is keyed by file path in `diffPane.folded`, so it survives reloads and link switches within the task; there is no per-hunk folding. The Task tab is the pane below: glamour-rendered markdown body, a sub-task checklist, a `BLOCKED BY` section (the tasks this one waits on, done ones checked off, with an open count) and a `BLOCKS` section (the tasks waiting on this one), a `SESSIONS` section (this task's Claude Code sessions — launch, resume, or attach to a backgrounded one), and a `LOG` section (manual notes plus auto-generated session recaps). Scrollable and independently focusable so long histories are reachable. URL detection lets the user open a link under the cursor or all of them via the OS opener.
- **Triage view.** Filtered to `inbox`. Fast keys to set state, assign a project, add tags or a due date, open the body in `$EDITOR`, or send to `someday`/`done` — the batched processing pass.
- **Standup view.** Manual notes grouped by task plus a generated activity summary (completed/blocked/started, derived from `task_events`); yank the whole thing as markdown.
<<<<<<< HEAD
- **Pickers.** Every bottom-anchored chooser (command palette, `P` project, `m` parent, `b` dependency, `o` links, `r` sessions, `w` workflow, the workflows view's agent/model/permission/advisor/edge-target pickers, and the run view's gate, retry and takeover pickers) is one generic component, `picker[T]` in `picker.go`, and behaves the same way: type to filter (a fuzzy, in-order match on the row's label, substring hits listed first, `fuzzyFilter`), `↑`/`↓` or `ctrl+p`/`ctrl+n` move (`j`/`k` are filter text), a digit `1`-`9` picks the visible row carrying that number and, when no visible row does, is typed into the filter instead (the palette is unnumbered, so digits are always filter text), `⏎` picks, `esc` dismisses. At most ten rows show at once; past that the rows scroll under the highlight with an `↑ N more` / `↓ N more` row. A new picker supplies its items, a pure `label` function and a `pickerView`; it never re-implements keys or box drawing.
- **Workflows view.** Authoring for agent workflows (`internal/workflow`): the workflows on the left, the selected one's steps on the right in `sort_order`, three panes walked with `h`/`l` (workflows → steps → the selected step's edges). Create/rename/duplicate/delete workflows; add, reorder and delete steps; set a step's agent (`o`; settings the new one does not have go back to inherit), model, permission mode, advisor model (Claude only) and kind (agent/gate); edit its prompt template in `$EDITOR`. The model and mode pickers are the step's agent's. The step list doubles as the **text graph preview** (`workflow.Preview`): numbered steps, each annotated inline with every edge that is not the linear default `done -> next step` (`2  review  [approve -> 3]  [reject -> 1 (max 3)]`), and `[done -> end]` on a step nothing leaves. The **EDGES** sub-list under it shows the selected step's edges as `on <outcome> -> <step> (max N)`; `n` adds one and `e` edits one through a three-stage flow (outcome prompt, target-step picker, max-iterations prompt, esc anywhere abandons it; a renamed outcome deletes the old row since `SetEdge` upserts on `(from, outcome)`), `dd` deletes one. Adding a step after one with no edges writes `done -> new step` for you, so a linear workflow needs no edge work. `v` runs `workflow.Validate` (unreachable steps, a non-final step nothing leaves, a prompt naming an outcome its edges do not route -- only in a hand-off context: quoted or backticked, or in the same sentence as `finish`, `finish_step` or `outcome`, so wave-style prose that uses `ready` or `continue` as plain English is not flagged -- an agent loop-back with no `max_iterations`, templates that fail to render, an agent step with no permission mode -- it runs under the user's own settings, where a tool call they do not allow stops an unattended run, so the mode is asked for explicitly even where those settings would let the calls through) and also warns of a step whose agent cannot be run here (`workflow.AgentProblems`), listing the problems under the steps, recomputed on every reload so they disappear as they are fixed. An agent session can draft a workflow over MCP (§8, "Authoring over MCP") and it shows up here as it is written, since the view reloads on every DB change like the rest of the app.
- **Chat view (`chat*.go`, tend task #334).** A session over ACP (§8) shown as a conversation, full screen: `r` on a task always opens the session picker, whose first row is `+ new chat session` and second `+ new tmux session`; rows and the detail pane's SESSIONS name each one `chat · <agent>`, `tmux` or its host, and picking a chat session (there, or `⏎` in the agents view) opens this view. Starting one picks Claude or Codex, offers to install a missing adapter (the daemon cannot ask; npm's output goes to `<datadir>/adapters/install.log`), then asks for the directory and sends `session.start`. The conversation is `session.transcript` followed by `daemonclient.FollowTranscript`, redrawn at most every 50ms; the session row and its open permissions are read from SQLite and reloaded with the watcher and the poller. It renders user prompts, agent markdown (line breaks kept), thinking (capped at 6 lines), plans, and each tool call with its state and, folded, its output (the last 5 lines, 8 for a failed command, "N lines" for other tools) or its edit as a diff with the diff view's rows (`chatdiff.go`; the first 16). `chatscroll.go` scrolls by an anchor into the items, so only what is on screen is rendered (cached per item; a long reply still arriving is rendered in pieces). The prompt box grows to 8 lines: `⏎` sends, `alt+⏎`/`shift+⏎`/`ctrl+j` break the line, paste works, `ctrl+g` edits it in `$EDITOR`. A draft starting `/` or `$` lists the agent's own commands (`↑`/`↓`, `tab`/`⏎` completes, `esc` closes); `/exit` is tend's: it ends the session, without a confirm, and leaves. `shift+tab` picks the mode and `ctrl+o` the model from what the agent offers (`m`/`M` in the conversation); both are always shown under it. A mode that turns approvals off (`acpagent.SkipsApprovals`: Claude's bypass, Codex's full access; not Claude's auto or Codex's auto review, which still check each action) is confirmed with `y` before it applies, as is a user's own Codex permission profile (`acpagent.CustomMode`), which may not ask. `esc` goes between the box and the conversation (`j`/`k`, `ctrl+d`/`ctrl+u`, `g`/`G`, `tab`/`J` and `shift+tab`/`K` select a tool call, `o`/`l`/`space` unfold it, `Z` all of them, `X` ends the session after a confirm, `i`/`esc`/`⏎` types again, `q`/`h` goes back); `pgup`/`pgdn` scroll from either. **Commands still running** after a turn, and turns the agent starts by itself, are listed above the status line. `ctrl+c` interrupts a working agent (stopping an unprompted turn too), else stops what is running, else clears the draft, else leaves. A refused prompt (the agent is still working) stays in the box; a prompt to an ended session resumes it first. **Approvals** appear under the conversation with what they ask (command, or a diff of the edit) and numbered options, answered with one digit. The keyboard stays where it was, so nothing being typed is ever run as a command: with the box empty a digit answers, with a draft `esc` then the number, and digits are ignored for 600ms (`chatArmDelay`) after a request appears. Elsewhere the task's row shows the blocked glyph. Interrupt, stop and answers go on their own connection (`daemonclient.Sessions`), since calls on one connection run in order and a start or prompt may be waiting on the agent. The TUI's daemon keeper also runs while any session is held. Claude's adapter sends a foreground command's output only when it ends; Codex streams it. No image paste yet.
- **Running a workflow (`w`).** From the list or detail pane, `w` picks a workflow to run on the selected task (a picker like every other, see "Pickers" below), checks it can run at all (it has steps, every step prompt renders, each step's agent can be run, offering to install a missing adapter), prompts for a cwd (defaulting to the task's last session directory), then sends `run.start`. The chord returns to the TUI at once; the daemon (§8) drives every step from there, and watching it is the run view, below.
- **Watching a run (`v`, run view).** The detail pane gains a `WORKFLOWS` section under `SESSIONS`: one row per run on the task (state glyph, workflow · current step, state, elapsed, "output Ns ago" from the step log's mtime, and "runner gone" for a run left by a tmux runner that no longer exists). `v` opens the run view on the task's latest run, with every run on the task in a `RUNS` sidebar on the left (the projects column's width; `j`/`k` there switch the watched run, reloaded with it so states stay current): the run's step runs in the middle — iteration marker for a loop-back, outcome or the live state, the current step highlighted — and the selected step on the right: its conversation, drawn as the chat view draws it (`conversationLines`, followed over `session.transcript`), with `⏎` opening that chat; a `claude -p` step shows its stream-json log instead (`agent.RenderStream`), and `v` flips either to the raw lines. The right pane has **Log | Diff** tabs (`d` flips them; `tab` is the steps ↔ log focus flip here): the Diff tab is the detail pane's `diffPane` unchanged, on the watched run's task's linked branches, with the same cursor, fold and jump keys while the pane is focused, loaded when the tab opens, on a run switch and on the poller's tick, so a gate is decided with the code in front of you (`a`/`A`/`x`/`o` work on either tab; no link reads "no branch linked"). `// TODO(owner):` a run-start `HEAD` would give "changed since the run began". `h`/`l` walk runs → steps → log and back, as they move between panes everywhere in the app; `l` is never a toggle. The log tail-follows while the run is live. Controls send exactly what the CLI would: `p` pauses (`run.pause`), resumes a paused run (`run.resume`), or retries a failed one (`run.retry`) — on a run that failed mid-step a small picker in the takeover picker's mould asks whether to **retry the step** (continue its session, told what went wrong) or **rerun the step** (start it over on a fresh session, same step run), while a run with no unfinished step (a routing failure such as `max_iterations`) is retried at once; `cc` cancels, `a`/`x` decide the gate the run is waiting at (`approval.answer`, refused for an outcome the gate's edges don't route) — `A` approves with a message for the next step, typed into the same modal `x` uses for reject feedback, and `ctrl+⏎` in the `o` outcome picker does the same for any routed outcome (tend task #322) — and `t` takes the current step over (next bullet). The TUI never drives the run: what it shows is read from SQLite, except a live step's log, which `run.log` streams as it is written (the file is read if the stream fails). Run state changes arrive with the database watcher and the session poller's tick (`pollRuns`). Opening the TUI starts no daemon; while live runs need driving, or a session over ACP has an agent held, it starts one that has gone (`runDaemonKeeper`).
- **Taking over a step (`t`, `internal/tui/takeover.go`).** Moving from watching a run to driving it. `t` on a running or paused agent step pauses the run, waits until the daemon is no longer driving it (`Run.driving`; a step that never stops leaves the run paused with a flash after `runnerStopTimeout`), then opens the step's conversation in the chat view; a step `claude -p` ran is first taken on by the daemon (`session.resume`, `Store.AdoptStepSession`). The session has the step's MCP tools, so `finish_step` works by hand too. `r` on a paused run's step session from the session picker or the agents view, and `⏎` in the run view, are the same takeover (`resumeGuardedCmd`); while the run is running a step the daemon refuses a prompt to it (`busy`). On leaving the chat the takeover picker asks what the run should do: **continue the run** (pick the step's outcome from its edges, paste an optional deliverable into a modal, `run.finish_step`; a step that already called `finish_step` inside the session just resumes), **hand the step back** (`run.resume` with the step untouched: the same conversation goes on), **rerun the step** (`run.resume` with `start_over`: a fresh session, same step run and iteration), or **abandon** (`cancelled`); esc leaves the run paused. Leaving while the agent is still working keeps the run paused with no picker. Taking over a gate is approving or rejecting it; `t` says so.
- **Agents view (`A`).** Every Claude Code session in the selected project, across its tasks, in one list — the projects column stays on the left and scopes it exactly as it scopes the task list (`Store.ListSessionsForProject`, joined through the owning task). Live sessions by default, ordered blocked → working → idle → starting, then most recently active; `C` adds the ended ones. Each row is the picker's row (status glyph, label, its task, time since last active) plus a `step` marker for a workflow step's session, which is a chat session like any other. The right pane is the session's detail: for a live chat session, the end of its conversation (`chatpreview.go`: `session.transcript` followed from the last 256KB of the saved file while the row is selected, the last blocks folded, what is running, and any waiting approval, which is answered in the chat, not here; a tail with nothing to draw is read again from the start); for a live terminal session, a read-only preview of its tmux pane (`agentpane.go`: `agent.CapturePaneStyled`, i.e. `capture-pane -e`, re-captured every second by `runPanePreviewTicker` while the view is up, each line cropped ANSI-safely to the column and the bottom kept in view; the tmux window is never resized to fit), and `v` flips either to the task's detail pane (body, sub-tasks, SESSIONS, WORKFLOWS, LOG) so the recap is one keypress away, which is also what an ended session, one with no pane left to capture, or a conversation that cannot be read shows; for a `claude -p` step's, its stream-json log, tail-followed off the poller's tick exactly as the run view does (`v` in the pane flips raw; `v` from the list opens the run view and comes back here). `⏎`/`r` joins the selected session through the same guard as the `r` picker (a `claude -p` step's session is refused while its run is live and not paused). `dd` kills it: an interactive session through `agent.KillSession` on its tmux session, then `SetSessionStatus(ended)` — a status write, never `DeleteSession`, since a session that ran is the task's history; a step's whose run is running through its run (`run.cancel`), so process ownership stays with the daemon.
- **Schedules view (`X`, `internal/tui/schedules.go`; also the palette's "Schedules view").** Every schedule in one full-screen list: the workflow it runs, the task it runs on, its cron, when it fires next and how its last run went. `p` pauses or resumes the selected schedule, `r` runs it now (the CLI's `run-now`), `⏎`/`v` opens the run view on its last run; `X` or esc leaves. Creating, editing and deleting schedules stay in `tend schedule add/rm` and over MCP. It reloads on every DB change like the other views, so a tick's claims show up without a poll of its own. **Backup tick:** while the TUI is open, a goroutine (`runScheduleTicker`, a plain `time.Ticker` — `tea.Tick` would stall under `tea.ExecProcess`) calls `runner.TickVia` every minute with `runner.QuotaGuard`, so schedules still fire if the launchd agent was never installed; the claim CAS makes it harmless beside a launchd tick.
=======
- **Pickers.** Every bottom-anchored chooser (command palette, `P` project, `m` parent, `b` dependency, `o` links, `r` sessions, `w` workflow, the workflows view's model/permission/advisor/edge-target pickers, and the run view's gate, retry and takeover pickers) is one generic component, `picker[T]` in `picker.go`, and behaves the same way: type to filter (a fuzzy, in-order match on the row's label, substring hits listed first, `fuzzyFilter`), `↑`/`↓` or `ctrl+p`/`ctrl+n` move (`j`/`k` are filter text), a digit `1`-`9` picks the visible row carrying that number and, when no visible row does, is typed into the filter instead (the palette is unnumbered, so digits are always filter text), `⏎` picks, `esc` dismisses. At most ten rows show at once; past that the rows scroll under the highlight with an `↑ N more` / `↓ N more` row. A new picker supplies its items, a pure `label` function and a `pickerView`; it never re-implements keys or box drawing.
- **Workflows view.** Authoring for agent workflows (`internal/workflow`): the workflows on the left, the selected one's steps on the right in `sort_order`, three panes walked with `h`/`l` (workflows → steps → the selected step's edges). Create/rename/duplicate/delete workflows; add, reorder and delete steps; set a step's model, permission mode, advisor model and kind (agent/gate); edit its prompt template in `$EDITOR`. The step list doubles as the **text graph preview** (`workflow.Preview`): numbered steps, each annotated inline with every edge that is not the linear default `done -> next step` (`2  review  [approve -> 3]  [reject -> 1 (max 3)]`), and `[done -> end]` on a step nothing leaves. The **EDGES** sub-list under it shows the selected step's edges as `on <outcome> -> <step> (max N)`; `n` adds one and `e` edits one through a three-stage flow (outcome prompt, target-step picker, max-iterations prompt, esc anywhere abandons it; a renamed outcome deletes the old row since `SetEdge` upserts on `(from, outcome)`), `dd` deletes one. Adding a step after one with no edges writes `done -> new step` for you, so a linear workflow needs no edge work. `v` runs `workflow.Validate` (unreachable steps, a non-final step nothing leaves, a prompt naming an outcome its edges do not route -- only in a hand-off context: quoted or backticked, or in the same sentence as `finish`, `finish_step` or `outcome`, so wave-style prose that uses `ready` or `continue` as plain English is not flagged -- an agent loop-back with no `max_iterations`, templates that fail to render, an agent step with no permission mode -- it runs under the user's own settings, where a tool call they do not allow stops an unattended run, so the mode is asked for explicitly even where those settings would let the calls through) and lists the problems under the steps, recomputed on every reload so they disappear as they are fixed. An agent session can draft a workflow over MCP (§8, "Authoring over MCP") and it shows up here as it is written, since the view reloads on every DB change like the rest of the app.
- **Running a workflow (`w`).** From the list or detail pane, `w` picks a workflow to run on the selected task (a picker like every other, see "Pickers" below), checks it can run at all (it has steps, every step prompt renders, `claude` is on `$PATH`), prompts for a cwd (defaulting to the task's last session directory), then sends `run.start`. The chord returns to the TUI at once; the daemon (§8) drives every step headlessly from there, and watching it is the run view, below.
- **Watching a run (`v`, run view).** The detail pane gains a `WORKFLOWS` section under `SESSIONS`: one row per run on the task (state glyph, workflow · current step, state, elapsed, "output Ns ago" from the step log's mtime, and "runner gone" for a run left by a tmux runner that no longer exists). `v` opens the run view on the task's latest run, with every run on the task in a `RUNS` sidebar on the left (the projects column's width; `j`/`k` there switch the watched run, reloaded with it so states stay current): the run's step runs in the middle — iteration marker for a loop-back, outcome or the live state, the current step highlighted — and the selected step's log on the right, rendered from its stream-json (`agent.RenderStream`: assistant text and `⚙ Tool: summary` lines; `v` flips to the raw lines). The right pane has **Log | Diff** tabs (`d` flips them; `tab` is the steps ↔ log focus flip here): the Diff tab is the detail pane's `diffPane` unchanged, on the watched run's task's linked branches, with the same cursor, fold and jump keys while the pane is focused, loaded when the tab opens, on a run switch and on the poller's tick, so a gate is decided with the code in front of you (`a`/`A`/`x`/`o` work on either tab; no link reads "no branch linked"). `// TODO(owner):` a run-start `HEAD` would give "changed since the run began". `h`/`l` walk runs → steps → log and back, as they move between panes everywhere in the app; `l` is never a toggle. The log tail-follows while the run is live. Controls send exactly what the CLI would: `p` pauses (`run.pause`), resumes a paused run (`run.resume`), or retries a failed one (`run.retry`) — on a run that failed mid-step a small picker in the takeover picker's mould asks whether to **retry the step** (continue its session, told what went wrong) or **rerun the step** (start it over on a fresh session, same step run), while a run with no unfinished step (a routing failure such as `max_iterations`) is retried at once; `cc` cancels, `a`/`x` decide the gate the run is waiting at (`approval.answer`, refused for an outcome the gate's edges don't route) — `A` approves with a message for the next step, typed into the same modal `x` uses for reject feedback, and `ctrl+⏎` in the `o` outcome picker does the same for any routed outcome (tend task #322) — and `t` takes the current step over (next bullet). The TUI never drives the run: what it shows is read from SQLite, except a live step's log, which `run.log` streams as it is written (the file is read if the stream fails). Run state changes arrive with the database watcher and the session poller's tick (`pollRuns`). Opening the TUI starts no daemon; while live runs need driving it starts one that has gone (`runDaemonKeeper`).
- **Taking over a step (`t`, `internal/tui/takeover.go`).** Moving from watching a run to driving it, over the existing resume path — a headless step is one claude session, and the same session resumes interactively once nothing else drives it. `t` on a running or paused agent step pauses the run, waits until the daemon is no longer driving it (`Run.driving`; for a run from before the daemon, its tmux session disappearing; a step that never stops leaves the run paused with a flash after `runnerStopTimeout`), then resumes the step's session exactly as `r` does — tmux-wrapped, terminal handed over, and with the step's MCP tools bound (`WriteMCPConfig` with the step run id, so `finish_step` works by hand too). `r` on a paused run's step session from the session picker or the agents view is the same takeover (`resumeGuardedCmd`); while the run is live and not paused it stays refused. On return the takeover picker asks what the run should do: **continue the run** (pick the step's outcome from its edges, paste an optional deliverable into a modal, `run.finish_step`; a step that already called `finish_step` inside the session just resumes), **hand the step back** (`run.resume` with the step untouched: the daemon continues the same session headlessly), **rerun the step** (`run.resume` with `start_over`: the step is started over on a fresh session, same step run and iteration), or **abandon** (`cancelled`); esc leaves the run paused. No recap fires for a takeover return, since a `claude -p --resume` recap would race the daemon's own headless resume of the same session. A backgrounded (detached) takeover session keeps the run paused with no picker — it is still a live claude on the step's transcript. Taking over a gate is approving or rejecting it; `t` says so.
- **Agents view (`A`).** Every Claude Code session in the selected project, across its tasks, in one list — the projects column stays on the left and scopes it exactly as it scopes the task list (`Store.ListSessionsForProject`, joined through the owning task). Live sessions by default, ordered blocked → working → idle → starting, then most recently active; `C` adds the ended ones. Each row is the picker's row (status glyph, label, its task, time since last active) plus a `headless` marker for a workflow step's session. The right pane is the session's detail: for a live interactive session, a read-only preview of its tmux pane (`agentpane.go`: `agent.CapturePaneStyled`, i.e. `capture-pane -e`, re-captured every second by `runPanePreviewTicker` while the view is up, each line cropped ANSI-safely to the column and the bottom kept in view; the tmux window is never resized to fit), and `v` flips it to the task's detail pane (body, sub-tasks, SESSIONS, WORKFLOWS, LOG) so the recap is one keypress away, which is also what an ended session or one with no pane left to capture shows; for a headless one, its step's stream-json log, tail-followed off the poller's tick exactly as the run view does (`v` in the pane flips raw; `v` from the list opens the run view and comes back here). `⏎`/`r` joins the selected session through the same guard as the `r` picker (a headless session is refused while its run is live and not paused). `dd` kills it: an interactive session through `agent.KillSession` on its tmux session, then `SetSessionStatus(ended)` — a status write, never `DeleteSession`, since a session that ran is the task's history; a headless one through its run (`run.cancel`), so process ownership stays with the daemon.
- **Schedules view (`X`, `internal/tui/schedules.go`; also the palette's "Schedules view").** Every schedule in one full-screen list: the workflow it runs, the task it runs on, its cron, when it fires next and how its last run went. `p` pauses or resumes the selected schedule, `r` runs it now (the CLI's `run-now`), `⏎`/`v` opens the run view on its last run; `X` or esc leaves. Creating, editing and deleting schedules stay in `tend schedule add/rm` and over MCP. It reloads on every DB change like the other views, so a tick's claims show up without a poll of its own. **Backup tick:** while the TUI is open, a goroutine (`runScheduleTicker`, a plain `time.Ticker` — `tea.Tick` would stall under `tea.ExecProcess`) calls `runner.TickVia` every minute with `runner.QuotaGuard`, so schedules still fire if the launchd agent or systemd timer was never installed; the claim CAS makes it harmless beside an installed one's tick.
>>>>>>> origin/main
- **Settings view (`,`, `internal/tui/settings.go`; also the palette's "Settings").** A form over the `internal/settings` registry: entries grouped under their `Section` heading, each one a label and an input-style field with its description underneath; an unset field shows its default as a dimmed placeholder, and the header counts the customized ones. `⏎` edits by kind: a `choice` field opens a dropdown under it ("auto (default)", the entry's choices, then "custom…", which focuses the field's inline input for a template), a `text` field focuses its inline input prefilled with the current value (`⏎` saves, esc cancels; while it is focused every key types and live reloads wait), a `bool` field flips. `x` resets the field (`ClearSetting`); `esc` or `,` leaves. A value `settings.Validate` refuses shows its message under the field and in the status line, the input stays open on it, and nothing is written. Rows and sections come from `settings.Entries()`, so a new registry entry needs no TUI change; it reloads on every DB change like the other views.
- **Editing the body.** Shells out to `$EDITOR` — there is no in-terminal markdown editor.
- **Live updates.** The TUI reloads on its own when another process commits to the database — an agent session's MCP tool call, `tend add` from another shell, a workflow runner. The TUI does not use the daemon for this: `store.Watcher` polls SQLite's `PRAGMA data_version` (the mechanism the SQLite docs name for this) on a dedicated pinned connection every 500ms, and a change becomes a `dbChangedMsg` that runs the same reload fan-out as a mutation, minus the status flash. Rules for that path: background reloads re-select the list row **by task id**, never by index, and never reset the detail pane's scroll; a change arriving mid-input (`/` filter, prompt, note modal) or while a reload is already in flight is deferred and applied once, not dropped — the pragma read that noticed it is consumed, so there is no second chance to see it.
- **Usage gauges.** The header carries a centered segment showing the Claude subscription limits in every view, including the loading screen: the five-hour window and the all-models week, each as a gauge, a percentage that turns amber at 60% and red over 80%, and when it resets — relative while that's under a day out ("in 42m"), a weekday and time once it isn't ("Thu 11pm") (`quota.go`). A goroutine beside the session poller runs `agent.FetchQuota` (`claude -p --output-format json --no-session-persistence --strict-mcp-config /usage`, a local command that reaches no model) at startup and every minute. A failed call keeps the last reading, faint; an API-key login (no subscription limits) or a missing `claude` shows nothing. The segment is centered between the header's left and right sides and gives up its own detail first as the terminal narrows — bars, then the reset time — before the view's own right-hand text (the shown count, etc.) is dropped to make room; the percentages themselves are the last thing to go.
- **Transcript usage scan.** On its own goroutine (`internal/tui/usage.go`), separate from the quota poller above, the TUI scans `~/.claude/projects/**/*.jsonl` every five minutes, deduplicating by `message.id` (a resumed session replays its history into the new transcript) and rolling the result up over five hours, seven days and all time (`usage.Summarize`). A stat-only fingerprint of the tree (file count, total bytes, newest mtime) guards each tick, so an unchanged tree costs one stat per transcript rather than a full parse. Nothing is written to SQLite — the transcripts are the durable copy. No view renders this yet (tend task #29).
- **Light and dark.** `Init` asks the terminal for its background color, `runBackgroundTicker` asks again every two seconds so a theme switched while tend is open is followed, and the reply (`tea.BackgroundColorMsg` → `app.setDark`) rebuilds `Styles`, the glamour body renderers, the conversation caches (`chatCache.dark`) and the inputs for it. Dark is the default until a reply arrives, or if none does.
- **Glyphs.** `TEND_GLYPHS` picks the symbol set in `styles.go`: unset or `unicode` (the default), `nerd` for a terminal with a Nerd Font (the usage gauges become Fira Code's joined progress bar), `ascii` for a terminal without usable Unicode.

Full key bindings live in `internal/tui/keys.go` and are discoverable in-app via `?` — not duplicated here since they're a fast-moving implementation detail, not architecture.

## 8. Agent sessions (Claude Code integration)

A task can have one or more Claude Code sessions bound to it, launched and managed from the detail pane's `SESSIONS` section (`r`). This is the mechanism by which a task carries not just its own notes but a live or resumable record of the agent work done against it.

- **Launch/resume.** `internal/agent.LaunchCmd`/`ResumeCmd` build the `claude` invocation; the TUI hands it to `tea.ExecProcess` for the terminal handoff. A session's `claude --session-id` is generated up front (`session_id.go`) so tend never has to discover it after the fact. `LaunchCmdWith` adds the per-step extras a workflow run needs — an initial prompt (claude's positional argument), `--model`, `--permission-mode`, `--advisor` and `--append-system-prompt` — and is otherwise `LaunchCmd`; `ResumeCmdWith` is `ResumeCmd` plus the system prompt block and `--advisor` (unlike model and permission mode, claude re-reads the advisor on every invocation, so a resume forwards it too; verified against claude 2.1.272, tend task #32).
- **Task brief (tend task #292).** Every interactive launch, and every fresh `claude --resume` (not a tmux re-attach, which starts no process), gets the bound task as `--append-system-prompt-file`: `task.SessionSystemPrompt` renders a `task.SessionBrief` — the task's facts (state, project and its cwd, priority, due, tags, dates), its parent, its sub-tasks with their states and a "waiting on N" marker, the `BLOCKED BY` and `BLOCKS` sets, the body, and the ten most recent log entries — with a preamble saying the session is bound to the task, that the block is a launch-time snapshot, and that the tend MCP tools read and change the live task, then asks the session to call `mcp__tend__link_branch` for any branch it creates for the task (`mcp__tend__list_task_branches` shows what is linked; listing the linked branches in the facts is a `TODO(owner)`) and to end its commit messages with a `Tend-Task: <id>` trailer. The TUI assembles the brief from the store inside the launch/resume Cmd (`sessionBriefPrompt` in `sessions.go`), so a session no longer has to open with "review the current tend task". Like the MCP config, it is a convenience layered on the launch, not a condition of it: an unreadable task yields no block, and a relation that fails to load just leaves its section out. Workflow steps do not get the brief — their prompt template already carries the task (`{{.Task.Body}}`, `{{.Subtasks}}`) — so `workflow.StepSystemPrompt` carries the same branch-link and `Tend-Task` trailer instructions (`HandoffContext.TaskID`, `workflow.LinkBranchTool`).
  - *Why a file, and the three guardrails.* tmux ships the whole `new-session -- claude …` argv from client to server in one 16KB imsg and exits 1 with "command too long" past that, before claude ever runs — so with the brief inline as `--append-system-prompt`, every launch on a task whose body had grown past ~15KB died on the spot (eight tasks in a real database were between 54KB and 270KB). (1) The brief now goes through `agent.WriteSystemPrompt`, a temp file with the MCP config's lifetime (removed when the session really ends, not when it is backgrounded), so the argv carries a path. (2) `task.SessionSystemPrompt` caps the body at `briefBodyLimit` (48KB, ~12k tokens; the brief is sent on every request): a longer body is abridged to its head (the original description) and tail (the latest appended notes) around an "omitted here" marker, on line boundaries, and the heading says how much was kept and that `mcp__tend__get_current_task` has the rest. (3) `wrapInTmux` checks `agent.CommandFitsTmux` and runs claude directly, without backgrounding, if a wrapped command would ever exceed the cap again. A step's hand-off block goes to its agent over ACP, not on a command line.
- **Row at launch (tend task #177).** The `agent_sessions` row is written *before* the handoff (`Store.CreateSession`, inside `launchSessionCmd`'s Cmd), with status `starting` and `status_updated_at` stamped, so the session's own hooks land on a row from its very first turn — a fresh session reads `starting` then `idle` without a resume, and a headless runner has something to watch. It used to be written when `tea.ExecProcess` returned, which dropped every hook a brand-new session fired (`SessionStart`, the first `Stop`). The handoff returning only touches the row (`sessionFinishedMsg`); a handoff that returns an error deletes it (`Store.DeleteSession`) so a broken launch leaves no phantom session. A step's session row is written by the daemon once the agent returns its session id.
- **Hosted sessions.** A session `tend session prepare` recorded (`agent_sessions.host`, e.g. `devhub`) runs in another program's terminal, in no tmux of tend's. Its hooks and MCP tools work as for any session, but tend cannot attach to, resume or kill it: the TUI's `r` refuses with a flash naming the host, and the agents view's kill only marks it ended (for a pane closed without a `SessionEnd`). The capture-pane poller skips it (it has no tmux name), so it never reads `working`, and it owes no recap.
- **Backgrounding.** Sessions run inside `claude` wrapped in `tmux`, on a dedicated `-L tend` socket with a generated, hands-off config (`internal/agent/tmux.go`). Detaching (`C-h` or `C-Space d`) returns to tend while `claude` keeps running; resuming a task with a live backgrounded session re-attaches instead of starting a second process. Any `tend` instance on the host can attach, since it's the same socket and the same shared SQLite file.
- **Status.** `agent_sessions.status` is populated two ways: Claude Code hooks (`SessionStart`/`Stop`/`Notification`/`SessionEnd`), injected via a per-session `--settings` file and reported through the hidden `tend agent-hook` command; and, for the one state no hook covers (actively generating/running a tool, "working"), a poller in `internal/tui` that reads the pane's rendered text via `tmux capture-pane` and classifies it (`internal/agent/status.go`: the spinner line's shape, `✶ Verb… (1m 7s · …`, since claude 2.1.291 dropped the `esc to interrupt` hint the classifier first keyed on; the old literal still matches older builds). Hook-reported status always wins a race against the poller's guess (a compare-and-swap on `status_updated_at`). A workflow step's session is a session over ACP, whose status the daemon writes from the holder's log; one that an older tend ran as `claude -p` has no pane, so the agents view reads its status from its run while its step is the run's current unfinished one (`agentRow.status`), the same mapping as below. What the list row, the `g a` grouping and the detail glyphs show is `Store.SessionStatuses`, which merges live runs in: a task with a non-terminal run takes the run's state mapped into this vocabulary (`workflow.RunState.SessionStatus`: pending→starting, running→working, waiting_review→blocked, paused→idle), except that a paused run yields to the task's latest session status when there is one (a takeover in progress) — so a gate waiting at a run with no session rows still reads blocked, with no fake session row and no second glyph family. Terminal runs fall through to the sessions.
- **Recap.** When a session's terminal handoff returns (ended, not backgrounded), tend fires a headless `claude -p --resume` follow-up asking for a short label + recap, and logs the recap as a normal `LogEntry` on the task — the fix for "I took a break and lost the thread." A session backgrounded instead of exited defers this (`needs_recap`) until some tend instance observes it's really gone.
- **MCP.** `tend mcp --task-id <id>` is spawned by `claude` itself (via a per-session `--mcp-config` tend writes at launch, `internal/agent/mcp_config.go`) and gives that session direct read/write access to its bound task — creating sub-tasks, renaming (`set_task_title`), updating the body, changing state, setting project/tags/priority/due — without inventing a scratch markdown file. The full tool list is in §6; the handlers are in `internal/mcpserver/tools.go`. There is deliberately no log-entry tool: log entries are the user's, agents write to the task body. The same server also carries the workflow authoring surface (`internal/mcpserver/workflows.go`, `registerWorkflowTools`): every session, not only a workflow step's, can list, create and edit workflow definitions — drafting a workflow is ordinary task work and binds to no task or run. See "Authoring over MCP" under Workflows below. The branch-link tools (`internal/mcpserver/branches.go`: `link_branch`, `unlink_branch`, `list_task_branches`) are registered for every session too: `repo_path` defaults to the server's `os.Getwd()` (claude's own cwd), a relative one resolves against it, the path is stored absolute and cleaned, linking is idempotent, unlinking an absent link returns the list with a `note`, and nothing asks git whether the branch exists (`mcpserver` does not import `internal/vcs`).

### Workflows

A workflow (`internal/workflow`, §5) is a graph of steps a task can run. This is the third thing tend does (§1), and it reuses everything above rather than adding a parallel system: an agent step **is** a Claude Code session on the task (an `agent_sessions` row with `workflow_step_run_id` set, the same `--session-id`/`--mcp-config`/`--settings` plumbing, the same hooks), a gate is a pause, and every bit of run state is a row in the same SQLite file.

**The daemon runs them** (tend task #329; `internal/runhost`). There is one `runner.Runner` per live run, a goroutine in the daemon; no tmux is involved. The database is the queue: `run.*` and `approval.answer` are writes made exactly once (§8, "The daemon"), and the host, woken by any change, starts a runner for every run that wants one, which is also how runs are recovered after a crash or restart. Everything else reads the database. `finish_step` still writes there from the step's MCP server, and the daemon picks it up. The surfaces, in the order a reader meets them: authoring in the **Workflows view** and running/watching via `w`/`v`/`t`/`A` (§7); the `tend workflow` command group (§6); the tables (§5); the runner and step tools (the bullets below); the domain rules in `internal/workflow` (§4).

- **Steps are sessions** (tend task #335; `sessionhost/steps.go`). `Host.Steps()` is the runner's `Exec`: an agent step is a session over ACP in a holder (below), on the step's `agent`, with the step's model, mode and advisor (Claude only, passed as `--advisor`; Claude's model is given at session creation as `claude --model` was, not as a config option, so a full model id works), the runner's hand-off block for a system prompt instead of the task brief, and `--step-run-id` on its MCP server. A holder keeps the agent working while the daemon is down, and the next daemon goes on reading it, so a kill loses nothing and starts no step again. The turn's result (stop reason, final text, denied tool calls) is saved on its prompt; a permission the agent asks for is an approval of the run's (kind `permission`), told by desktop notification, and the run waits. The session is closed when the step ends, not when the run pauses. A step whose turn ended with a command still running (an agent watching something for hours) is waited for (`afterTurn`): through the turns Claude takes by itself when one ends, whose last text and result become the step's, until nothing has run for `Config.BackgroundSettle` or nothing was heard for three hours; `finish_step` ends the wait at once, save for a turn under way. A pause stops the command or that turn, and the resumed run goes on with the step. While the run is paused or cancelled its driver goes on stopping what the agent starts by itself (`driver.holdBack`), since a command that ended just before can still wake it; someone who takes the step over and prompts it lifts that.
- **Upgrading.** A step `claude -p` began before the upgrade is still found through the record beside its log (`runner.ProcExec`): one left running is waited for or stopped, and one paused or interrupted is resumed over ACP on the same Claude session (`Store.AdoptStepSession`, with the step run's model and mode), its old log kept as the first part of the step's. A run with a `tmux_session` belongs to a runner started before the daemon: it is left alone while that session exists (or tmux cannot be asked), and after it is gone waits for `tend workflow resume`.

- **Workflow runner.** `internal/runner` drives one run from step to step. It claims the run (`Store.ClaimRun`, a CAS, so two runners for one run see one winner), then loops: pick the next step from the previous step run's outcome via the live `workflow_edges` (no edge → run `done`; an edge's `max_iterations` exceeded → run `failed` with a message on `workflow_runs.error`), render the prompt (`Input` = previous deliverable, or the previous step's own input when its deliverable is empty; a loop-back edge to a step that already ran carries it as `Feedback` instead and keeps the original `Input`; a gate's deliverable is a reviewer's message, so on a forward edge the next step gets what the gate reviewed as `Input` and the message as `Feedback` — approve with a message, tend task #322), write the step run, and hand it to `Exec`. Every agent step also gets a runner-built system prompt block (`workflow.StepSystemPrompt`, recorded on the step run as `system_prompt`, migration 00013): which step of which workflow this is, that the run cannot continue until `mcp__tend__finish_step` is called with one of the step's outcomes, and that the tool does not end the session — so the hand-off contract never depends on a `prompt_md` author remembering it. When the turn ends, an outcome written by `finish_step` stands; a refusal or error stop reason, or any denied tool call, fails the run loudly. A step that ran fine but never called `finish_step` falls back to the stream's final text as a `done` deliverable **only when `done` is its sole outcome** (`workflow.FallbackAllowed`: no edges, or a single `done` edge). Any other step is nudged once — its own session is resumed with `workflow.NudgePrompt` over the crash-resume path, same step run, not a new iteration — and if that turn also ends without `finish_step` the run fails naming the step and the outcomes it routes, rather than routing on a guessed `done` (seen for real: a haiku review step that "approved" in prose and ended the run silently). Gate steps park the run in `waiting_review` and poll the step run for a decision. `paused`/`cancelled` written by the TUI or CLI are polled between and during steps; a pause interrupts the step's turn and leaves its session resumable. **Crash resume:** state lives in SQLite, so a new daemon takes over a run left running and re-enters at `current_step_run_id`: a turn that ended meanwhile settles the step, one still running is waited for, and a session whose agent is gone is resumed with `workflow.ResumePrompt`; a conversation the agent no longer has restarts the step on the same step run. **Retry:** a failed run is the one terminal run that can be re-entered — `tend workflow retry <run-id>` (or `p` in the run view) queues it again with the failure kept on the row (`Store.RetryRun`); the runner reads the reason before `ClaimRun` clears it, brings the failed step run's model, permission mode and advisor model up to date with its step (`SetStepRunSettings`, so a step that failed on denied tool calls is fixed by setting its mode and retrying), and continues the session with `workflow.RetryPrompt` quoting the failure instead of `ResumePrompt`; `--fresh` (the picker's "rerun the step") goes through `RestartStep` first so the step starts over on a new session. A failure that left no unfinished step (an edge's `max_iterations` exceeded, `claude` missing) is simply re-evaluated from where the run stood, so raising the bound and retrying lets the run go on. An unfinished step run with an **empty session id** is one nobody owns — `runner.RestartStep` cleared it, the TUI takeover picker's "rerun the step" — and is started over the same way before the old session is consulted. The runner's progress goes to `runs/<run-id>/runner.log`. **Step telemetry (tend task #31):** the daemon's session host serves an `internal/telemetry` receiver on an ephemeral `127.0.0.1` port; a step's agent process gets `agent.TelemetryEndpoints.Env` (`CLAUDE_CODE_ENABLE_TELEMETRY`, OTLP `http/json` logs and metrics, 1s export intervals, delta temporality) with the **step run id in the URL path**, so attribution never depends on timing or session ids. The events go to `workflow_step_run_events`. It is forward-only enrichment: a bind failure, bad payload or DB error is logged and never fails a step or run. A step that outlives its daemon loses what it sends from then on, since the next daemon listens on another port; Codex sends none. **Step usage:** whenever an attempt ends, the runner sets the step run's token columns from `Accountant.Usage`: `transcript.StepUsage` over the step's sessions' transcripts (and an old step's log), which `get_step_run_usage` reads too. Claude's adapter is asked for its raw `result` messages, so cost, turns and denials are the same as `claude -p` gave; Codex reports tokens but no cost or duration.
- **Step tools.** A workflow step's session is spawned with `--step-run-id` as well (`sessionhost` adds it to the session's MCP server), which registers two more tools bound to that one step run: `get_workflow_step` (workflow and step names, iteration, `Input`, `Feedback`, and the allowed outcomes, read live from the step's edges — `done` alone when it has none) and `finish_step(outcome, deliverable)`, the hand-off. `finish_step` normalizes the outcome the way edges are stored, refuses one the step does not route (naming the ones it does), and is one-shot (`Store.FinishStepRun`); it does not end the session. The runner tells every step's session about these tools by their exact ids (`mcp__tend__finish_step`, `mcp__tend__get_workflow_step`, constants in `internal/workflow`) in the injected system prompt (another agent is told the tools' names on the `tend` MCP server), and its end-of-turn fallback only applies to a step whose sole outcome is `done`; everything else must hand off through `finish_step` or the run fails (see "Workflow runner"). `Feedback` is persisted on `workflow_step_runs` (migration 00012) alongside `input` so the tool reads back exactly what the prompt was rendered with. An ordinary session never sees these tools. The block also asks the step to call `mcp__tend__link_branch` (`workflow.LinkBranchTool`, also named in the `select:` hint) for any branch it creates and to end its commits with a `Tend-Task: <id>` trailer. The same registration adds `notify(title, body?, url?)`, a desktop notification (`internal/notify`): with a `url` (validated `http(s)://host…`) a click opens it, otherwise a click activates the terminal named by the `notify_activate_bundle_id` setting (default Ghostty, read per call); a failed send is reported in the result, never as an error.
- **Authoring over MCP.** `internal/mcpserver/workflows.go` exposes enough of the store's workflow, step and edge writes for an agent session to draft a workflow from a description (tend task #188): `list_workflows`, `get_workflow` (by id or case-insensitive name), `create_workflow`, `update_workflow` (rename/description), `add_workflow_step`, `update_workflow_step` (name, kind, agent, model, permission mode, advisor model), `set_step_prompt`, `reorder_workflow_steps`, `delete_workflow_step`, `add_workflow_edge` and `delete_workflow_edge`. They are registered for every session (`registerWorkflowTools` in `server.go`), not only a step's — nothing here is bound to a task or a run. The convention is that `get_workflow` and **every mutation** return the whole graph: the steps in authoring order with their prompts, settings and outgoing edges (`to_step` by id and name, `max_iterations`), a `preview` from `workflow.PreviewText` (the same text the Workflows view shows) and `problems` from `workflow.Validate` — so the agent sees the effect of each edit, and what the validator would flag, without a second call; a workflow with no steps yet is a draft, not a problem, and reports none. `add_workflow_step` mirrors the TUI's default-edge convenience: unless `link_from_previous` is false, the previous step, if it has no edges yet, is linked to the new one with `done -> new`, so steps added in order form a linear workflow with no edge work (the previous step is read before the append, so "previous" is unambiguous when two sessions author at once). `prompt_md` goes through `workflow.ValidatePrompt` on `add_workflow_step` and `set_step_prompt` — a template that does not render is refused at authoring time rather than failing every run at launch (a gate's prompt is ignored). `agent` is `claude` (default) or `codex`; `model`, `permission_mode` and `advisor_model` accept `inherit` for the stored `""` and are checked against the step's agent (`workflow.SettingProblems`: its own permission modes, no advisor on Codex, no Claude alias on another agent), because a value the agent rejects fails the run long after authoring; full model ids are not restricted. A change of agent is refused while the step keeps a setting the new one does not have. `add_workflow_edge` upserts on `(from_step_id, outcome)` like `SetEdge`, and `delete_workflow_edge` addresses an edge by the same natural key — "drop review's reject route" — rather than an edge id the agent would have to look up first; a miss names the outcomes the step does route. `delete_workflow_step` removes the step and every edge touching it, refused once a live run has executed it. There is deliberately **no `delete_workflow`**: an agent confusing two ids should at worst lose a step it added, not a procedure the user authored; deleting a workflow stays in the TUI. These tools are for drafting — the Workflows view (§7), which reloads live as the rows land, is where the user refines the result.
- **Inspecting a run over MCP.** `internal/mcpserver/runs.go` (`registerRunTools`, every session, tend task #327) is the read-only counterpart to authoring: `list_workflow_runs` (defaulting to the bound task) lists a task's runs newest first with each one's current step; `get_workflow_run` returns one run's step runs in order plus a per-step total (how many times each step ran, for how long) — the prompt, input, feedback and deliverable are reported by length only, `include_deliverables`/`include_inputs` opt in to the text itself, so a long-running loop does not flood the context by default; `get_step_run_usage` tallies one step run's sessions' transcripts, and a `claude -p` step's stream-json log (`transcript.StepUsage`), into cost, tokens, turns, duration, permission denials, sub-agent stats and tool-call counts (top-level and sub-agent, with the bytes each tool's results put back into context) — counters summed across a resumed step's repeated result records, cost and the per-model breakdown taken from the last one rather than summed. `get_step_run_usage` also carries a `telemetry` block when the run captured OpenTelemetry (`workflow_step_run_events`): requests, tokens and cost by `query_source`, agent and model, API errors by status code, and `session.count` by `start_type` — the resume measurement — marked as best-effort enrichment beside the authoritative log totals. Before these, answering "why did that run take four passes" or "where did the tokens go" needed direct SQLite and log-file access.

### Schedules

A schedule (`workflow.Schedule`, §5) is a timer on a workflow run, not a new kind of run: it binds a workflow to a task and a cwd with a five-field cron expression (`workflow.ParseCron`, local time) and, when due, produces the same `pending` run `tend workflow start` would, which the daemon then drives. This is the fourth thing tend does (§1), and it adds one trigger and no new execution machinery.

**The trigger is one-shot.** It is `tend schedule tick`: a one-shot process that reads the due schedules, has the daemon fire them and exits. `tend schedule install` sets up what runs it every minute: on macOS a launchd agent (`internal/launchd`, `~/Library/LaunchAgents/com.github.jwstover.tend.schedule-tick.plist`, also at load), on Linux a systemd user timer with a oneshot service (`internal/systemd`, `tend-schedule-tick.{timer,service}` in `${XDG_CONFIG_HOME:-~/.config}/systemd/user`). The tick also starts a daemon again when live runs have none; `tend schedule uninstall` removes it. The TUI runs the same `runner.TickVia` once a minute while it is open as a backup (§7), so a user who never installed either still gets schedules fired while tend is up. Both triggers may run at once; the claim below makes that safe.

- **Tick.** `runner.TickVia(ctx, store, starter, now, guard)` lists `Store.DueSchedules` (enabled, `next_run_at <= now`), asks the guard once, then for each schedule sends `run.start` with it and `due_only`, so claiming the schedule and creating its run stay one transaction in the daemon. A failure is reported per schedule in the `TickResult` and never stops the others (a schedule that could not be claimed stays due); only an unreadable due list fails the tick.
- **Claim.** `Store.ClaimSchedule` advances `next_run_at` with a compare-and-swap as the **first** write of its transaction and only then inserts the run: two ticks racing for one due time see one winner, and the loser matches no row and gets the zero claim. The advance and the insert share one transaction, so a failed insert rolls the advance back. The next time is computed from `now`, not from the old `next_run_at`, so a laptop that slept through twenty intervals starts one run when it wakes.
- **Overlap.** The only policy is `skip`: while the schedule's last run is live (not terminal) the claim starts nothing and reports why (`run 12 is still running`), though `next_run_at` still advances so the schedule does not fire the moment the old run ends.
- **Quota guard.** An unattended run must not eat the subscription, so `runner.QuotaGuard` reads `agent.FetchQuota` (the header's `/usage` call, short timeout) and, when the five-hour window is at or past `runner.QuotaSkipPercent` (80), skips the whole tick *before claiming anything*: the schedules stay due and are retried next minute. Any failure to read the quota (no `claude`, an API-key login, a timeout) proceeds, since a broken gauge must never stop schedules. `run-now` is not guarded: it is the user asking.
- **Template data.** A scheduled run's step prompts see `{{.Schedule.Name}}` and the previous run of the same schedule as `{{.Schedule.LastRunAt}}`, `{{.Schedule.LastRunState}}` and `{{.Schedule.LastDeliverable}}` (`workflow.PromptSchedule`, built by `runner.NewPromptSchedule` from `Store.ScheduleRunContext`). An unscheduled run gets the zero value, so `{{if .Schedule.Name}}` asks "am I scheduled?" and a prompt can carry a daily digest forward from yesterday's.
- **Notifying.** An unattended run has no one watching its pane, so a step ends by telling the user with the `notify` step tool (§8, "Step tools"); a scheduled run otherwise shows up only in the Schedules view and the run view.
- **Surfaces.** The `tend schedule` group (§6), the Schedules view and backup tick (§7), and over MCP `list/create/update/delete_schedule` (§6) — an agent session can draft a schedule as it drafts a workflow, but cannot fire one.

### The daemon

`tend daemon` (`internal/daemon`) serves the API of `internal/api` on a Unix socket, one process per database. It runs the workflows (above): `hello`, `daemon.status`/`stop`/`restart`, `events.subscribe`, `stream.credit`/`close`, `run.start`/`list`/`get`/`pause`/`resume`/`cancel`/`retry`/`finish_step`/`log`, `approval.list`/`answer`, and `session.list`/`get`/`start`/`prompt`/`interrupt`/`stop`/`stop_background`/`resume`/`set_options`/`transcript` (`sessionhost`, "Sessions over ACP"). `Options.Work` is where `runhost` runs, and `Bus` how it publishes `run.changed` and `approval.changed` and hears of database changes. Every change is saved by its `request_id` before it is acted on (below); paired devices are #341 (every connection is `local` today, and access is already checked in the one dispatch function).

- **Where it is.** `wire.PathsFor` hashes the database's absolute, symlink-resolved path into `/run/user/<uid>/tend/<hash>.sock` (or `/tmp/tend-<uid>/` without that directory). `$XDG_RUNTIME_DIR` and `$TMPDIR` are deliberately ignored: a shell and launchd must compute the same socket. `/run/user/<uid>` itself comes and goes with login, so clients try both places (`wire.Dial`). The lock, `<db>.daemon.lock` holding the pid, is beside the database, so there is one daemon whichever directory it listens in. The daemon's working directory is the database's. The log is `<db>.daemon.log` beside the database (rotated once at 5MB by the client that starts a daemon).
- **Only the user.** The directory is 0700 and must be owned by the user, the socket 0600, and both ends check the peer's uid (`SO_PEERCRED` / `LOCAL_PEERCRED`).
- **One per database.** The daemon holds an `flock` on the lock file for its life; a second one exits 0 when the first answers. Only the lock holder removes a stale socket. It stops by itself if its socket file disappears.
- **Client.** `daemonclient.Dial` connects or spawns `<this executable> --db <path> daemon` in a new session. `daemon.restart` and `daemon.stop` both just exit; the client that asked for a restart spawns the successor from its own executable. A client restarts an older daemon (strictly newer semver, or a newer API when none is shared; never a downgrade, and `(devel)` compares to nothing). `Subscribe` and `Follow` outlast lost connections; a plain `Call` cut off fails with `ErrDisconnected` and is not resent. A subscriber starts a daemon again after `tend daemon stop`.
- **Protocol details** beyond #322: the frame length is big-endian and counts the body; a stream starts with no credit; a stream frame with no data ends the stream; a heartbeat repeats the last event's `seq`; a failed version negotiation returns the daemon's version and API versions in the error data, after which only `daemon.restart`/`stop` are accepted.
- **Events and slow readers.** Each connection has one writer: responses, then events, then one 32KB chunk of one stream in turn. Unsent events for the same record collapse to the latest, so publishing never waits. `tasks.changed` comes from `store.Watcher`, polled every 500ms.
- **Changes happen once** (`internal/daemon/requests.go`, tend task #328). Every method whose parameters have a `request_id` (and every registered `Action`) is refused without one, saved in `api_requests` before anything happens, and answered from that row ever after: a repeat gets the first result or refusal, the same id with other parameters or another method is `invalid`, and calls with one id at the same time wait for the first. A change not yet implemented answers `unsupported` and is not saved.
  - **Registering one:** `daemon.Options.Actions[method]`, not `Handlers` (which are for reads; a changing method there is refused at start). A `daemon.Action` is either `Write` or `Do` + `Check`. `Write` is for a change to the database alone: it gets `request.Tx`, a `*store.Store` bound to the transaction that also saves the request and its result, which it asserts to an interface of the writes it needs; it must write only through it and return every error. `Do` changes something outside; `Check` answers `Happened` (with the result), `DidNotHappen` (only when it neither happened nor still can) or `CannotTell`. A `*wire.Error` from either is a refusal and is saved; any other error from `Write` saves nothing, and from `Do` asks `Check`.
  - **After a crash,** the next daemon settles each pending row, oldest first, before it carries out any new change: `Happened` saves the result, `DidNotHappen` calls `Do` then, and anything else (no such action included) saves `outcome_unknown`, ending in the action's `Hint`, and never tries again. A daemon told to stop mid-`Do` leaves the row pending rather than recording a failure. A client that leaves does not cancel its change.
  - `daemon.stop` and `daemon.restart` are saved too, so a repeat sent to the successor does not stop it. Finished rows are deleted after 30 days. A client keeps one `daemonclient.NewRequestID()` across resends.
- **Streams.** A handler calls `Call.OpenStream(path, offset, done)`; the writer follows the file until `done` reports true. `run.log` follows a step's log this way. One whose bytes are not just a file gives a `daemon.Source` to `Call.OpenSource`, as `session.transcript` does.

### Holders

A holder (`internal/holder`, `tend hold <dir>`; tend tasks #322, #331) keeps one agent alive while the daemon is stopped, killed or replaced. It owns the agent's stdin and stdout and does not understand ACP. Sessions over ACP (below) are its consumer.

- **The log is the protocol.** Every line crossing either pipe is one record in one append-only log: `< line` from the agent, `> key line` from a daemon, `! {json}` once, last, saying why the session ended (`exited`, `stopped`, `disk_full`, `log_error`, `start_failed`). A daemon attaches at the offset it has applied and saves each `Record.Next` in the same transaction as what it learned. A key already logged is ignored, so resending is safe; seeing the line come back is the receipt. A line is logged before the agent gets it. The newest connection wins; half a line is dropped. A holder that has gone is read from its file, and a log with no end record ends `holder_died`.
- **Where.** `<db>.holders/<hash of device id and request_id>/` (0700, files 0600): `spec.json`, `pid.json` (pids with start times), `lock` (held for the holder's life: how one is known to live), `log`, `stderr` (the agent's, the last 1MB at most), `holder.log`, `reserve`. The socket is beside the daemon's (`h-<hash>.sock`, 0600, peer uid checked). The environment is never written to disk. A directory runs at most once: the log is created exclusively.
- **Starting.** `Manager.Start` resolves the agent to an absolute path and spawns `tend hold` with `Setsid`, in a scope `tend-hold-<db>-<hash>.scope` where there is systemd. Without it, on anything but macOS, the daemon's log gets a warning. It is idempotent per request.
- **Was it created?** `Manager.Lookup` answers `Created`, `NotCreated` or `Unknown`, for a `daemon.Action`'s `Check`. `NotCreated` removes a directory that never got a log, under its lock, so a late holder cannot run.
- **Finding them again.** The daemon calls `Manager.Recover` when it opens the database: it removes what never started and returns every holder with a log, then stops in the background what a killed holder left running (the daemon must not be slow to listen). Ended ones are returned too, to be read to the end.
- **Ending.** When the agent exits, is stopped or cannot be recorded, the holder kills everything it started (it is a child subreaper on Linux, since agents run commands in sessions of their own). A full disk cuts the half-written record off, gives up the reserve to write the reason, and sends it to a connected daemon even if it cannot be written. Cost does not grow with the log: nothing reads it whole, and it is never trimmed (#322 decision 7).
- **Deleting.** `Holder.Remove` stops the holder and deletes its directory and socket. In the daemon only `sessionhost`'s `removeHolder` calls it, which saves the log to its end first.
- **Versions.** `holder.ProtocolVersion` is sent by both ends of a connection and written in the files. Changes may only add (fields a reader ignores, record kinds it skips), and a holder serves every older daemon. `compat_test.go` and `testdata/v1` freeze protocol 1: never edit them.

### Sessions over ACP

A session started through `session.start` (tend task #332) has no terminal: the daemon speaks the Agent Client Protocol to an adapter that runs in a holder. It sits beside the tmux sessions above, which the TUI still launches; both are `agent_sessions` rows, and `agent != ''` marks this kind. The TUI shows it in the chat view (§7), never with `claude --resume` (that would be a second claude on its transcript), and the agents view's `dd` sends `session.stop`. Its conversation is saved as below. Workflow steps are these sessions too ("Workflows" above), except that the run drives them: while it is running one, a prompt, interrupt, stop or option change from anyone else is refused (`busy`), no recap is taken, and `inherit` leaves the agent's own model and mode.

- **Agents.** Claude (`claude-agent-acp`) and Codex (`codex-acp`), versions pinned in `internal/acpagent`, installed by `tend agent install` (the daemon cannot ask, so a missing adapter, Node < 22 or CLI is an `agent_unavailable` error saying what to do). Both run the user's own `claude` / `codex` (`CLAUDE_CODE_EXECUTABLE`, `CODEX_PATH`) and its login; tend stores no credential, and API keys pass through from the daemon's environment.
- **Every session** gets the task brief appended to its system prompt and the tend MCP server, whose tools need no approval (`_meta.claudeCode.options.allowedTools` for Claude, `CODEX_CONFIG` for Codex). Model and mode are sent on every start and resume, and a session whose agent does not confirm them is stopped before any prompt. The default mode is the asking one: `default` for Claude, `read-only` for Codex. The row is written once the agent returns its session id.
- **State is the log plus the database.** One driver per holder folds its log, saves what each record meant with the offset after it, and sends what is wanted: a queued prompt, an answered permission, a cancel. The line's key is its JSON-RPC id, so a daemon that takes over sends nothing twice. A session takes one prompt at a time (`busy` otherwise).
- **Permissions** are `session_permissions` rows, listed and answered through `approval.*`; the first answer wins and a later one is told it (`already_answered`).
- **Commands left running.** The client declares the adapters' `asyncTasks` capability (and `terminal_output_delta`, without which Codex then sends no output), so a command that outlives its turn is reported (`async_task_spawned`, `async_task_state_update`) and `session.stop_background` stops it (`_session/async_task/stop`). Claude also takes turns by itself when such a command finishes, reported as a task of type `turn`: the session reads `working` meanwhile and the transcript saves its text. A session with anything still running is not closed for being idle.
- **Ending.** `session.stop` stops what is still running, interrupts, asks the agent for a recap (logged on the task, and the session's label), ends the session and removes the holder. After 30 idle minutes with no approval waiting the same recap is taken and the holder removed, the session staying `idle`; the next prompt resumes it. A session never prompted has nothing to resume and is made anew. An agent that does not answer is given up on (`Config.AnswerTimeout`, `StopTimeout`, `RecapTimeout`).

### Transcripts

The conversation of a session over ACP is saved in one format for every agent (tend task #333), and is the only lasting record: the holder's log is deleted when the session ends or is closed for being idle.

- **Items.** `api.TranscriptItem`, one JSON line each: `user_message` (with `from`), `agent_text`, `thinking`, `tool_call` (`input`, and the merged ACP fields in `data`), `tool_result` (`output`; `text` holds output an agent sent in pieces, as Codex does), `plan`, `usage`, `other`. A later line with the same `id` replaces the earlier one.
- **Translating** (`transcript/fromacp`). A pure fold over the holder's records: ids are the holder's name (with a `.N` suffix when a finished name is used again) and the log offset that began the item, so a log translated twice gives the same items. The end record made up for a holder that died has no line in the log, so only the last read before the holder is removed saves it. Every message in the log, both directions, is in some item; what has no kind of its own, the handshake and tend's recap included, is `other` with the message in `data`. The one removal is the account's email and organisation from the agent's sign-in reports. The log has no times, so `at` is when the item was saved. `testdata` holds recorded Claude and Codex logs and their expected transcripts (`-update` rewrites those).
- **Saving** (`sessionhost/transcript.go`). `<db>.transcripts/<start request key>.jsonl` (0700, files 0600). The driver appends what each record completed, fsyncs, then commits the log position and the file's size in one transaction. A daemon killed in between replays the log: what is at or before the position is skipped and the file is cut back to the committed size, so nothing is lost or doubled. `removeHolder` stops a holder, reads its log to the end and saves the rest before deleting it; a log that cannot be saved is kept. A new holder waits for the session's earlier ones to be saved.
- **Following.** `session.transcript {session_id, offset}` sends committed bytes from any offset, then what is added. A message being written is sent as a whole line marked `unsaved`, with its full text so far under the id it will be saved with; it is never in the file and does not count towards the offset. The stream ends once the session has ended and all of it is sent. A follower that wants only the end starts near it (`transcript.NewConversationAt`; the cut first line is skipped). `transcript.Conversation` folds the bytes into items (saved ones in the order first saved, unsaved after them), and `daemonclient.FollowTranscript` follows with it across reconnects.
- **Deleting.** `Store.DeleteTask` deletes the files of the task's and its sub-tasks' sessions, with or without a daemon, and the daemon sweeps files no session has.
- **The format only adds**, as the API does: `TranscriptItem` is in `openrpc.json` and its released copies, and `transcript/testdata` keeps a sample of what was written (`format1.jsonl`, and one per release in `released/`) that must still open.

## 9. Jira integration

Pasting a Jira issue URL (a `/browse/KEY` link or a board URL with `selectedIssue=KEY`) into `tend add` expands it to `KEY: <issue summary>` via one GET to the Jira REST API, bounded by a short timeout. Credentials (site, email, API token) are collected once via `tend auth jira login` and stored in the OS keychain (`internal/jira/keyring.go`) — never in a config file. Any failure — no credentials, network error, timeout — degrades to capturing the bare key or URL; capture must never block on this.

## 10. Conventions (Go)

- **`Store` wraps sqlc.** sqlc generates a `Queries` struct; `store.Store` wraps it, returning `task.Task`/`task.Session`/etc. values and owning transactions. Consumers (`tui`, `cli`, `mcpserver`) depend on a small `Store` *interface* they declare ("accept interfaces, return structs"), keeping SQL from leaking upward.
- **Errors are values, wrapped with `%w`:** `fmt.Errorf("loading task %d: %w", id, err)`. Match with `errors.Is`/`errors.As`. Handle errors at the boundaries (a Cobra command, a Bubble Tea Cmd), not deep in `store`/`agent`/`jira`.
- **Thread `context.Context`** as the first argument of every `store` method.
- **`Update` is pure; side effects are `Cmd`s** (see §3).
- **Generated code is never hand-edited.** Regenerate with `sqlc generate` / `make generate`.
- **Degrade quietly at every I/O edge.** A missing `claude`/`tmux` binary, a failed Jira lookup, an unparseable hook payload — none of these should error loudly into the user's face when a quieter fallback exists. Reserve hard failures for things the user must act on.
- **Tests:** standard-library `testing`, table-driven. Concentrate coverage on `task` (rules), `store` (against a temp SQLite file), and `agent` (argv/parsing logic, with real-binary integration tests where practical). Verify the TUI mostly by using it.

## 11. Versioning & releases

Fully automated; no manual tagging. The flow:

1. **Commit** to `main` using Conventional Commits (§0.1).
2. **release-please** (`.github/workflows/release.yml`) maintains an open `chore(main): release X.Y.Z` PR with the generated `CHANGELOG.md` and version bump. It owns the changelog and the GitHub release notes — don't touch them by hand.
   The same workflow then copies `main`'s `internal/api/openrpc.json` to `internal/api/released/vX.Y.Z.json` on that PR's branch (`.github/scripts/store-api-schema.sh`), so each release stores its API schema with no manual step.
3. **Merge that PR** to cut a release: release-please creates the `vX.Y.Z` tag and GitHub release, and **GoReleaser** (gated on `release_created` in the same workflow) cross-compiles static binaries (darwin/linux × amd64/arm64, `CGO_ENABLED=0`) and attaches the archives + `checksums.txt`.

**Versioning rules** (pre-1.0, set in `release-please-config.json`): `feat` → minor, `fix` → patch, breaking → minor.

**Version reporting:** `internal/version` exposes `String()`, ldflags-stamped in release builds, falling back to `runtime/debug` build info otherwise. Surfaced via `tend version` and `tend --version`.

**Local checks:** `make release-check` (validates `.goreleaser.yaml`) and `make snapshot` (builds artifacts into `dist/` without tagging or publishing).
