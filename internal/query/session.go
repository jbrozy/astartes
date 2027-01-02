package query

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
)

// Session tracks what one client has already received, so repeated
// requests cost (almost) no tokens: an identical answer to an identical
// request is replaced by a one-line note, and context packs skip bodies
// the client has already seen. It also remembers the change-log position
// of the last verify, and what Next needs to suggest the next step.
type Session struct {
	mu        sync.Mutex
	sent      map[string]sentEntry // request key -> answer hash
	bodies    map[string]bool      // "path:start-end#hash" shown in full
	verifySeq uint64
	calls     int
	advice    advice
}

type sentEntry struct {
	hash [32]byte
	call int
}

// NewSession creates an empty session.
func NewSession() *Session {
	return &Session{sent: map[string]sentEntry{}, bodies: map[string]bool{}}
}

// Dedupe returns out unchanged the first time; for a repeated identical
// answer to the same request it returns a short note instead.
func (s *Session) Dedupe(key, out string) string {
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	h := sha256.Sum256([]byte(out))
	if prev, ok := s.sent[key]; ok && prev.hash == h && len(out) > 200 {
		delete(s.sent, key) // the client may have lost it: asking again resends
		return fmt.Sprintf("(unchanged since call #%d in this session; repeat the call to get the content)\n", prev.call)
	}
	s.sent[key] = sentEntry{hash: h, call: s.calls}
	return out
}

// shownBody reports whether a body was already sent. It says so only once: a
// client that asks again may have dropped the body from its context.
func (s *Session) shownBody(key string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	shown := s.bodies[key]
	delete(s.bodies, key)
	return shown
}

func (s *Session) markBody(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.bodies[key] = true
	s.mu.Unlock()
}

// Budget truncates out to roughly maxTokens tokens (≈4 bytes per token) at
// a line boundary. Tools order their output by importance, so the cut
// drops the least important lines.
func Budget(out string, maxTokens int) string {
	if maxTokens <= 0 {
		return out
	}
	limit := maxTokens * 4
	if len(out) <= limit {
		return out
	}
	cut := strings.LastIndexByte(out[:limit], '\n')
	if cut < limit/2 {
		cut = limit
	}
	rest := strings.Count(out[cut:], "\n")
	return out[:cut] + fmt.Sprintf("\n… truncated (%d more lines, ~%d tokens); narrow it, e.g. by path, or raise max_tokens\n", rest, (len(out)-cut)/4)
}

// EstimateTokens approximates the token count of a text.
func EstimateTokens(s string) int { return (len(s) + 3) / 4 }
