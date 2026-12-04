package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/client"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/logging"
)

// runClient: abook-voice client -f book.txt -o outdir [flags]. The reference
// client: it submits a text file (one sentence per line, a blank line between
// chapters), stores the audio as ABook's AudioCache does and resumes after
// any restart (run it again with the same -o and -book-id). Text is never
// printed.
func runClient(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("client", flag.ContinueOnError)
	url := fs.String("url", "ws://127.0.0.1:7878/v1/ws", "server WebSocket URL")
	tokenFile := fs.String("token-file", "", "file holding the device token (preferred)")
	token := fs.String("token", "", "device token; visible in ps, so prefer -token-file or the ABV_TOKEN env var")
	file := fs.String("f", "", "book text file")
	outDir := fs.String("o", "out", "output folder")
	bookID := fs.String("book-id", "", "book id (default: the file name)")
	model := fs.String("m", "kokoro", "model id or app name")
	voice := fs.String("v", "", "voice (default: the model's first)")
	lang := fs.String("lang", "en-US", "language")
	prio := fs.String("priority", "prepare", "now | soon | prepare")
	timeout := fs.Duration("timeout", 0, "give up after this long (0: never)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	tok, err := resolveToken(*tokenFile, os.Getenv("ABV_TOKEN"), *token, os.Stderr)
	if err != nil {
		return err
	}
	if *file == "" || tok == "" {
		return errors.New("usage: client -f book.txt (-token-file f | ABV_TOKEN=… | -token t) [-url ws://host:7878/v1/ws] [-o out] [-m kokoro] [-v voice]")
	}
	lim := config.Default().Limits
	chapters, err := client.ReadBook(*file, lim.MaxSentenceChars, lim.MaxJobSentences)
	if err != nil {
		return err
	}
	if *bookID == "" {
		base := *file
		if i := strings.LastIndexAny(base, `/\`); i >= 0 {
			base = base[i+1:]
		}
		*bookID = strings.TrimSuffix(base, ".txt")
	}
	if *timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
	}
	start := time.Now()
	res, err := client.Run(ctx, client.Options{
		URL: *url, Token: tok, BookID: *bookID, Model: *model, Voice: *voice, Lang: *lang, Priority: *prio,
		Chapters: chapters, OutDir: *outDir, Log: logging.New(os.Stderr, "warn"), Status: out,
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "done: job %s, %d chapters in %s, %d files written, %d sentence errors, %d reconnects (%s)\n",
		res.JobID, res.Chapters, res.Dir, res.Frames, res.Errors, res.Reconnect, time.Since(start).Round(time.Millisecond))
	return err
}

// resolveToken picks the device token: -token-file first, then ABV_TOKEN,
// then -token, which warns because a flag shows in the process list.
func resolveToken(file, env, flagValue string, warn io.Writer) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file) //nolint:gosec // operator-supplied path
		if err != nil {
			return "", fmt.Errorf("token file: %w", err)
		}
		tok := strings.TrimSpace(string(b))
		if tok == "" {
			return "", errors.New("token file is empty")
		}
		return tok, nil
	}
	if env != "" {
		return env, nil
	}
	if flagValue != "" {
		fmt.Fprintln(warn, "warning: -token is visible to other users in ps; prefer -token-file or ABV_TOKEN")
	}
	return flagValue, nil
}
