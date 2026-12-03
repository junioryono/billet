package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// THE BINARY CARRIES ITS OWN ZONE DATABASE (#1321): a non-UTC zone loads with ZONEINFO unset,
// and the binary's own files import time/tzdata, so a host without zoneinfo, which this
// machine's own database would otherwise hide, still reads every schedule's zone.
func TestTheBinaryCarriesItsOwnZoneDatabase(t *testing.T) {
	t.Setenv("ZONEINFO", "")

	for _, zone := range []string{"Europe/London", "America/Los_Angeles", "Asia/Kolkata"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Errorf("loading %s with ZONEINFO unset: %v", zone, err)

			continue
		}

		if _, offset := time.Date(2026, 7, 1, 12, 0, 0, 0, loc).Zone(); offset == 0 {
			t.Errorf("%s read as UTC in July", zone)
		}
	}

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}

	fset := token.NewFileSet()
	embedded := false

	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}

		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}

		f, err := parser.ParseFile(fset, name, src, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}

		for _, imp := range f.Imports {
			if path, err := strconv.Unquote(imp.Path.Value); err == nil && path == "time/tzdata" {
				embedded = true
			}
		}
	}

	if !embedded {
		t.Error("no file of the binary imports time/tzdata, so a host without zoneinfo reads no zone but UTC")
	}
}
