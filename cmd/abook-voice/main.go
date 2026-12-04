// Command abook-voice is the local TTS server for the ABook app.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

var version = "dev"

type command struct {
	name    string
	summary string
	run     func(ctx context.Context, args []string, stdout io.Writer) error
}

var errNotYet = errors.New("not implemented yet")

func commands() []command {
	return []command{
		{"serve", "run the HTTP/WebSocket server", runServe},
		{"healthcheck", "probe /healthz (used by the Docker healthcheck)", runHealthcheck},
		{"migrate", "up | down --yes | status of the database schema", runMigrate},
		{"models", "list | fetch [--force] [id...] | verify [id...] | install-archive <id> <file>", runModels},
		{"device", "add <name> | list | remove <id>: device tokens (until pairing in S7)", runDevice},
		{"queue", "submit -f book.txt [-m model -v voice] | status [jobId] | cancel <jobId> (dev tool, no phone)", runQueue},
		{"say", "synthesize one text to a WAV: say [-m kokoro] [-v af_heart] [-o f.wav] \"text\"", runSay},
		{"client", "reference WebSocket client for a text file (S6)", stub("S6")},
		{"pair", "show a pairing code and QR for the phone (S7)", stub("S7")},
		{"bench", "measure RTF per model (S9)", stub("S9")},
		{"version", "print the version", runVersion},
	}
}

func stub(milestone string) func(context.Context, []string, io.Writer) error {
	return func(context.Context, []string, io.Writer) error {
		return fmt.Errorf("%w (milestone %s)", errNotYet, milestone)
	}
}

func runVersion(_ context.Context, _ []string, out io.Writer) error {
	_, err := fmt.Fprintln(out, "abook-voice", version)
	return err
}

func usage(out io.Writer) {
	fmt.Fprintln(out, "usage: abook-voice <command> [flags]")
	for _, c := range commands() {
		fmt.Fprintf(out, "  %-12s %s\n", c.name, c.summary)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	for _, c := range commands() {
		if c.name != args[0] {
			continue
		}
		if err := c.run(ctx, args[1:], stdout); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			fmt.Fprintln(stderr, "abook-voice:", err)
			return 1
		}
		return 0
	}
	usage(stderr)
	return 2
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
