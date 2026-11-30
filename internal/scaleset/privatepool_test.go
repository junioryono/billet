package scaleset

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

// groupRecordingPolicy records which runner group a private-pool proof was
// asked about.
type groupRecordingPolicy struct {
	recoveryPolicy
	asked []int
}

func (p *groupRecordingPolicy) ValidatePrivatePool(_ context.Context, groupID int) error {
	p.asked = append(p.asked, groupID)

	return nil
}

// THE PROOF IS ABOUT THE GROUP THE SCALE SET IS IN, not the group the tier
// names (ADR-034): a registration joins the set by its id, so a group renamed
// after the set was made, and another given its old name, must not answer for
// the pool the runner enters. And a set that does not say which group it is in
// cannot be told about, which refuses.
func TestAPrivatePoolIsTheScaleSetsOwnGroup(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		asked  []int
		refuse string
	}{
		"the set's group":       {`{"id":7,"name":"billet-2vcpu","runnerGroupId":42}`, []int{42}, ""},
		"a set naming no group": {`{"id":7,"name":"billet-2vcpu"}`, nil, "did not say which runner group"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeActions(t, func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/runnerscalesets/7") {
					t.Errorf("asked %s, want the scale set by its id", r.URL.Path)
				}

				fmt.Fprint(w, tc.body)
			})

			client, err := New(fake.config(t), slog.Default())
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			policy := &groupRecordingPolicy{}
			client.policy = policy

			err = client.ValidatePrivatePool(t.Context(), "a-name-that-now-means-another-group", 7)

			switch {
			case tc.refuse == "" && err != nil:
				t.Fatalf("ValidatePrivatePool: %v", err)
			case tc.refuse != "" && (err == nil || !strings.Contains(err.Error(), tc.refuse)):
				t.Fatalf("ValidatePrivatePool = %v, want a refusal saying %q", err, tc.refuse)
			}

			if fmt.Sprint(policy.asked) != fmt.Sprint(tc.asked) {
				t.Errorf("the proof was asked about groups %v, want %v", policy.asked, tc.asked)
			}
		})
	}
}
