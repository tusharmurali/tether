# tether

A chat bridge for coding agents. It connects a Lark or Feishu bot to Claude Code, so a message in a chat becomes a turn in an agent session and the answer comes back as a card.

It keeps one agent process running per conversation. A second message goes to a process that is already warm, so nothing is started and no history is reloaded. The bridge itself adds about 0.1 ms to a message.

## What it does

- One session per chat, and per thread in a chat with threads. A message sent while a run is going reaches the agent in the same run.
- The message gets a reaction when it arrives, and another once it is answered, which is how its sender hears that the answer is there. The reply card appears when the message arrives too, while what the message refers to is looked up, and fills in as the agent works; `/stop` stops it. Each chat or thread chooses what it shows: the tool calls, a footer with the time and tokens used, a Stop button, and whether Lark types the answer out. The list of chats shows the end of the answer.
- When the agent needs permission for a tool call, the person it is working for gets Allow and Deny buttons in the chat.
- The agent can schedule jobs for itself: a reminder, a follow-up or a recurring check.
- Access lists say who the bot answers. On Linux with bubblewrap, each sender can have private paths, so a sender's agent sees only that sender's logins.
- Idle processes are closed and resumed on the next message. A run whose process dies is reported, and `[run]` can set time limits that stop a stuck one. A message that arrives during a restart is answered after it.
- Images, files, audio and video sent to the bot are saved for the agent to open. A message that replies to another, or forwards others, reaches the agent with what it refers to, and with who sent it and in which chat. A forwarded message that is replied to, or read with `read_messages`, is shown as the messages it carries. What the forwarded messages attach is saved with them. A card is shown as its text. A message replied to is quoted once in a session, since every message in a thread replies to its first. Every message says when it was sent. An agent whose session starts in a thread is shown the thread's latest 20 messages from before. A picture, attached or on the message replied to, is in the message the agent reads; other files are for it to open.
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

A run that a job starts posts once, when it ends, so a chat is not pinged for work in progress. So does a run that answers another bot's message that does not mention the bot, which `bots = "always"` allows: nobody asked for either, and the agent can have either post nothing.

To run it as a service on Linux, copy the `tether` binary to `/usr/local/bin/` and `systemd/tether@.service` to `/etc/systemd/system/`, and enable it for the user that owns the config: `systemctl enable --now tether@bot`. `systemctl reload` rereads the config file without stopping any run. A stop waits for running turns to finish, for as long as `run.drain`. The unit gives it 330 seconds (`TimeoutStopSec`), which fits the default drain of 5 minutes: raise both together. To cap memory, set `MemoryMax` on the unit: an agent that outgrows it is killed alone.

The log has a `turn` line for each turn, which says where the time went: `delivery` is how long Lark took to bring the message, `held` how long the bridge kept it before the agent had it, `cold` whether a process was started for it, `first` how long the agent took to its first output, and `total` the whole turn. A `card posted` line says how long Lark took to make the reply's card (`create`) and to post it (`send`), and a `card finished` line how long it took to show the finished reply.

## In a chat

| Command | What it does |
|---|---|
| `/new` | Start a new session |
| `/stop` | Stop the running turn |
| `/status` | Show the session and what is running |
| `/help` | List these commands |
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

[lark.icons]               # images shown in place of Lark's icons on a reply's steps; each is a path
done = ""                  # a tool call that returned
running = ""               # one that has not yet, and the line that says the agent is thinking
failed = ""                # one that failed

[agent]
command = "claude"
args = []                  # extra arguments, such as a permission mode
dir = "~"                  # where the agent works
private = []               # paths each sender gets a copy of their own of

[chat]
respond = "mention"        # in groups: mention, always, never
bots = "ignore"            # other bots' messages: ignore, mention, always
steps = "collapsed"        # the tool calls: collapsed (closed when the run ends), open, off
thinking = "off"           # what the agent says it thought, among the steps: off, on
inputs = "off"             # what the agent passed each tool call: off, on
footer = "off"             # time and tokens used: off, on
streaming = "on"           # Lark types the answer out: on, off
stop = "off"               # a Stop button on a running reply: button, off
priority = "next"          # a message during a run: now, next, later
ack = "Typing"             # reaction on a message while it is answered; "" for none
done = "DONE"              # reaction on a message once it is answered, which tells its sender; "" for none
update_interval = "100ms"  # least time between card updates

[chats.oc_xxx]             # one chat's own settings
respond = "always"

[access]
talk = []                  # sender IDs the bot answers; empty for everyone
operate = []               # who may use /new, /stop, /jobs and /set

[session]
idle = "30m"               # an idle process is closed after this
max_warm = 8               # most idle processes kept

[run]
timeout = "0"              # longest a run may take
idle_timeout = "0"         # longest a run may go without output
drain = "5m"               # time running turns get when the bridge stops
```

A job's prompt reaches Claude Code declared as a scheduled run, so the agent knows that no one in the chat wrote it.

## How a reply looks

The settings `respond`, `bots`, `steps`, `thinking`, `inputs`, `footer`, `streaming` and `stop` can be set for every chat in `[chat]`, for one chat in `[chats.<id>]`, and from a chat or a thread with `/set`.

A finished reply is the steps the agent took, and then its answer. The answer is what the agent wrote after its last tool call, which is what Claude Code gives as the run's result. The steps are the tool calls before that and what the agent wrote between them, in the order they happened. Until a run ends, nothing says which of what the agent writes is its answer, so a running reply shows what the agent writes and the tool calls it makes in the order they happened: text, then the calls made after it as one group of steps, then more text. Nothing a running reply shows moves.

Steps are under a small grey line that counts the tool calls, `3 tool calls`, and opens over them. In a running reply the latest group is open, and closes when the agent writes again; a reader who closes one keeps it closed. A finished reply has all its steps under one line, closed, and what the agent wrote between its tool calls is a line among them, in their small type. Each tool call is a line with the tool's name and what the agent says the call is for, where Claude Code has it say: `Bash: List the files`, `Read`. An icon before the line says how the call went: a green tick once it has returned, a loading mark while it runs, and a red cross if it failed or the run ended on it. `[lark.icons]` names images of your own to show in their place; the bridge gives them to Lark when it starts. Every call is listed. Steps too many for one card carry on in the next. Everyone in the chat can read the steps; with `inputs = "on"` a line is the tool's name and what the agent passed it, as Claude Code reports it, cut to 80 characters: `Bash {"command":"ls"}`.

A running reply says the agent is thinking from when it has the message until it writes or calls a tool, and again once its tool calls have returned, as the last line of the reply.

With `thinking` on, what the agent says it thought is a line among the steps, where it happened, in their small type; steps with no tool call are under `Thinking`. Claude Code reports a summary of its thinking only where its own setting `showThinkingSummaries` is on, and nothing otherwise.

A reply's line in the list of chats is the end of the answer, what the agent wrote after its last tool call, without its Markdown marks. A card is as wide as the chat.

The footer shows the tokens Claude Code reports for the turn. It reports a subagent's tokens only in a total for the whole session, so the footer leaves them out.

## Permission to use a tool

The agent's permission mode and rules are Claude Code's own: set them in `agent.args` and in Claude Code's settings. When they call for a prompt, the bridge asks in the chat, under the message the agent is answering, and shows the tool and its input. Only the sender of that message can answer; anyone else who presses is told so. A question still open when the run ends is closed as not answered, and a run nobody asked for is refused, since nobody is there to answer.

Claude Code's tool for asking the user a question (`AskUserQuestion`) is turned off, since the chat cannot answer one. The agent asks in its answer instead.

## How the agent uses the bridge

The bridge gives each agent process an MCP server with these tools, limited to that process's own conversation:

| Tool | What it does |
|---|---|
| `schedule_job`, `list_jobs`, `change_job` | Set, list, pause, resume and cancel jobs |
| `read_messages` | Read the chat's or thread's latest messages |
| `send_file` | Post a file or an image from disk where the answer goes; not one under a path in `agent.private` |
| `stay_quiet` | Have a run nobody asked for post nothing |

## What is not documented

The bridge depends on these behaviours of Claude Code and Lark that their documentation does not state. They were seen to work in December 2026, on Claude Code 2.1.352.

- Claude Code stops a turn when it reads `{"type":"control_request","request":{"subtype":"interrupt"}}` on its input. The Agent SDK sends this line; the command line's documentation does not describe it.
- Claude Code puts an environment variable into a header of the `--mcp-config` argument. Its documentation describes this for `.mcp.json` files.
- Claude Code calls the permission prompt tool with the fields `tool_name` and `input`.
- With its setting `showThinkingSummaries` on, Claude Code gives a summary of its thinking in the output of a run started from the command line. Its documentation describes the setting for interactive sessions.
- Lark takes a card of 2,250 lines and refuses one of 2,500. The bridge keeps an answer to 1,000 lines a card.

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
