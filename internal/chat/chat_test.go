package chat

import "testing"

func TestAnswer(t *testing.T) {
	text := func(s string) Item { return Item{Text: s} }
	tool, thought := Item{Kind: Tool}, Item{Kind: Thought, Text: "hm"}
	for name, c := range map[string]struct {
		view View
		from int
		text string
	}{
		"nothing":                 {View{}, 0, ""},
		"no tool call":            {View{Items: []Item{text("a"), thought, text("b")}}, 0, "a\n\nb"},
		"written after a call":    {View{Items: []Item{text("a"), tool, text("b"), tool, thought, text("c"), thought, text("d")}}, 4, "c\n\nd"},
		"nothing after the last":  {View{Items: []Item{text("a"), tool, text("b"), tool, tool}}, 2, "b"},
		"nothing but calls":       {View{Items: []Item{tool, tool}}, 0, ""},
		"narration in the answer": {View{Settings: map[string]string{"narration": "answer"}, Items: []Item{text("a"), tool, text("b")}}, 0, "a\n\nb"},
	} {
		if from, text := c.view.Answer(), c.view.Text(); from != c.from || text != c.text {
			t.Errorf("%s: the answer starts at %d and is %q, want %d and %q", name, from, text, c.from, c.text)
		}
	}
}
