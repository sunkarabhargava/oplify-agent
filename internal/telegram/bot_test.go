package telegram

import (
	"strings"
	"testing"
)

func TestSplitMessage(t *testing.T) {
	msg := strings.Repeat("a", 50) + "\n" + strings.Repeat("b", 50)
	chunks := SplitMessage(msg, 60)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks, got %d", len(chunks))
	}
	if chunks[0] != strings.Repeat("a", 50) {
		t.Fatalf("unexpected first chunk: %q", chunks[0])
	}
	if chunks[1] != strings.Repeat("b", 50) {
		t.Fatalf("unexpected second chunk: %q", chunks[1])
	}
}
