package engine

import (
	"context"
	"fmt"
)

// HealthCheck reports whether a model can synthesize a tiny probe.
type HealthCheck struct {
	Model Model
	Voice string
}

// Name implements server.Health.
func (h HealthCheck) Name() string { return "engine:" + h.Model.ID() }

// Check implements server.Health.
func (h HealthCheck) Check(ctx context.Context) error {
	a, err := h.Model.Synthesize(ctx, Request{Voice: h.Voice, Text: "ok", Lang: "en-US"})
	if err != nil {
		return err
	}
	if len(a.Samples) == 0 {
		return fmt.Errorf("empty audio")
	}
	return nil
}
