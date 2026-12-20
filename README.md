# tether

A chat bridge for coding agents. It connects a Lark or Feishu bot to Claude Code, so a message in a chat becomes a turn in an agent session and the answer comes back as a card.

It keeps one agent process running per conversation. A second message goes to a process that is already warm, so nothing is started and no history is reloaded. The bridge itself adds about 0.1 ms to a message.

## What it does

- One session per chat, and per thread in a chat with threads. A message sent while a run is going reaches the agent in the same run.
- The message gets a reaction when it arrives. The reply card appears with the agent's first output and fills in as the agent works, with a Stop button while it runs. Each chat or thread chooses what it shows: the tool calls, the reasoning, a footer with the time and tokens used, and whether Lark types the answer out. The list of chats shows the start of the answer.
- When the agent needs permission for a tool call, the person it is working for gets Allow and Deny buttons in the chat.
- The agent can schedule jobs for itself: a reminder, a follow-up or a recurring check.
- A signed HTTP request to a webhook starts a run in a chat.
- Access lists say who the bot answers. On Linux with bubblewrap, each sender can have private paths, so a sender's agent sees only that sender's logins.
- Idle processes are closed and resumed on the next message. A run whose process dies is reported, and `[run]` can set time limits that stop a stuck one. A message or webhook request that arrives during a restart is answered after it.
- Images, files, audio and video sent to the bot are saved for the agent to open. A message that replies to another, or forwards others, reaches the agent with what it refers to, and with who sent it and in which chat.
- The agent can post a file or an image from disk in the chat.
- A long answer continues across several cards. While it is being written, its card shows the latest card's worth.
- It works with a Claude subscription login or `ANTHROPIC_API_KEY`, because it runs the `claude` command as you would.

## Install

You need Go 1.26 or later and the `claude` command, signed in.

```sh
go install github.com/tusharmurali/tether/cmd/tether@latest
```

## Set up

1. Create a bot app in the Lark or Feishu developer console. Give it the bot feature, permission to read and send messages, to upload images and files and to create and update cards, and subscribe it to the message received event and the card action callback over the long connection.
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

To run it as a service on Linux, copy the `tether` binary to `/usr/local/bin/` and `systemd/tether@.service` to `/etc/systemd/system/`, and enable it for the user that owns the config: `systemctl enable --now tether@bot`. `systemctl reload` rereads the config file without stopping any run. A stop waits for running turns to finish, for as long as `run.drain`. The unit gives it 330 seconds (`TimeoutStopSec`), which fits the default drain of 5 minutes: raise both together. To cap memory, set `MemoryMax` on the unit: an agent that outgrows it is killed alone.

## In a chat

| Command | What it does |
|---|---|
| `/new` | Start a new session |
| `/stop` | Stop the running turn |
| `/status` | Show the session and what is running |
| `/jobs` | List jobs; `/jobs pause 3`, `/jobs resume 3`, `/jobs cancel 3` |
| `/set` | Show or change a setting for this chat or thread: `/set steps collapsed`, `/set footer default`, `/set respond always` |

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
steps = "collapsed"        # the tool calls: collapsed (closed when the run ends), open, off
inputs = "off"             # what the agent passed each tool call: off, on
outputs = "errors"         # what each tool call returned: errors (only the failed ones), on, off
narration = "answer"       # what is written before a tool call: answer, steps (listed with them)
reasoning = "off"          # the reasoning: off, collapsed, open
footer = "off"             # time and tokens used: off, on
streaming = "on"           # Lark types the answer out: on, off
stop = "button"            # a Stop button on a running reply: button, off
priority = "next"          # a message during a run: now, next, later
ack = "Typing"             # reaction on a message while it is answered; "" for none
update_interval = "300ms"  # least time between card updates
reach = []                 # other chats the agent may read and post in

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

[http]
listen = "127.0.0.1:8787"  # for webhooks; off unless set

[webhook.ci]               # POST /webhook/ci
chat = "ops"
secret_file = "~/.config/tether/ci-secret"
prompt = "CI sent this event:"
fresh = false              # true: its runs keep a session of their own, apart from the chat's
```

A webhook request is signed the way GitHub signs its own: the header `X-Hub-Signature-256: sha256=<hex>` holds the HMAC-SHA256 of the body under the secret. A request with GitHub's `X-GitHub-Delivery` header runs once, however many times it is delivered.

A job's prompt reaches Claude Code declared as a scheduled run, and a webhook's as text that nobody typed, so the agent knows that no one in the chat wrote it.

## How a reply looks

The settings `respond`, `bots`, `steps`, `inputs`, `outputs`, `narration`, `reasoning`, `footer`, `streaming` and `stop` can be set for every chat in `[chat]`, for one chat in `[chats.<id>]`, and from a chat or a thread with `/set`.

The answer is all that the agent writes. With `narration = "steps"` the answer is what it writes after its last tool call: what it wrote before a call is shown while that call runs, and is then listed with the steps.

The steps are in a bordered panel with a small grey title that counts them and, when the run ends, says how long the tool calls took. Each tool call is a bold line that says how long it ran and whether it is running, succeeded or failed. A line holds 80 characters, and a long run lists its latest 10 tool calls. They list each tool call by what the agent says it is for, when the call says, and otherwise by the tool's name. With `inputs = "on"` a grey line under each shows the tool's name and the start of what the agent passed it, as the agent wrote it: a command, a path, the text of a file. A call that failed shows what it returned under it, cut to 500 characters, with JSON set out. With `outputs = "on"` every call does, and with `outputs = "off"` none does. Everyone in the chat can read it.

The footer shows the tokens Claude Code reports for the turn. It reports a subagent's tokens only in a total for the whole session, so the footer leaves them out.

`reasoning` shows what the agent reports of its reasoning, in a panel under the steps. Claude Code reports it only when its own settings have `"showThinkingSummaries": true`, and some models report none.

## Permission to use a tool

The agent's permission mode and rules are Claude Code's own: set them in `agent.args` and in Claude Code's settings. When they call for a prompt, the bridge asks in the chat, under the message the agent is answering, and shows the tool and its input. Only the sender of that message can answer; anyone else who presses is told so. A question still open when the run ends is closed as not answered, and a run that a job or a webhook started is refused, since nobody is there to answer.

Claude Code's tool for asking the user a question (`AskUserQuestion`) is turned off, since the chat cannot answer one. The agent asks in its answer instead.

## How the agent uses the bridge

The bridge gives each agent process an MCP server with these tools, limited to that process's own conversation and the chats `chat.reach` lists:

| Tool | Offered when |
|---|---|
| `schedule_job`, `list_jobs`, `change_job` | always |
| `read_messages` (the chat's or thread's latest messages, or those of a chat `chat.reach` lists) | always |
| `send_file` (a file or an image from disk, posted where the answer goes; not one under a path in `agent.private`) | always |
| `stay_quiet` (a job's or webhook's run posts nothing) | always |
| `send_message` | `chat.reach` lists a chat |

## What is not documented

The bridge depends on these behaviours of Claude Code and Lark that their documentation does not state. All but the last were seen to work in December 2026, on Claude Code 2.1.352.

- Claude Code reports its reasoning in a headless run when `showThinkingSummaries` is set. Its documentation describes the setting for interactive sessions.
- Claude Code stops a turn when it reads `{"type":"control_request","request":{"subtype":"interrupt"}}` on its input. The Agent SDK sends this line; the command line's documentation does not describe it.
- Claude Code takes an input message without `parent_tool_use_id`, which the documented message type lists as required.
- Claude Code calls the permission prompt tool with the fields `tool_name` and `input`.
- Lark takes a card of 2,250 lines and refuses one of 2,500. The bridge keeps an answer to 1,000 lines a card.
- Lark takes an `.opus` or `.mp4` upload in a file message. Its documentation pairs those uploads with audio and video messages, and the bridge has not been tried with one.

## Limits

- Lark and Feishu only, and Claude Code only. Both sit behind small interfaces.
- Two messages sent within the same instant may reach the agent in either order. Lark's long connection does not promise an order.
- `agent.private` needs Linux and bubblewrap.
- Lark reads its own tags in an answer, such as `<a>`, `<font>` and `<at>`. One written outside code is not shown, and an unclosed one can hide the text after it. Text in backticks or in a code block is shown as written.
- Lark refuses a card for some Markdown: an image given by its URL, or more than five tables in one message. A finished answer it refuses is shown as plain text, as the agent wrote it. To show an image, the agent posts the file.

## Development

```sh
gofmt -l .
go vet ./...
staticcheck ./...
go test -race ./...
go test -bench WarmMessage ./internal/session
```

## License

[MIT](LICENSE)
