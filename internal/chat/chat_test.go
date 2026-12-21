package chat

import "testing"

func TestText(t *testing.T) {
	v := View{Items: []Item{{Text: "a"}, {Kind: Tool}, {}, {Text: "b"}}}
	if got := v.Text(); got != "b" || v.Notes() != 2 {
		t.Errorf("the answer is %q after %d items", got, v.Notes())
	}
	v.Settings = map[string]string{"notes": "answer"}
	if got := v.Text(); got != "a\n\nb" || v.Notes() != 0 {
		t.Errorf("with its notes, the answer is %q after %d items", got, v.Notes())
	}
}

func TestLast(t *testing.T) {
	for want, items := range map[string][]Item{
		"":       nil,
		"a\n\nb": {{Text: "a"}, {Text: "b"}},
		"c":      {{Text: "a"}, {Kind: Tool}, {Text: "b"}, {Kind: Tool}, {Text: "c"}},
		"a":      {{Text: "a"}, {Kind: Tool}}, // nothing after the last call
	} {
		if got := (View{Items: items}).Last(); got != want {
			t.Errorf("the end of %+v is %q, want %q", items, got, want)
		}
	}
}

func TestEmpty(t *testing.T) {
	off := map[string]string{"steps": "off"}
	for name, c := range map[string]struct {
		view  View
		empty bool
	}{
		"nothing":                      {View{}, true},
		"running, with a stop control": {View{Stop: "chat"}, false},
		"running, stop off":            {View{Stop: "chat", Settings: map[string]string{"stop": "off"}}, true},
		"running, typed out":           {View{Settings: map[string]string{"stop": "off", "streaming": "on"}}, false},
		"nothing written":              {View{Items: []Item{{}}}, true},
		"writing":                      {View{Items: []Item{{Text: "a"}}}, false},
		"a call":                       {View{Items: []Item{{Kind: Tool}}}, false},
		"a call, steps off":            {View{Settings: off, Items: []Item{{Kind: Tool}}}, true},
		"writing after calls":          {View{Settings: off, Items: []Item{{Kind: Tool}, {Text: "a"}}}, false},
	} {
		if empty := c.view.Empty(); empty != c.empty {
			t.Errorf("%s: empty = %v, want %v", name, empty, c.empty)
		}
	}
}
