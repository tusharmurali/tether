package session

import (
	"fmt"
	"path/filepath"
	"testing"
)

// BenchmarkWarmMessage times the bridge's own share of a message to a warm
// conversation: taking it, recording it, handing it to the agent and posting
// the reply, with a chat and an agent that answer at once.
func BenchmarkWarmMessage(b *testing.B) {
	f := startWith(b, filepath.Join(b.TempDir(), "db"), Config{})
	defer f.stop()
	f.chat.in <- direct("warm", "hello")
	f.chat.reply(b, 1)
	b.ResetTimer()
	for i := range b.N {
		f.chat.in <- direct(fmt.Sprint("m", i), "hello")
		f.chat.reply(b, i+2)
	}
}
