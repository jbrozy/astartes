package embed

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"unicode"
)

// WordPiece is a BERT tokenizer (basic tokenization + greedy longest-match
// WordPiece), compatible with vocab.txt files and tokenizer.json files whose
// model type is WordPiece (BERT, MiniLM, BGE, E5, GTE, ...).
type WordPiece struct {
	vocab    map[string]int64
	lower    bool
	unk      string
	prefix   string
	maxChars int
	cls, sep int64
	pad      int64
}

// LoadWordPiece reads a vocab.txt or tokenizer.json.
func LoadWordPiece(path string) (*WordPiece, error) {
	wp := &WordPiece{lower: true, unk: "[UNK]", prefix: "##", maxChars: 100, vocab: map[string]int64{}}
	if strings.HasSuffix(path, ".json") {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		var tj struct {
			Model struct {
				Type                    string          `json:"type"`
				Vocab                   json.RawMessage `json:"vocab"`
				UnkToken                string          `json:"unk_token"`
				ContinuingSubwordPrefix string          `json:"continuing_subword_prefix"`
				MaxInputCharsPerWord    int             `json:"max_input_chars_per_word"`
			} `json:"model"`
			Normalizer *struct {
				Type      string `json:"type"`
				Lowercase *bool  `json:"lowercase"`
			} `json:"normalizer"`
		}
		if err := json.Unmarshal(data, &tj); err != nil {
			return nil, fmt.Errorf("tokenizer %s: %w", path, err)
		}
		if tj.Model.Type != "WordPiece" {
			return nil, fmt.Errorf("tokenizer %s: model type %q is not supported (only WordPiece/BERT-style tokenizers)", path, tj.Model.Type)
		}
		if err := json.Unmarshal(tj.Model.Vocab, &wp.vocab); err != nil {
			return nil, fmt.Errorf("tokenizer %s: vocab: %w", path, err)
		}
		if tj.Model.UnkToken != "" {
			wp.unk = tj.Model.UnkToken
		}
		if tj.Model.ContinuingSubwordPrefix != "" {
			wp.prefix = tj.Model.ContinuingSubwordPrefix
		}
		if tj.Model.MaxInputCharsPerWord > 0 {
			wp.maxChars = tj.Model.MaxInputCharsPerWord
		}
		if tj.Normalizer != nil && tj.Normalizer.Lowercase != nil {
			wp.lower = *tj.Normalizer.Lowercase
		}
	} else {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		var id int64
		for sc.Scan() {
			wp.vocab[strings.TrimRight(sc.Text(), "\r")] = id
			id++
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	var ok bool
	if wp.cls, ok = wp.vocab["[CLS]"]; !ok {
		return nil, fmt.Errorf("tokenizer %s: no [CLS] token", path)
	}
	if wp.sep, ok = wp.vocab["[SEP]"]; !ok {
		return nil, fmt.Errorf("tokenizer %s: no [SEP] token", path)
	}
	wp.pad = wp.vocab["[PAD]"]
	if _, ok := wp.vocab[wp.unk]; !ok {
		return nil, fmt.Errorf("tokenizer %s: no unknown token %q", path, wp.unk)
	}
	return wp, nil
}

// Encode returns token ids with [CLS] ... [SEP], truncated to maxLen.
func (wp *WordPiece) Encode(text string, maxLen int) []int64 {
	ids := []int64{wp.cls}
	for _, word := range wp.basic(text) {
		for _, id := range wp.wordPiece(word) {
			if len(ids) >= maxLen-1 {
				return append(ids, wp.sep)
			}
			ids = append(ids, id)
		}
	}
	return append(ids, wp.sep)
}

// basic splits on whitespace and punctuation, lowercasing and stripping
// accents like BERT's BasicTokenizer.
func (wp *WordPiece) basic(text string) []string {
	var out []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	for _, r := range text {
		switch {
		case r == 0 || r == 0xfffd || unicode.IsControl(r) && !unicode.IsSpace(r):
			continue
		case unicode.IsSpace(r):
			flush()
		case isPunct(r) || isCJK(r):
			flush()
			out = append(out, string(wp.norm(r)))
		default:
			if unicode.Is(unicode.Mn, r) && wp.lower {
				continue // combining accent
			}
			cur = append(cur, wp.norm(r))
		}
	}
	flush()
	return out
}

func (wp *WordPiece) norm(r rune) rune {
	if wp.lower {
		r = unicode.ToLower(r)
		if b, ok := accentBase[r]; ok {
			r = b
		}
	}
	return r
}

func isPunct(r rune) bool {
	if r >= 33 && r <= 47 || r >= 58 && r <= 64 || r >= 91 && r <= 96 || r >= 123 && r <= 126 {
		return true
	}
	return unicode.IsPunct(r)
}

func isCJK(r rune) bool {
	return r >= 0x4E00 && r <= 0x9FFF || r >= 0x3400 && r <= 0x4DBF || r >= 0xF900 && r <= 0xFAFF
}

func (wp *WordPiece) wordPiece(word string) []int64 {
	rs := []rune(word)
	if len(rs) > wp.maxChars {
		return []int64{wp.vocab[wp.unk]}
	}
	var ids []int64
	start := 0
	for start < len(rs) {
		end := len(rs)
		found := int64(-1)
		for end > start {
			sub := string(rs[start:end])
			if start > 0 {
				sub = wp.prefix + sub
			}
			if id, ok := wp.vocab[sub]; ok {
				found = id
				break
			}
			end--
		}
		if found < 0 {
			return []int64{wp.vocab[wp.unk]}
		}
		ids = append(ids, found)
		start = end
	}
	return ids
}

// accentBase maps common precomposed Latin letters to their base letter
// (BERT strips accents for uncased models).
var accentBase = map[rune]rune{}

func init() {
	groups := map[rune]string{
		'a': "àáâãäåāăą", 'c': "çćĉċč", 'e': "èéêëēĕėęě", 'i': "ìíîïĩīĭįı", 'n': "ñńņňŉ",
		'o': "òóôõöøōŏő", 'u': "ùúûüũūŭůűų", 'y': "ýÿŷ", 's': "śŝşš", 'z': "źżž", 'g': "ĝğġģ",
		'l': "ĺļľŀł", 'r': "ŕŗř", 't': "ţťŧ", 'd': "ďđ", 'h': "ĥħ", 'j': "ĵ", 'k': "ķ", 'w': "ŵ",
	}
	for base, chars := range groups {
		for _, c := range chars {
			accentBase[c] = base
		}
	}
}
