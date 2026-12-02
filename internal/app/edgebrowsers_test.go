package app

import (
	"errors"
	"fmt"
	"testing"

	"github.com/junioryono/billet/internal/alloc"
	"github.com/junioryono/billet/internal/browser"
)

// A SESSION'S IDENTITY IS SPLIT INTO WHAT WAS CHOSEN AND WHAT THE GUEST REPORTED: a
// guest field is the guest's word only once its engine read it, never from what the
// start asked, and one it left empty is no word at all.
func TestASessionsIdentityIsSplitIntoChosenAndTheGuestsReport(t *testing.T) {
	t.Parallel()

	starting := browser.Session{Asked: `{"locale":"en-US","timezone":"UTC","chrome":"","cpus":0}`}

	v := sessionView(starting)
	if v.Identity["locale"] != "en-US" || v.GuestReport != nil {
		t.Errorf("a starting session's view is %+v, want its chosen fields and no guest report", v)
	}

	running := browser.Session{Asked: starting.Asked,
		Identity: `{"locale":"en-US","timezone":"UTC","chrome":"158.0.8127.88","cpus":2,"fonts":""}`}

	v = sessionView(running)
	if _, ok := v.Identity["chrome"]; ok || v.Identity["timezone"] != "UTC" {
		t.Errorf("the chosen identity is %v, want no guest field in it", v.Identity)
	}

	if v.GuestReport["chrome"] != "158.0.8127.88" || v.GuestReport["cpus"] != float64(2) {
		t.Errorf("the guest's report is %v, want its chrome and cpus", v.GuestReport)
	}

	if _, ok := v.GuestReport["fonts"]; ok {
		t.Errorf("the guest's report carries an empty field: %v", v.GuestReport)
	}
}

// A REFUSAL'S OWN WORDS ARE KEPT, its sentinels dropped.
func TestARefusalKeepsItsOwnWords(t *testing.T) {
	t.Parallel()

	err := fmt.Errorf("%w: the identity's cpus is not one a browser can be given", alloc.ErrBrowserRefused)

	if got := refusalWords(err); got != "the identity's cpus is not one a browser can be given" {
		t.Errorf("refusalWords = %q", got)
	}

	if got := refusalWords(errors.New("something else")); got == "something else" {
		t.Errorf("an error that is no refusal was quoted: %q", got)
	}
}
