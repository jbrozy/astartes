package query

import (
	"strings"
	"testing"
)

// The client may have dropped an answer from its context, so asking again
// after an elided answer must return the content.
func TestElisionHappensOnce(t *testing.T) {
	s, out := NewSession(), strings.Repeat("x", 300)
	if got := s.Dedupe("k", out); got != out {
		t.Fatal("first answer elided")
	}
	if got := s.Dedupe("k", out); got == out {
		t.Error("repeat not elided")
	}
	if got := s.Dedupe("k", out); got != out {
		t.Error("content unreachable after an elided answer")
	}
	s.markBody("b")
	if !s.shownBody("b") || s.shownBody("b") {
		t.Error("a body must be skipped once, then sent again")
	}
}
