package protocol

import (
	"errors"
	"fmt"

	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// TextLen counts UTF-16 code units, as JavaScript's String.length does: the
// phone's MAX_SENTENCE_CHARS is measured that way.
func TextLen(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// ErrInvalidChapter wraps every ValidateChapter error.
var ErrInvalidChapter = errors.New("invalid chapter")

// ValidateChapter checks a chapter at the protocol edge: sentence indexes run
// 0..n-1 in order, each text is non-empty, valid UTF-8 without NUL, and at most maxChars UTF-16 units. Errors name the index, never the text.
func ValidateChapter(sentences []Sentence, maxChars int) error {
	for i, s := range sentences {
		if s.Idx != i {
			return fmt.Errorf("%w: sentence %d has idx %d", ErrInvalidChapter, i, s.Idx)
		}
		if s.Text == "" {
			return fmt.Errorf("%w: sentence %d is empty", ErrInvalidChapter, i)
		}
		if !store.ValidText(s.Text) {
			return fmt.Errorf("%w: sentence %d is not valid UTF-8 text", ErrInvalidChapter, i)
		}
		if n := TextLen(s.Text); n > maxChars {
			return fmt.Errorf("%w: sentence %d has %d characters, the limit is %d", ErrInvalidChapter, i, n, maxChars)
		}
	}
	return nil
}

// ParsePriority maps a wire priority to the store's. An empty string means
// prepare.
func ParsePriority(s string) (store.Priority, error) {
	switch s {
	case PriorityNow:
		return store.PriorityNow, nil
	case PrioritySoon:
		return store.PrioritySoon, nil
	case PriorityPrepare, "":
		return store.PriorityPrepare, nil
	default:
		return 0, store.ErrInvalidPriority
	}
}

// PriorityName is the wire name of p.
func PriorityName(p store.Priority) string {
	switch p {
	case store.PriorityNow:
		return PriorityNow
	case store.PrioritySoon:
		return PrioritySoon
	default:
		return PriorityPrepare
	}
}

// ValidJobID reports whether s is a UUID in its canonical text form
// (8-4-4-4-12 hex digits, either case). Job ids are unguessable this way, so
// "not_found" for another device's job reveals nothing. The id is never
// normalized: frames echo it byte for byte.
func ValidJobID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !isHex(c) {
				return false
			}
		}
	}
	return true
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}
