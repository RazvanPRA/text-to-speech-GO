package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/models"
)

const modelsUsage = "usage: abook-voice models list | fetch [--force] [id...] | verify [id...] | install-archive <id> <file>"

// runModels: abook-voice models <action> ...
func runModels(ctx context.Context, args []string, out io.Writer) error {
	action, rest := splitAction(args)
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	force := fs.Bool("force", false, "fetch: reinstall even if the model verifies")
	if err := fs.Parse(rest); err != nil {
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
	in := models.Installer{Dir: cfg.ModelsDir, Client: &http.Client{Timeout: 30 * time.Minute}}

	switch action {
	case "list":
		return listModels(out, in, all)
	case "fetch":
		sel, err := models.Select(all, fs.Args())
		if err != nil {
			return err
		}
		return fetchModels(ctx, out, in, sel, *force)
	case "verify":
		sel, err := models.Select(all, fs.Args())
		if err != nil {
			return err
		}
		return verifyModels(out, in, sel)
	case "install-archive":
		if fs.NArg() != 2 {
			return errors.New(modelsUsage)
		}
		sel, err := models.Select(all, fs.Args()[:1])
		if err != nil {
			return err
		}
		if err := in.InstallArchive(sel[0], fs.Arg(1)); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s: installed and verified\n", sel[0].ID)
		return nil
	default:
		return errors.New(modelsUsage)
	}
}

func listModels(out io.Writer, in models.Installer, all []models.Manifest) error {
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tENGINE/KIND\tRATE\tVOICES\tSTATUS\tLICENSE")
	for _, m := range all {
		status := "ok"
		if err := in.Verify(m); err != nil {
			status = "NOT READY"
		}
		keys := make([]string, len(m.Voices))
		for i, v := range m.Voices {
			keys[i] = v.Key
		}
		fmt.Fprintf(tw, "%s\t%s/%s\t%d\t%s\t%s\t%s\n", m.ID, m.Engine, m.Kind, m.SampleRate,
			strings.Join(keys, ","), status, m.License)
	}
	return tw.Flush()
}

func fetchModels(ctx context.Context, out io.Writer, in models.Installer, sel []models.Manifest, force bool) error {
	var errs []error
	for _, m := range sel {
		fmt.Fprintf(out, "%s: ", m.ID)
		start := time.Now()
		downloaded, err := in.Fetch(ctx, m, force)
		switch {
		case err != nil:
			fmt.Fprintln(out, "FAILED")
			errs = append(errs, err)
		case downloaded:
			fmt.Fprintf(out, "downloaded, installed and verified in %s\n", time.Since(start).Round(time.Second))
		default:
			fmt.Fprintln(out, "already installed and verified")
		}
	}
	return errors.Join(errs...)
}

func verifyModels(out io.Writer, in models.Installer, sel []models.Manifest) error {
	var errs []error
	for _, m := range sel {
		if err := in.Verify(m); err != nil {
			fmt.Fprintf(out, "%s: FAILED\n", m.ID)
			errs = append(errs, err)
			continue
		}
		fmt.Fprintf(out, "%s: ok\n", m.ID)
	}
	return errors.Join(errs...)
}
