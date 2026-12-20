package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// backend records what it was asked.
type backend struct {
	chats []string
	asked []string
}

func (b *backend) Offers() (string, []string) { return "UTC", b.chats }
func (b *backend) AddJob(token, schedule, prompt string, fresh bool) (string, error) {
	b.asked = append(b.asked, token+" "+schedule+" "+prompt)
	return "Added #1", nil
}
func (b *backend) ListJobs(string) (string, error) { return "No jobs.", nil }
func (b *backend) ChangeJob(string, string, int64) (string, error) {
	return "", errors.New("no such job")
}
func (b *backend) Send(context.Context, string, string, string) (string, error) {
	return "Sent.", nil
}
func (b *backend) History(_ context.Context, _, chat string, count int) (string, error) {
	return strings.TrimSpace(fmt.Sprint(count, " messages ", chat)), nil
}
func (b *backend) Attach(_ context.Context, _, path string) (string, error) {
	return "Sent " + path, nil
}
func (b *backend) Quiet(string) (string, error) { return "", errors.New("someone is waiting") }
func (b *backend) Permit(_ context.Context, token, tool string, input json.RawMessage) (bool, string) {
	b.asked = append(b.asked, token+" "+tool+" "+string(input))
	return tool == "Read", "Denied."
}

// bearer adds a token to each request.
type bearer string

func (t bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(t))
	return http.DefaultTransport.RoundTrip(r)
}

func connect(t *testing.T, b Backend) *mcp.ClientSession {
	t.Helper()
	srv := httptest.NewServer(Handler(b))
	t.Cleanup(srv.Close)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: srv.URL, HTTPClient: &http.Client{Transport: bearer("secret")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func names(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	list, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func text(res *mcp.CallToolResult) string { return res.Content[0].(*mcp.TextContent).Text }

func TestTools(t *testing.T) {
	b := &backend{}
	session := connect(t, b)
	if got := names(t, session); !slices.Equal(got, []string{"approve", "change_job", "list_jobs", "read_messages", "schedule_job", "send_file", "stay_quiet"}) {
		t.Errorf("tools = %v; the ones with nothing to reach are left out", got)
	}

	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "schedule_job",
		Arguments: map[string]any{"schedule": "10m", "prompt": "check the build"}})
	if err != nil || res.IsError || text(res) != "Added #1" {
		t.Fatalf("schedule_job = %+v, %v", res, err)
	}
	if want := []string{"secret 10m check the build"}; !slices.Equal(b.asked, want) {
		t.Errorf("the backend was asked %q, want %q", b.asked, want)
	}

	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "read_messages"})
	if err != nil || res.IsError || text(res) != "20 messages" {
		t.Errorf("read_messages = %+v, %v", res, err)
	}
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "read_messages",
		Arguments: map[string]any{"chat": "ops", "count": 5}})
	if err != nil || res.IsError || text(res) != "5 messages ops" {
		t.Errorf("read_messages of another chat = %+v, %v", res, err)
	}

	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "send_file",
		Arguments: map[string]any{"path": "/work/chart.png"}})
	if err != nil || res.IsError || text(res) != "Sent /work/chart.png" {
		t.Errorf("send_file = %+v, %v", res, err)
	}

	// What goes wrong is told to the agent, which can then put it right.
	res, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "change_job",
		Arguments: map[string]any{"id": 7, "action": "cancel"}})
	if err != nil || !res.IsError || text(res) != "no such job" {
		t.Errorf("change_job on a missing job = %+v, %v", res, err)
	}
}

// Claude Code reads the answer to a permission prompt as one block of text.
func TestApprove(t *testing.T) {
	b := &backend{}
	session := connect(t, b)
	for tool, want := range map[string]string{
		"Read": `{"behavior":"allow","updatedInput":{"x":1}}`,
		"Bash": `{"behavior":"deny","message":"Denied."}`,
	} {
		res, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "approve",
			Arguments: map[string]any{"tool_name": tool, "input": map[string]any{"x": 1}, "tool_use_id": "toolu_1"}})
		if err != nil || res.IsError || len(res.Content) != 1 || text(res) != want || res.StructuredContent != nil {
			t.Errorf("approve %s = %+v, %v; want %s", tool, res, err, want)
		}
	}
	if !slices.Contains(b.asked, `secret Bash {"x":1}`) {
		t.Errorf("the backend was asked %q", b.asked)
	}
}

func TestToolsFollowWhatIsSetUp(t *testing.T) {
	session := connect(t, &backend{chats: []string{"ops"}})
	want := []string{"approve", "change_job", "list_jobs", "read_messages", "schedule_job", "send_file", "send_message", "stay_quiet"}
	if got := names(t, session); !slices.Equal(got, want) {
		t.Errorf("tools = %v, want %v", got, want)
	}
}
