package viz

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// fetchLegacyWidget asks direct MCP for a legacy chart's tool result.
//
// NOTE: Legacy messages supply a definition without a tool result or a relay
// session: the direct, read-only MCP route renders them.
func fetchLegacyWidget(ctx context.Context, call toolCaller, widget *assistant.LegacyWidget) (assistant.AppPayload, error) {
	chart := widget.Chart(time.Now())
	if chart == nil || call == nil {
		return assistant.AppPayload{}, errUnshown
	}
	args := struct {
		Definition json.RawMessage `json:"widget_definition"`
		From       string          `json:"from_ts,omitempty"`
		To         string          `json:"to_ts,omitempty"`
	}{Definition: chart.Definition}
	if !chart.End.IsZero() {
		// get_widget expects Unix seconds. Expand the range to full seconds.
		args.From = strconv.FormatInt(chart.Start.Unix(), 10)
		end := chart.End.Unix()
		if chart.End.Nanosecond() != 0 {
			end++
		}
		args.To = strconv.FormatInt(end, 10)
	}
	input, err := json.Marshal(args)
	if err != nil {
		return assistant.AppPayload{}, err
	}
	const name = "get_widget"
	raw, err := call(ctx, name, input)
	if err != nil {
		return assistant.AppPayload{}, err
	}
	var result struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if json.Unmarshal(raw, &result) != nil || result.IsError || len(result.StructuredContent) == 0 || string(result.StructuredContent) == "null" {
		return assistant.AppPayload{}, &outcomeError{outcome: failed, reason: "Datadog did not return a renderable widget."}
	}
	// Only the frame's presentation fields are needed for this direct result.
	return assistant.AppPayload{ToolName: name, ToolInput: input, Result: raw}, nil
}

func (c *localClient) fetchLegacyWidget(ctx context.Context, widget *assistant.LegacyWidget) (assistant.AppPayload, Status) {
	app, err := fetchLegacyWidget(ctx, c.callLegacyTool, widget)
	var known *outcomeError
	switch {
	case err == nil:
		return app, Status{Phase: Succeeded}
	case errors.As(err, &known):
		return assistant.AppPayload{}, Status{Phase: Failed, Reason: cmp.Or(known.reason, notShown.Reason), Retry: RetryNotUseful}
	}
	return assistant.AppPayload{}, failure(err)
}
