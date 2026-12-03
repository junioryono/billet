package application_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/junioryono/billet/internal/application"
)

// AN EMBED ORIGIN IS AN HTTPS ORIGIN WRITTEN EXACTLY (#1026): what is kept is what the
// viewer's frame-ancestors is given, so anything a policy could read as more than one
// host, or as a host of somebody else's choosing, is refused with the reason.
func TestAnEmbedOriginIsAnHTTPSOriginWrittenExactly(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ in, want string }{
		{"https://app.example", "https://app.example"},
		{"https://App.Example.COM", "https://app.example.com"},
		{"https://app.example:8443", "https://app.example:8443"},
		{"https://localhost", "https://localhost"},
		{"https://127.0.0.1:9000", "https://127.0.0.1:9000"},
		{"https://xn--bcher-kva.example", "https://xn--bcher-kva.example"},
	} {
		got, err := application.ParseEmbedOrigin(c.in)
		if err != nil || got != c.want {
			t.Errorf("ParseEmbedOrigin(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}

	for _, c := range []struct{ in, why string }{
		{"http://app.example", "https://"},
		{"app.example", "https://"},
		{"https://", "host is empty"},
		{"https://app.example/", "character other than"},
		{"https://app.example/path", "character other than"},
		{"https://app.example?q", "character other than"},
		{"https://app.example#f", "character other than"},
		{"https://user@app.example", "character other than"},
		{"https://*.app.example", "character other than"},
		{"https://app.example;", "character other than"},
		{"https://app.example 'self'", "character other than"},
		{"https://app.example,https://b.example", "character other than"},
		{"https://bücher.example", "character other than"},
		{"https://[::1]", "character other than"},
		{"https://app..example", "empty label"},
		{"https://-app.example", "hyphen"},
		{"https://app-.example", "hyphen"},
		{"https://" + strings.Repeat("a", 64) + ".example", "longer than 63"},
		{"https://app.example:443", "443"},
		{"https://app.example:0", "port"},
		{"https://app.example:65536", "port"},
		{"https://app.example:080", "port"},
		{"https://app.example:+80", "port"},
		{"https://app.example:", "port"},
		{"https://app.example:80:81", "port"},
		{"https://" + strings.Repeat("a.", 200) + "example", "longer than"},
	} {
		got, err := application.ParseEmbedOrigin(c.in)
		if err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("ParseEmbedOrigin(%q) = %q, %v; want a refusal saying %q", c.in, got, err, c.why)
		}
	}
}

// A LIST OF EMBED ORIGINS IS BOUNDED, HAS NO REPEAT, AND IS KEPT SORTED: the one form the
// ledger keeps, so a change is told from a reordering; an empty list frames nowhere.
func TestEmbedOriginsAreBoundedUniqueAndSorted(t *testing.T) {
	t.Parallel()

	got, err := application.ParseEmbedOrigins([]string{"https://b.example", "https://A.example"})
	if err != nil || !slices.Equal(got, []string{"https://a.example", "https://b.example"}) {
		t.Fatalf("ParseEmbedOrigins = %q, %v; want the two, lower-cased and sorted", got, err)
	}

	if got, err := application.ParseEmbedOrigins(nil); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("ParseEmbedOrigins(nil) = %#v, %v; want an empty list", got, err)
	}

	if _, err := application.ParseEmbedOrigins([]string{"https://a.example", "https://A.EXAMPLE"}); err == nil ||
		!strings.Contains(err.Error(), "named twice") {
		t.Fatalf("a repeat once lower-cased answered %v, want named twice", err)
	}

	many := make([]string, application.MaxEmbedOrigins+1)
	for i := range many {
		many[i] = "https://a" + strings.Repeat("b", i) + ".example"
	}

	if _, err := application.ParseEmbedOrigins(many[:application.MaxEmbedOrigins]); err != nil {
		t.Fatalf("%d origins answered %v, want them taken", application.MaxEmbedOrigins, err)
	}

	if _, err := application.ParseEmbedOrigins(many); err == nil || !strings.Contains(err.Error(), "at most 16") {
		t.Fatalf("%d origins answered %v, want at most 16", len(many), err)
	}

	if _, err := application.ParseEmbedOrigins([]string{"https://a.example", "http://b.example"}); err == nil {
		t.Fatal("a list holding one bad origin was taken")
	}
}

// A REFUSAL QUOTES AT MOST AN ORIGIN'S WORTH of what it was given.
func TestAnEmbedOriginRefusalQuotesBoundedText(t *testing.T) {
	t.Parallel()

	_, err := application.ParseEmbedOrigin("https://" + strings.Repeat("x", 10000))
	if err == nil || len(err.Error()) > 600 {
		t.Fatalf("a 10 KB origin's refusal is %d bytes (%v), want it bounded", len(err.Error()), err)
	}
}
