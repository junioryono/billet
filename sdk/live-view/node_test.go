package liveview_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// THE VIEWER'S AND THE SDK'S OWN TESTS (#1026), plain JavaScript run by node's test
// runner: the frames, the mapping of a point onto the page, the mirrored field, the
// token's hand-off. They skip on a development host without node, and fail in CI
// without it, whose test runner has it (measured on main's run of 2026-12-03, where the
// container hook's node tests ran).
func TestTheViewerAndTheSDKPassTheirOwnTests(t *testing.T) {
	t.Parallel()

	node, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is not installed on this CI runner, and the live view's JavaScript is tested by it")
		}

		t.Skip("node is not installed on this development host")
	}

	// THE FILES BY NAME: Node 22, CI's, reads a directory argument as a module to load,
	// not as a place to find tests (measured on main's run of 2026-12-03).
	files, err := filepath.Glob(filepath.Join("test", "*.test.js"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no test file under test/: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), node, append([]string{"--test"}, files...)...)
	cmd.Env = append(os.Environ(), "NODE_OPTIONS=", "NO_COLOR=1")

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node --test: %v\n%s", err, out)
	}

	// A RUN THAT FOUND NO TEST PASSES TOO: it must have run them.
	if !strings.Contains(string(out), "# pass ") && !strings.Contains(string(out), "ℹ pass ") {
		t.Fatalf("node --test ran no test:\n%s", out)
	}

	if strings.Contains(string(out), "pass 0") {
		t.Fatalf("node --test passed no test:\n%s", out)
	}
}

// THE PAGE LOADS ITS OWN FILES, from where the edge serves them, and nothing inline,
// which its policy would refuse.
func TestThePageLoadsOnlyItsOwnFiles(t *testing.T) {
	t.Parallel()

	page, err := os.ReadFile("viewer/live.html")
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{`src="/browser/live-view/boot.js"`, `href="/browser/live-view/live.css"`} {
		if !strings.Contains(string(page), want) {
			t.Errorf("the page does not load %s", want)
		}
	}

	// EVERY SCRIPT AND STYLESHEET IS ONE OF ITS FILES: a script element of any type with
	// no source of the edge's, a style element or a style attribute is inline.
	// THE PAGE HOLDS NO COMMENT, whose ends HTML reads in more ways than one (<!--> ends at
	// once): every element below is one the browser runs.
	if strings.Contains(string(page), "<!--") {
		t.Error("the page holds a comment")
	}

	// NOR ANY ELEMENT WHOSE CONTENTS THE BROWSER NEVER RUNS AS MARKUP (a template, a text
	// area, a noscript), where the required tags could sit inert.
	for _, inert := range []string{"<template", "<textarea", "<noscript", "<xmp", "<plaintext", "<iframe"} {
		if strings.Contains(strings.ToLower(string(page)), inert) {
			t.Errorf("the page holds %s>", inert)
		}
	}

	lower := strings.ToLower(string(page))

	// THE TITLE ENDS BEFORE THEM, so neither is read as its text.
	if i, j := bytes.Index(page, []byte("</title>")), bytes.Index(page, []byte("<link")); i < 0 || j < i {
		t.Error("the page's title does not end before its stylesheet")
	}

	// THE BOOT SCRIPT IS A MODULE, as its imports need, and the stylesheet a stylesheet,
	// each outside any comment.
	for _, want := range []string{`<script type="module" src="/browser/live-view/boot.js"></script>`,
		`<link rel="stylesheet" href="/browser/live-view/live.css">`} {
		// AS THE EDGE SERVES IT, its paths compared as they are written.
		if !strings.Contains(string(page), want) {
			t.Errorf("the page does not carry %s", want)
		}
	}

	// EACH ELEMENT BY ITS OWN ATTRIBUTE (a script's src, a link's href), of that name and
	// not one ending in it (data-src): a source of the edge's own files.
	for element, attribute := range map[string]string{"<script": "src", "<link": "href"} {
		// A PATH ONLY AS THE EDGE SERVES IT, its case as written; an element's name any case.
		own := regexp.MustCompile(`\s(?i:` + attribute + `)="/browser/live-view/(boot\.js|live\.css)"`)

		for rest := string(page); ; {
			i := strings.Index(strings.ToLower(rest), element)
			if i < 0 {
				break
			}

			tag, _, _ := strings.Cut(rest[i:], ">")
			if !own.MatchString(tag) {
				t.Errorf("the page carries a %s whose %s is not one of its own files, which its policy refuses: %s>",
					element[1:], attribute, tag)
			}

			rest = rest[i+len(element):]
		}
	}

	if strings.Contains(lower, "<style") || strings.Contains(lower, "style=") {
		t.Error("the page carries an inline style, which its policy refuses")
	}

	// NOR AN EVENT HANDLER IN AN ATTRIBUTE (on<event>=), NOR A javascript: ADDRESS, both
	// inline script.
	if regexp.MustCompile(`\son[a-z]+\s*=`).MatchString(lower) || strings.Contains(lower, "javascript:") {
		t.Error("the page carries an inline event handler or a javascript: address, which its policy refuses")
	}
}

// THE VIEWER WRITES NO MARKUP: what a guest's page says of itself (its titles and
// addresses) reaches the control plane's origin as text alone, so no script of the viewer
// parses a string as HTML, evaluates one, or stores or logs anything.
func TestTheViewerWritesNoMarkupAndKeepsNothing(t *testing.T) {
	t.Parallel()

	for _, file := range []string{"viewer/boot.js", "viewer/view.js", "viewer/core.js", "js/sdk.js",
		"react-native/protocol.js", "react-native/BilletLiveView.js"} {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}

		for _, banned := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write",
			"eval(", "new Function", "setAttribute(\"style\"", "localStorage", "sessionStorage", "indexedDB",
			"document.cookie", "console."} {
			if strings.Contains(string(body), banned) {
				t.Errorf("%s uses %s", file, banned)
			}
		}
	}
}
