package provider

import (
	"strings"
	"testing"
)

// A WORKSPACE'S PREVIEW PORTS ARE WHAT A RULE CAN HOLD, and only those are permitted.
func TestAWorkspaceNamesOnlyPortsARuleCanHold(t *testing.T) {
	t.Parallel()

	many := make([]uint16, maxPreviewPorts+1)
	for i := range many {
		many[i] = uint16(1000 + i)
	}

	for _, tc := range []struct {
		name  string
		ports []uint16
		says  string
	}{
		{"port zero", []uint16{8080, 0}, "port 0"},
		{"a repeat", []uint16{8080, 3000, 8080}, "8080 twice"},
		{"too many", many, "more than 64"},
	} {
		err := WorkspaceSpec{PreviewPorts: tc.ports}.CheckPreviewPorts()
		if err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: Check = %v, want an error saying %q", tc.name, err, tc.says)
		}
	}

	w := WorkspaceSpec{PreviewPorts: []uint16{8080, 3000}}
	if err := w.CheckPreviewPorts(); err != nil {
		t.Fatalf("Check = %v, want two distinct ports accepted", err)
	}

	for port, want := range map[uint16]bool{8080: true, 3000: true, 22: false, 0: false} {
		if got := w.Permits(port); got != want {
			t.Errorf("Permits(%d) = %v, want %v", port, got, want)
		}
	}

	if (WorkspaceSpec{}).Permits(8080) {
		t.Error("a workspace naming no preview ports permits one")
	}
}

// A WORKSPACE'S PREVIEW URLS ARE ORIGINS ALONE, ONE TO A PREVIEW PORT: the guest writes them
// into an environment file, so anything a shell reads as more than one word, or a URL that
// is not an origin, is refused.
func TestAWorkspacesPreviewURLsAreOriginsOfItsPorts(t *testing.T) {
	t.Parallel()

	w := WorkspaceSpec{PreviewPorts: []uint16{3000, 8080}}

	for name, tc := range map[string]struct {
		urls []PreviewURL
		ok   bool
	}{
		"none":           {nil, true},
		"one":            {[]PreviewURL{{3000, "https://p3000-ws.previews.example"}}, true},
		"with a port":    {[]PreviewURL{{3000, "https://p3000-ws.previews.example:8443"}}, true},
		"loopback http":  {[]PreviewURL{{3000, "http://p3000-ws.localhost:8080"}}, true},
		"not a port":     {[]PreviewURL{{22, "https://p22-ws.previews.example"}}, false},
		"twice":          {[]PreviewURL{{3000, "https://a.example"}, {3000, "https://b.example"}}, false},
		"a path":         {[]PreviewURL{{3000, "https://a.example/x"}}, false},
		"a query":        {[]PreviewURL{{3000, "https://a.example?x=1"}}, false},
		"an empty query": {[]PreviewURL{{3000, "https://a.example?"}}, false},
		"a fragment":     {[]PreviewURL{{3000, "https://a.example#x"}}, false},
		"a user":         {[]PreviewURL{{3000, "https://me@a.example"}}, false},
		"another scheme": {[]PreviewURL{{3000, "ftp://a.example"}}, false},
		"no host":        {[]PreviewURL{{3000, "https://"}}, false},
		"a space":        {[]PreviewURL{{3000, "https://a.example x"}}, false},
		"a substitution": {[]PreviewURL{{3000, "https://$(id).example"}}, false},
		"a quote":        {[]PreviewURL{{3000, "https://a'.example"}}, false},
		"a newline":      {[]PreviewURL{{3000, "https://a.example\nX=1"}}, false},
		"too long":       {[]PreviewURL{{3000, "https://" + strings.Repeat("a", maxPreviewURL) + ".example"}}, false},
		"empty":          {[]PreviewURL{{3000, ""}}, false},
		// URL.PARSE TAKES THESE: a host of another script, and a no-break space in it.
		"a non-ASCII host":  {[]PreviewURL{{3000, "https://bü.example"}}, false},
		"no host name":      {[]PreviewURL{{3000, "https://:443"}}, false},
		"a port past range": {[]PreviewURL{{3000, "https://a.example:70000"}}, false},
		"the last port":     {[]PreviewURL{{3000, "https://a.example:65535"}}, true},
		"an underscore":     {[]PreviewURL{{3000, "https://a_b.example"}}, false},
		"a no-break space":  {[]PreviewURL{{3000, "https://a .example"}}, false},
	} {
		w.PreviewURLs = tc.urls
		if err := w.CheckPreviewURLs(); (err == nil) != tc.ok {
			t.Errorf("%s: CheckPreviewURLs = %v, want accepted %t", name, err, tc.ok)
		}
	}
}
