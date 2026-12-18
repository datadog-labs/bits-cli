package viz

import (
	"context"
	"errors"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// renderSnapshot renders chart as a Datadog snapshot, over the last hour
// when it has no window.
func renderSnapshot(ctx context.Context, api API, chart assistant.Chart, dark bool) ([]byte, error) {
	start, end := chart.Start, chart.End
	if end.IsZero() {
		end = time.Now()
		start = end.Add(-time.Hour)
	}
	data, err := api.RenderSnapshot(ctx, assistant.SnapshotOptions{
		Definition: chart.Definition, Start: start, End: end,
		Width: 820, Height: 450, Dark: dark, // the size Datadog renders snapshots at
	})
	if err != nil {
		return nil, snapshotError(err)
	}
	return data, nil
}

// snapshotError keeps the server's reason for a widget it cannot render, and
// tells apart a login or site that cannot create snapshots at all.
func snapshotError(err error) error {
	var api *assistant.APIError
	switch {
	case errors.Is(err, assistant.ErrBadRequest) && errors.As(err, &api) && api.Detail != "":
		return &outcomeError{outcome: failed, reason: api.Detail}
	case errors.Is(err, assistant.ErrForbidden) || errors.Is(err, assistant.ErrNotFound):
		// Only creation is typed: this login or site cannot create snapshots.
		return &outcomeError{outcome: noSnapshots}
	}
	return err
}
