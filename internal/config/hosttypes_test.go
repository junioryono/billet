package config

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// probeTableHeading is the record's section whose table lists every nested type a probe
// proved, one row each, the type and the probe's date in its first two cells.
const probeTableHeading = "## Nested-virtualisation types a probe proved"

// probedRow is one row of the record's probe table: the day, what the host holds for
// itself, and what it offers its guests.
type probedRow struct {
	date                string
	holdVCPU, holdGiB   int
	offerVCPU, offerGiB int
}

// probedRows reads the record's probe table, by type.
func probedRows(t *testing.T) map[string]probedRow {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", HostTypesRecord))
	if err != nil {
		t.Fatalf("read the record: %v", err)
	}
	_, section, ok := strings.Cut(string(body), "\n"+probeTableHeading+"\n")
	if !ok {
		t.Fatalf("%s has no section %q", HostTypesRecord, probeTableHeading)
	}
	if end := strings.Index(section, "\n## "); end >= 0 {
		section = section[:end]
	}
	row := regexp.MustCompile("^\\| `([a-z0-9.-]+)` \\| (\\d{4}-\\d{2}-\\d{2}) \\| \\d+, \\d+ GiB \\| " +
		"(\\d+) vCPU, (\\d+) GiB \\| (\\d+) vCPU, (\\d+) GiB \\|")
	rows := map[string]probedRow{}
	for line := range strings.SplitSeq(section, "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		m := row.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("a row of the record's probe table is not one this test reads: %s", line)
		}
		if _, twice := rows[m[1]]; twice {
			t.Fatalf("the record lists %s twice", m[1])
		}
		n := func(i int) int {
			v, err := strconv.Atoi(m[i])
			if err != nil {
				t.Fatalf("%s: %v", line, err)
			}

			return v
		}
		rows[m[1]] = probedRow{date: m[2], holdVCPU: n(3), holdGiB: n(4), offerVCPU: n(5), offerGiB: n(6)}
	}

	return rows
}

// A NESTED TYPE IS ACCEPTED ONLY ON A PROBE THE RECORD HOLDS, and the record lists no
// probe the table forgot: each nested entry's type, date, held share and offer are a row
// of the record's probe table, and each row is an entry.
func TestEveryProbedTypeIsRecorded(t *testing.T) {
	t.Parallel()
	rows := probedRows(t)
	for _, h := range ProbedNestedTypes() {
		r, ok := rows[h.Name]
		vcpu, memory := h.Offers()
		switch {
		case !ok:
			t.Errorf("%s is accepted on a probe of %s that %s does not list", h.Name, h.Probed, HostTypesRecord)
		case r.date != h.Probed:
			t.Errorf("%s was probed on %s by the table and on %s by the record", h.Name, h.Probed, r.date)
		case ByteSize(r.holdGiB)*GiB != h.ReserveMemory || r.holdVCPU != h.ReserveVCPU:
			t.Errorf("%s holds back %d vCPU and %s by the table, and %d vCPU and %d GiB by the record", h.Name,
				h.ReserveVCPU, h.ReserveMemory, r.holdVCPU, r.holdGiB)
		case ByteSize(r.offerGiB)*GiB != memory || r.offerVCPU != vcpu:
			t.Errorf("%s offers %d vCPU and %s by the table, and %d vCPU and %d GiB by the record", h.Name, vcpu,
				memory, r.offerVCPU, r.offerGiB)
		}
		delete(rows, h.Name)
	}
	for name, r := range rows {
		t.Errorf("the record lists a probe of %s on %s that no HostType accepts", name, r.date)
	}
}

// EVERY MEASURED TYPE IS WELL FORMED: named as EC2 names it, of a known architecture and
// a size, nested exactly when it is not .metal, a nested one dated and leaving its guests
// something, and none listed twice.
func TestEveryHostTypeIsWellFormed(t *testing.T) {
	t.Parallel()
	var names []string
	for _, h := range hostTypes {
		if slices.Contains(names, h.Name) {
			t.Errorf("%s is listed twice", h.Name)
		}
		names = append(names, h.Name)
		if !regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z0-9-]+$`).MatchString(h.Name) || !h.Arch.Valid() ||
			h.VCPU <= 0 || h.Memory <= 0 {
			t.Errorf("%+v is not a type of a known architecture and a size", h)
		}
		if h.Nested == MetalType(h.Name) {
			t.Errorf("%s says nested %v", h.Name, h.Nested)
		}
		if !h.Nested {
			if h.Probed != "" || h.ReserveVCPU != 0 || h.ReserveMemory != 0 {
				t.Errorf("%s is metal and carries a probe or a reserve", h.Name)
			}

			continue
		}
		if _, err := time.Parse(time.DateOnly, h.Probed); err != nil {
			t.Errorf("%s's probe date %q: %v", h.Name, h.Probed, err)
		}
		if h.Arch != ArchX64 {
			t.Errorf("%s is nested and %s; EC2 offers nested virtualisation on Intel types alone", h.Name, h.Arch)
		}
		if vcpu, memory := h.Offers(); vcpu <= 0 || memory <= 0 || memory%GiB != 0 {
			t.Errorf("%s offers %d vCPU and %s; want something left, in whole GiB", h.Name, vcpu, memory)
		}
	}
}
