package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/verkstaddev/trellis/internal/llm"
)

func benchStore(b *testing.B, n int) *Store {
	b.Helper()
	st, err := Open(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = st.Close() })
	if _, err := st.EnsureSession("bench", "Bench", "cli"); err != nil {
		b.Fatal(err)
	}
	topics := []string{"deploy preview", "fix flaky test", "write release notes", "search sessions", "review pull request"}
	for i := 0; i < n; i++ {
		content := fmt.Sprintf("message %d about %s and follow-up details for the task", i, topics[i%len(topics)])
		if _, err := st.AddMessage("bench", llm.Message{Role: llm.RoleUser, Content: content}); err != nil {
			b.Fatal(err)
		}
	}
	return st
}

func BenchmarkSearchMessages(b *testing.B) {
	st := benchStore(b, 300)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hits, err := st.SearchMessages("deploy preview", 10)
		if err != nil {
			b.Fatal(err)
		}
		if len(hits) == 0 {
			b.Fatal("expected hits")
		}
	}
}

func BenchmarkAddMessage(b *testing.B) {
	st := benchStore(b, 10)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := st.AddMessage("bench", llm.Message{Role: llm.RoleAssistant, Content: "benchmark message about deploy preview"}); err != nil {
			b.Fatal(err)
		}
	}
}
