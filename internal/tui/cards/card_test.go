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
		{Ref{Kind: Service, Key: "x"}, notFound, Status{"not in the Software Catalog", Muted}},
		{Ref{Kind: Team, Key: "x"}, notFound, Status{"not a Datadog team", Muted}},
		// Search names a team by its UUID: the text fits that lookup too.
		{Ref{Kind: Team, ID: "u1"}, notFound, Status{"not a Datadog team", Muted}},
		{Ref{Kind: Monitor, Key: "1"}, notFound, Status{"no monitor has this id", Muted}},
		{Ref{Kind: Incident, Key: "1"}, notFound, Status{"no incident has this id", Muted}},
		{Ref{Kind: Investigation, Key: "11111111-1111-4111-8111-111111111111"}, notFound, Status{"no investigation has this id", Muted}},
		{Ref{Kind: Host, Key: "x"}, assistant.ErrAmbiguousHost, Status{"could not identify a unique host", Warn}},
		{Ref{Kind: Host, Key: "x"}, notFound, Status{"host not found in inventory", Muted}},
		{Ref{Kind: Service, Key: "x"}, errors.New("timeout"), Status{"could not look up", Warn}},
	} {
		c := Failed(tc.ref, tc.err)
		page := tc.ref.Page()
		if tc.ref.Kind == Host {
			page = ""
		}
		if *c.Status != tc.want || c.Page != page {
			t.Errorf("Failed(%v, %v) = %+v, %q; want %+v", tc.ref, tc.err, *c.Status, c.Page, tc.want)
		}
	}
}
