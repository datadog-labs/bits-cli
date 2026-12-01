package cards

import (
	"errors"
	"fmt"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func TestFailed(t *testing.T) {
	notFound := fmt.Errorf("look up: %w", assistant.ErrNotFound)
	for _, tc := range []struct {
		ref  Ref
		err  error
		want Status
	}{
		{Ref{Service, "x"}, notFound, Status{"not in the Software Catalog", Muted}},
		{Ref{Team, "x"}, notFound, Status{"no Datadog team has this handle", Muted}},
		{Ref{Host, "x"}, notFound, Status{"could not look up", Warn}},
		{Ref{Service, "x"}, errors.New("timeout"), Status{"could not look up", Warn}},
	} {
		c := Failed(tc.ref, tc.err)
		if *c.Status != tc.want || c.Page != tc.ref.Page() {
			t.Errorf("Failed(%v, %v) = %+v, %q; want %+v", tc.ref, tc.err, *c.Status, c.Page, tc.want)
		}
	}
}
