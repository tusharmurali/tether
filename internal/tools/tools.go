// Package tools gives a running agent the bridge's tools, as an MCP server
// over HTTP. Each agent process is handed a token of its own, which says
// which conversation it is working for.
package tools

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Backend does what the tools ask. token is the caller's; each method
// returns text for the agent.
type Backend interface {
	// Offers says what the tools can reach: the time zone schedules are read
	// in, the chats an agent may read and post in besides its own, and the
	// repositories it may get a
	// worktree of.
	Offers() (zone string, chats, repos []string)
	AddJob(token, schedule, prompt string, fresh bool) (string, error)
	ListJobs(token string) (string, error)
	ChangeJob(token, verb string, id int64) (string, error)
	Send(ctx context.Context, token, chat, text string) (string, error)
	Worktree(ctx context.Context, token, repo string) (string, error)
	History(ctx context.Context, token, chat string, count int) (string, error)
	Quiet(token string) (string, error)
}

// Handler serves the tools.
func Handler(b Backend) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		return server(b, token)
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}

type none struct{}

// result turns a backend's answer into a tool's. An error is told to the
// agent as the tool's failure.
func result(text string, err error) (*mcp.CallToolResult, any, error) {
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil, nil
}

func server(b Backend, token string) *mcp.Server {
	zone, chats, repos := b.Offers()
	s := mcp.NewServer(&mcp.Implementation{Name: "tether"}, nil)

	type schedule struct {
		Schedule string `json:"schedule" jsonschema:"when to run: 'in 10m' (once, that far from now), 'at 2026-01-31 09:00' (once), 'every 2h' (repeatedly) or 'cron 0 9 * * 1-5' (a five-field cron expression)"`
		Prompt   string `json:"prompt" jsonschema:"what you will be told when the job is due; write it so that it makes sense on its own"`
		Fresh    bool   `json:"fresh,omitempty" jsonschema:"run each time in a new session that does not see or add to this conversation's history; prefer it for repeating jobs"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name: "schedule_job",
		Description: fmt.Sprintf("Do something later or on a schedule: a reminder, a follow-up, a recurring check. "+
			"When the job is due you are run again with its prompt and your answer is posted in this chat. "+
			"Use this instead of waiting or sleeping. Times without a zone are in %s.", zone),
	}, func(_ context.Context, _ *mcp.CallToolRequest, in schedule) (*mcp.CallToolResult, any, error) {
		return result(b.AddJob(token, in.Schedule, in.Prompt, in.Fresh))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_jobs",
		Description: "List this conversation's scheduled jobs, with their numbers.",
	}, func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, any, error) {
		return result(b.ListJobs(token))
	})
	type change struct {
		ID     int64  `json:"id" jsonschema:"the job's number"`
		Action string `json:"action" jsonschema:"pause, resume or cancel"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name:        "change_job",
		Description: "Pause, resume or cancel one of this conversation's scheduled jobs.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in change) (*mcp.CallToolResult, any, error) {
		return result(b.ChangeJob(token, in.Action, in.ID))
	})
	others := ""
	if len(chats) > 0 {
		others = " The other chats you may read and post in: " + strings.Join(chats, ", ") + "."
	}
	type history struct {
		Chat  string `json:"chat,omitempty" jsonschema:"another chat to read; this one if left out"`
		Count int    `json:"count,omitempty" jsonschema:"how many of the latest messages to read, up to 50; 20 if left out"`
	}
	mcp.AddTool(s, &mcp.Tool{
		Name: "read_messages",
		Description: "Read the latest messages of this chat, or of this thread if you are in one, including ones not addressed to you. " +
			"Use it when a message refers to something said earlier that you have not seen." + others,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in history) (*mcp.CallToolResult, any, error) {
		if in.Count == 0 {
			in.Count = 20
		}
		return result(b.History(ctx, token, in.Chat, in.Count))
	})
	mcp.AddTool(s, &mcp.Tool{
		Name: "stay_quiet",
		Description: "Post nothing for this run. Only for a run that a job or an outside event started: " +
			"call it when the run found nothing worth telling the chat.",
	}, func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, any, error) {
		return result(b.Quiet(token))
	})
	if len(chats) > 0 {
		type message struct {
			Chat string `json:"chat" jsonschema:"the chat to post in"`
			Text string `json:"text" jsonschema:"the message, in Markdown"`
		}
		mcp.AddTool(s, &mcp.Tool{
			Name:        "send_message",
			Description: "Post a message in another chat. Your answer is always posted in this chat by itself." + others,
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in message) (*mcp.CallToolResult, any, error) {
			return result(b.Send(ctx, token, in.Chat, in.Text))
		})
	}
	if len(repos) > 0 {
		type checkout struct {
			Repo string `json:"repo" jsonschema:"the repository's name"`
		}
		mcp.AddTool(s, &mcp.Tool{
			Name: "get_worktree",
			Description: "Get the folder to work on a repository in. Call this before any work on one of these repositories, " +
				"instead of looking for it on disk: " + strings.Join(repos, ", ") + ". " +
				"The folder is a git worktree that is this conversation's own, up to date, with dependencies already installed; " +
				"calling again returns the same folder. Work there on a branch you create, and commit what should last.",
		}, func(ctx context.Context, _ *mcp.CallToolRequest, in checkout) (*mcp.CallToolResult, any, error) {
			return result(b.Worktree(ctx, token, in.Repo))
		})
	}
	return s
}
