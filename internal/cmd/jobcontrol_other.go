//go:build !unix

package cmd

import (
	"context"

	tea "charm.land/bubbletea/v2"
)

func runJob(_ context.Context, program *tea.Program) (tea.Model, error) {
	return program.Run()
}

// suspendJob keeps Bubble Tea's suspend, a no-op without job control.
func suspendJob(context.Context) func(tea.Model, tea.Msg) tea.Msg {
	return func(_ tea.Model, msg tea.Msg) tea.Msg { return msg }
}
