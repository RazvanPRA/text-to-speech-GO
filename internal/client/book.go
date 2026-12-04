// Package client is the reference client of the v1 protocol (docs/protocol.md).
// It submits a book, stores the pushed audio exactly as ABook's AudioCache
// does (<out>/<bookId>/<model>-<voice>/<sha1>_<ms>.m4a), acks each chapter
// once its files are safe, and resumes across client and server restarts.
// It backs `abook-voice client` and the restart acceptance test.
package client

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/RazvanPRA/text-to-speech-GO/internal/protocol"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// ReadBook splits a text file into chapters: one sentence per line, a blank
// line between chapters. Lengths are counted in UTF-16 units, as the phone
// does. Errors name the line number, never its text.
func ReadBook(path string, maxChars, maxSentences int) ([][]string, error) {
	f, err := os.Open(filepath.Clean(path)) //nolint:gosec // operator-supplied input file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var (
		chapters [][]string
		cur      []string
		total    int
	)
	flush := func() {
		if len(cur) > 0 {
			chapters = append(chapters, cur)
			cur = nil
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			flush()
			continue
		}
		if protocol.TextLen(line) > maxChars {
			return nil, fmt.Errorf("line %d: longer than %d characters", n, maxChars)
		}
		if !store.ValidText(line) {
			return nil, fmt.Errorf("line %d: %w", n, store.ErrInvalidText)
		}
		if total++; total > maxSentences {
			return nil, fmt.Errorf("more than %d sentences", maxSentences)
		}
		cur = append(cur, line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	flush()
	if len(chapters) == 0 {
		return nil, errors.New("no sentences in the file")
	}
	return chapters, nil
}
