# Claude Code subscription backend

Amplio can run the official Claude Code CLI using the Claude account already
signed in on the server's machine. This is a local execution backend: Claude
Code owns its tools, conversation, and compaction; Amplio owns the run list,
scheduling, user messages, coordination, and persisted exchange checkpoints.
Existing API-backed models continue to use Amplio's original event loop.

## Setup

Install Claude Code and sign in through its own authentication flow:

```bash
claude auth login
claude auth status
```

Use this configuration in `~/.amplio/config.toml` (or your selected data directory):

```toml
system_llm_hq = "claude-code:claude-opus-5-5"
system_llm_fast = "claude-code:claude-opus-5-5"

[run]
llms = ["claude-code:claude-opus-5-5"]
```

Then build and start Amplio:

```bash
make build LOCAL_EMBED=0
./amplio serve
```

The same model works with `headless` and `client submit`. Select it in the
new-run model picker for either autonomous tasks or interactive chat. You can
mix `claude-code:` and existing API providers in the menu. Start a new run when
switching execution backends; existing sessions retain their original backend.

The example uses Opus 5.5 for all model jobs. You may choose another model your
plan supports for the fast tier. Background summaries, titles, and reports
consume subscription usage too. Background CLI calls are limited to two at a time
across system providers; queued calls can be cancelled. Embeddings remain local by default; a build
without the embedding table uses keyword recall. No API embedding key is needed.

## CLI options and permissions

The provider accepts these client arguments:

| Argument | Default | Meaning |
|---|---|---|
| `bin` | `claude` on PATH | Path to the installed Claude Code executable |
| `permission_mode` | `acceptEdits` | CLI permission mode: `default`, `acceptEdits`, `auto`, or `dontAsk` |
| `allowed_tools` | `Bash,Read,Edit,Write,Glob,Grep` | Claude Code tools approved for unattended execution |

For example:

```toml
[run]
llms = ["claude-code{bin=/path/to/claude&permission_mode=acceptEdits&allowed_tools=Read,Glob,Grep}:claude-opus-5-5"]
```

Amplio's MCP tools are also allowed. The default shell access matches Amplio's
existing unsandboxed tool model; choose permission rules appropriate to the
workspace. Tool permission denials surface as a failed exchange, rather than
being reported as successful completion. Other CLI settings, hooks, skills,
and project instructions apply to native sessions as configured in Claude Code.

The child process strips inherited API-key/auth-header and cloud-provider
routing environment variables so they do not silently override subscription
login. Claude Code still owns its authentication configuration: confirm the
billing source with `claude auth status`, especially if you configured an
`apiKeyHelper` or gateway. Amplio never reads or stores Claude credentials and
does not modify the Claude binary. It does not use `--bare`, which disables
subscription authentication.

## Coordination and live activity

Each native session gets a loopback MCP endpoint with a unique temporary bearer
token. It exposes Amplio's spawning, messaging, waiting, cancellation,
inspection, and recall tools. The endpoint closes when the session exits.

Agents can use `mcp__amplio__spawn_agent` to create independently managed Amplio
sessions, including linked workspaces and other configured models. Claude
Code's own subagents are still available, but remain inside its native session
rather than appearing as separate Amplio sessions.

Text streams into chat. Intermediate native tool calls are displayed in chat
and stored as `claude_code_activity` records in the trajectory. These records
are observations, not instructions for Amplio to execute again. One Amplio
step represents an entire CLI exchange, which may contain several native turns.

## Persistence and recovery

Amplio persists a native session UUID before starting the CLI, then uses
`--session-id` for the first exchange and `--resume` for follow-ups. Inputs
arriving while the CLI is running are queued for the next exchange. Keep the
Claude Code session files on the same machine and under the same OS account;
backing up Amplio's SQLite database alone does not back up native conversations.

A result is committed with an exchange ID before its pending checkpoint is
cleared. Recovery recognizes an already-committed result without executing it
again. An interrupted exchange resumes the native conversation with an explicit
instruction to inspect work and continue, rather than resubmitting the original
task. Amplio does not promise exactly-once external side effects. If the CLI
never created its session, or its transcript was deleted, resume fails visibly;
it does not silently start the task again in a fresh conversation.

Cancellation terminates the CLI process group on Unix, including ordinary child
processes. Graceful server shutdown preserves the checkpoint. After a hard
process or machine crash, check for surviving external processes before
resuming; detached jobs may outlive their launcher.

Subscription quota/authentication errors stop the exchange and preserve its
checkpoint. After resolving the error or waiting for quota to reset, use
Amplio's restart/resume operation. There is no automatic retry loop that could
repeat side effects or consume more quota. Parallel sessions share your plan's
limits.

## System workers and limitations

For summaries, titles, and report investigations, `claude-code:` also implements
Amplio's ordinary model interface. These calls use temporary working directories,
disable native tools, hooks, project settings, and MCP, and request structured
output. Amplio executes any declared report-tool decisions through its existing
worker loop. These workers do not create resumable Claude conversations.

Native sessions currently do not support Amplio's independent **conclusion
verification** handshake. Verification requests are rejected explicitly. API
sessions retain their existing verification behavior; a verifier using a
`claude-code:` system provider uses the ordinary structured-decision path.

Native context compaction is controlled by Claude Code. Amplio's original
per-model-turn crash guarantees apply only to API-backed sessions. CLI output
limits and model parameters are controlled by Claude Code; API-style query
arguments on a `claude-code:` spec are rejected.

## Tests

Offline tests use a fake CLI and cover streaming, cancellation, malformed output,
permission/quota errors, MCP authentication, queued messages, and recovery.
To explicitly test the installed, logged-in CLI with Opus 5.5:

```bash
AMPLIO_CLAUDE_CODE_INTEGRATION=1 go test -tags=integration \
  ./internal/llm/claudecode ./internal/agent/claudecode \
  -run TestLiveOpus55 -v -count=1
```

This makes real requests and consumes plan usage. It checks a system worker,
a native MCP call, and a resumed conversation.
