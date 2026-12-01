package firecracker

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"
)

// minPageReportingVersion is the first Firecracker whose balloon takes
// free_page_reporting (v1.14.0, #5491). An older VMM refuses the field, so every
// launch on its host would fail at configuration.
var minPageReportingVersion = [3]int{1, 14, 0}

// pageReportingVersionTimeout bounds the one `firecracker --version` a start runs.
const pageReportingVersionTimeout = 10 * time.Second

// firecrackerVersion is a release's number and whatever follows it, a prerelease's
// suffix such as "-rc.1" included.
var firecrackerVersion = regexp.MustCompile(`\bv(\d+)\.(\d+)\.(\d+)(\S*)`)

// balloon is the device every guest gets on a node with free page reporting
// (#753): left at zero, since the point is the guest giving freed pages back,
// never the host taking them; statistics off, since nothing billet decides may
// read what a guest's driver says. Hinting stays off: Firecracker marks it a
// developer preview that can free a page the guest has already taken back.
func balloon() map[string]any {
	return map[string]any{
		"amount_mib":               0,
		"deflate_on_oom":           true,
		"stats_polling_interval_s": 0,
		"free_page_reporting":      true,
	}
}

// RequirePageReporting refuses a provider asked for free page reporting whose
// installed VMM would refuse the balloon's field, so every launch would fail at its
// configuration; a provider not asked refuses nothing. It asks the binary the jailer
// is given (execPath, resolved at construction), never the configured link, which may
// have moved since. A version line it cannot read is refused rather than guessed new
// enough, and so is a prerelease of the minimum, which comes before its release.
func (p *Provider) RequirePageReporting(ctx context.Context) error {
	if !p.cfg.FreePageReporting {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, pageReportingVersionTimeout)
	defer cancel()

	out, err := p.run(ctx, p.execPath, []string{"--version"})
	if err != nil {
		return fmt.Errorf("node.firecracker.free_page_reporting is on, and %s would not "+
			"report its version: %w", p.execPath, err)
	}

	line := firstLine(string(out))

	m := firecrackerVersion.FindStringSubmatch(line)
	if m == nil {
		return fmt.Errorf("node.firecracker.free_page_reporting is on, and %s reported a "+
			"version billet cannot read (%q), so it cannot tell whether the VMM takes it",
			p.execPath, line)
	}

	var got [3]int
	for i := range got {
		if got[i], err = strconv.Atoi(m[i+1]); err != nil {
			return fmt.Errorf("node.firecracker.free_page_reporting is on, and %s reported a "+
				"version billet cannot read (%q): %w", p.execPath, line, err)
		}
	}

	order := slices.Compare(got[:], minPageReportingVersion[:])
	if order < 0 || (order == 0 && m[4] != "") {
		return fmt.Errorf("node.firecracker.free_page_reporting is on, and %s is %s: free page "+
			"reporting needs Firecracker v%d.%d.%d or later", p.execPath, line,
			minPageReportingVersion[0], minPageReportingVersion[1], minPageReportingVersion[2])
	}

	return nil
}
