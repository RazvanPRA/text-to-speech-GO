package main

import (
	"errors"
	"fmt"

	"github.com/RazvanPRA/text-to-speech-GO/internal/config"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine"
	"github.com/RazvanPRA/text-to-speech-GO/internal/engine/sherpa"
	"github.com/RazvanPRA/text-to-speech-GO/internal/models"
)

// sherpaRegistry registers the sherpa models from cfg. Models named in
// cfg.Sherpa.Models must be installed and verified; with no list, every
// verified sherpa model is used and the rest are returned as skipped.
func sherpaRegistry(cfg config.Config) (*engine.Registry, []string, error) {
	all, err := models.LoadDir(cfg.ManifestsDir)
	if err != nil {
		return nil, nil, err
	}
	in := models.Installer{Dir: cfg.ModelsDir}
	explicit := len(cfg.Sherpa.Models) > 0
	var chosen []models.Manifest
	if explicit {
		for _, name := range cfg.Sherpa.Models {
			m, err := models.Find(all, name)
			if err != nil {
				return nil, nil, err
			}
			chosen = append(chosen, m)
		}
	} else {
		for _, m := range all {
			if m.Engine == string(engine.KindSherpa) {
				chosen = append(chosen, m)
			}
		}
	}
	reg := engine.NewRegistry()
	var skipped []string
	opt := sherpa.Options{NumThreads: cfg.Sherpa.NumThreads, Provider: cfg.Sherpa.Provider}
	for _, m := range chosen {
		if m.Engine != string(engine.KindSherpa) {
			return nil, nil, fmt.Errorf("model %s uses engine %q, not sherpa", m.ID, m.Engine)
		}
		if err := in.Verify(m); err != nil {
			if explicit {
				return nil, nil, fmt.Errorf("%w (run ./dev.sh models fetch %s)", err, m.ID)
			}
			skipped = append(skipped, m.ID)
			continue
		}
		if err := reg.Register(sherpa.Spec(m, in.ModelDir(m.ID), cfg.Sherpa.Instances, opt)); err != nil {
			return nil, nil, err
		}
	}
	if len(reg.Models()) == 0 {
		return nil, skipped, errors.New("no sherpa model is installed: run ./dev.sh models fetch")
	}
	return reg, skipped, nil
}
