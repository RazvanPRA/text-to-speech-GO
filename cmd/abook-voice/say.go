package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/audio"
	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/sherpa"
	"github.com/RazvanPRA/text-to-speech-GO/internal/models"
	"github.com/RazvanPRA/text-to-speech-GO/internal/store"
)

// runSay synthesizes one text with a sherpa model and writes a WAV.
// The text itself is never printed: only its sha1 and length.
func runSay(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("say", flag.ContinueOnError)
	model := fs.String("m", "kokoro", "model id or app name (kokoro, piper)")
	voice := fs.String("v", "", "voice key (default: the model's first voice)")
	output := fs.String("o", "", "output .wav, or .m4a for AAC like the phone (default <model>-<voice>.wav)")
	textFile := fs.String("f", "", "read the text from this file ('-' = stdin)")
	threads := fs.Int("threads", 0, "threads (0 = the model default)")
	repeat := fs.Int("repeat", 1, "synthesize N times and report the last run (warm timing)")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), `usage: abook-voice say [-m kokoro] [-v af_heart] [-o out.wav] -f sentence.txt | -- "text"`)
		fs.PrintDefaults()
	}
	// flag errors quote the bad argument, which may be a line of dialogue
	// ("- Ce faci?"): print a fixed message instead.
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(os.Stderr)
			fs.Usage()
			return err
		}
		return errors.New("say: invalid flags (put the text after -- or in a file with -f)")
	}
	text, err := sayText(fs.Args(), *textFile)
	if err != nil {
		return err
	}
	cfg, err := config.Load(os.Getenv("ABV_CONFIG"))
	if err != nil {
		return err
	}
	all, err := models.LoadDir(cfg.ManifestsDir)
	if err != nil {
		return err
	}
	m, err := models.Find(all, *model)
	if err != nil {
		return err
	}
	if *voice == "" {
		*voice = m.Voices[0].Key
	}
	if _, ok := m.Voice(*voice); !ok {
		keys := make([]string, 0, len(m.Voices))
		for _, v := range m.Voices {
			keys = append(keys, v.Key)
		}
		return fmt.Errorf("%s has no voice %q (have %s)", m.ID, *voice, strings.Join(keys, ", "))
	}
	in := models.Installer{Dir: cfg.ModelsDir}
	if err := in.Verify(m); err != nil {
		return fmt.Errorf("%w (run ./dev.sh models fetch %s)", err, m.ID)
	}
	t0 := time.Now()
	md, err := sherpa.New(m, in.ModelDir(m.ID), sherpa.Options{NumThreads: *threads, Provider: cfg.Sherpa.Provider})
	if err != nil {
		return err
	}
	defer func() { _ = md.Close() }()
	load := time.Since(t0)
	var (
		a     engine.Audio
		synth time.Duration
	)
	for range max(*repeat, 1) {
		t1 := time.Now()
		if a, err = md.Synthesize(ctx, engine.Request{Voice: *voice, Text: text}); err != nil {
			return err
		}
		synth = time.Since(t1)
	}
	if *output == "" {
		*output = fmt.Sprintf("%s-%s.wav", m.AppModel, *voice)
	}
	sum := store.TextSHA1(text)
	var data []byte
	if strings.EqualFold(filepath.Ext(*output), ".m4a") { // exactly what the phone receives
		samples := append([]float32(nil), a.Samples...)
		audio.Normalize(samples, cfg.Audio.PeakDB, cfg.Audio.MaxGainDB)
		enc, err := audio.Encoder{AACBitrate: cfg.Audio.AACBitrate}.Encode(ctx, samples, a.SampleRate, audio.FormatAAC)
		if err != nil {
			return err
		}
		data = enc.Data
	} else {
		var buf bytes.Buffer
		if err := audio.WriteWAV(&buf, a.Samples, a.SampleRate); err != nil {
			return err
		}
		data = buf.Bytes()
	}
	if err := os.WriteFile(filepath.Clean(*output), data, 0o600); err != nil {
		return err
	}
	rtf := synth.Seconds() / max(float64(a.DurationMs())/1000, 1e-9)
	_, err = fmt.Fprintf(out, "%s  model=%s voice=%s text=sha1:%s/len:%d  audio=%dms@%dHz  load=%s synth=%s rtf=%.2f\n",
		*output, m.ID, *voice, hex.EncodeToString(sum[:]), len([]rune(text)), a.DurationMs(), a.SampleRate,
		load.Round(time.Millisecond), synth.Round(time.Millisecond), rtf)
	return err
}

func sayText(args []string, file string) (string, error) {
	var b []byte
	var err error
	switch {
	case file == "-":
		b, err = io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
	case file != "":
		b, err = os.ReadFile(filepath.Clean(file)) //nolint:gosec // operator-supplied input file
	default:
		b = []byte(strings.Join(args, " "))
	}
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(b))
	if text == "" {
		return "", errors.New(`say: no text (give "text", -f file or -f -)`)
	}
	return text, nil
}
