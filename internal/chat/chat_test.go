package chat

import "testing"

func TestText(t *testing.T) {
	v := View{Items: []Item{{Text: "a"}, {Kind: Tool}, {}, {Text: "b"}}}
	if got := v.Text(); got != "a\n\nb" {
		t.Errorf("the answer is %q", got)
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
