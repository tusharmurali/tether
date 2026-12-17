# tether

A chat bridge for coding agents. It connects a Lark or Feishu bot to Claude Code, so a message in a chat becomes a turn in an agent session and the answer comes back as a card.

It keeps one agent process running per conversation. A second message goes to a process that is already warm, so nothing is started and no history is reloaded. The bridge itself adds about 0.1 ms to a message.

## What it does

- One session per chat, and per thread in a chat with threads. A message sent while a run is going reaches the agent in the same run.
- The reply card appears when the message arrives and fills in as the agent works, with a Stop button while it runs. Each chat or thread chooses what it shows: the tool calls, the reasoning, a footer with the time and tokens used, and whether Lark types the answer out.
- A chat can instead use Lark's own display of an agent at work, followed by a card with the answer.
- The agent can schedule jobs for itself: a reminder, a follow-up or a recurring check. You can also set jobs in the config file, with a gate command so the agent wakes only when a check fails.
- A signed HTTP request to a webhook starts a run in a chat.
- Each conversation can get its own git worktree of a repository, prepared ahead of time, so a code task starts with dependencies installed.
- Access lists say who the bot answers. On Linux with bubblewrap, each sender can have private paths, so a sender's agent sees only that sender's logins.
- Idle processes are closed and resumed on the next message. Stuck and dead runs are stopped and reported. Messages survive a restart.
- Images, files, audio and video sent to the bot are saved for the agent to open. A message that replies to another, or forwards others, reaches the agent with what it refers to, and with who sent it and in which chat.
- A long answer continues across several cards.
- It works with a Claude subscription login or `ANTHROPIC_API_KEY`, because it runs the `claude` command as you would.

## Install

You need Go 1.26 or later and the `claude` command, signed in.

```sh
go install github.com/tusharmurali/tether/cmd/tether@latest
```

## Set up

1. Create a bot app in the Lark or Feishu developer console. Give it the bot feature, permission to read and send messages, and subscribe it to the message received event and the card action callback over the long connection.
2. Save its app secret in a file only you can read.
3. Write `~/.config/tether/config.toml`:

```toml
[lark]
app_id = "cli_xxx"
app_secret_file = "~/.config/tether/secret"

[agent]
dir = "~/work"
```

4. Check it, then run it:

```sh
tether doctor
tether run
```

A run that a job or webhook starts posts once, when it ends, so a chat is not pinged for work in progress.

To run it as a service on Linux, copy `systemd/tether@.service` to `/etc/systemd/system/` and enable it for the user that owns the config: `systemctl enable --now tether@bot`. `systemctl reload` rereads the config file without stopping any run. A stop waits for running turns to finish. To cap memory, set `MemoryMax` on the unit: an agent that outgrows it is killed alone.

## In a chat

| Command | What it does |
|---|---|
| `/new` | Start a new session |
| `/stop` | Stop the running turn |
| `/status` | Show the session and what is running |
| `/jobs` | List jobs; `/jobs pause 3`, `/jobs resume 3`, `/jobs cancel 3` |
| `/set` | Show or change a setting for this chat or thread: `/set steps collapsed`, `/set footer default` |

Anything else that starts with `/` goes to the agent, so its own commands such as `/compact` work.

## Configuration

Every setting has a default. Only `[lark]` is required. Durations are written like `"30m"`.

```toml
state = "~/.local/state/tether"   # database and lock file
timezone = "Australia/Sydney"     # for job times; the system's by default

[lark]
app_id = "cli_xxx"
app_secret_file = "~/.config/tether/secret"
domain = "https://open.larksuite.com"   # Feishu by default

[agent]
command = "claude"
args = []                  # extra arguments, such as a permission mode
dir = "~"                  # where the agent works
private = []               # paths each sender gets a copy of their own of

[chat]
respond = "mention"        # in groups: mention, always, never
bots = "ignore"            # other bots' messages: ignore, mention
style = "card"             # card, or agent: Lark's display of an agent at work
steps = "open"             # the tool calls: open, collapsed, off
reasoning = "off"          # the reasoning: off, collapsed, open
footer = "off"             # time and tokens used: off, on
streaming = "off"          # Lark types the answer out: off, on
priority = "next"          # a message during a run: now, next, later
ack = "OnIt"               # reaction added on receipt; "" for none
update_interval = "300ms"  # least time between card updates
send_to = []               # other chats the agent may post in

[chats.oc_xxx]             # one chat's own settings
name = "ops"
respond = "always"

[access]
talk = []                  # sender IDs the bot answers; empty for everyone
operate = []               # who may use /new, /stop, /jobs and /set

[session]
idle = "30m"               # an idle process is closed after this
max_warm = 8               # most idle processes kept
rotate = "0"               # a conversation quiet this long starts a fresh session

[run]
timeout = "0"              # longest a run may take
idle_timeout = "0"         # longest a run may go without output
drain = "5m"               # time running turns get when the bridge stops

[job.report]
chat = "ops"
schedule = "cron 0 9 * * 1-5"   # or "every 2h"
prompt = "Write the daily report."
fresh = true               # each run starts without the chat's history
gate = ""                  # shell command; the agent runs only if it fails

[http]
listen = "127.0.0.1:8787"  # for webhooks; off unless set

[webhook.ci]               # POST /webhook/ci
chat = "ops"
secret_file = "~/.config/tether/ci-secret"
prompt = "CI sent this event:"

[repo.app]
path = "~/src/app"
base = "origin/HEAD"
prepare = "npm ci"         # run in each new worktree
spare = 1                  # worktrees kept ready ahead of need

[worktrees]
dir = ""                   # inside state by default
keep = "72h"               # removed this long after last use, unless it has uncommitted changes
min_free_gb = 0            # no spare is made below this much free disk

[hook]
message = ""               # shell commands; the event arrives as one line of JSON on stdin
run_start = ""
run_end = ""
```

A webhook request is signed the way GitHub signs its own: the header `X-Hub-Signature-256: sha256=<hex>` holds the HMAC-SHA256 of the body under the secret. A request that repeats an `X-GitHub-Delivery` value is run once.

## How a reply looks

The settings `style`, `steps`, `reasoning`, `footer` and `streaming` can be set for every chat in `[chat]`, for one chat in `[chats.<id>]`, and from a chat or a thread with `/set`.

| Setting | What to know |
|---|---|
| `style = "agent"` | Lark shows the run as it shows its own agents, and a card with the answer follows. It has no Stop button; `/stop` works. If Lark refuses, the reply is a card. |
| `streaming = "on"` | Lark does not report a button pressed on a card that is streaming, so the card has no Stop button; `/stop` works. |
| `reasoning` | Shows what the agent reports of its reasoning. Some models report none. |

## How the agent uses the bridge

The bridge gives each agent process an MCP server with these tools, limited to that process's own conversation:

| Tool | Offered when |
|---|---|
| `schedule_job`, `list_jobs`, `change_job` | always |
| `read_messages` (the chat's or thread's latest messages) | always |
| `stay_quiet` (a job's or webhook's run posts nothing) | always |
| `send_message` | `chat.send_to` lists a chat |
| `get_worktree` | a `[repo.*]` is set |

## Limits

- Lark and Feishu only, and Claude Code only. Both sit behind small interfaces.
- Two messages sent within the same instant may reach the agent in either order. Lark's long connection does not promise an order.
- `agent.private` needs Linux and bubblewrap.

## Development

```sh
go vet ./...
go test -race ./...
go test -bench WarmMessage ./internal/session
```

## License

[MIT](LICENSE)
