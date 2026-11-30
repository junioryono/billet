package jobrecord

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// WithheldFromReaders is every member of a Record a person authorised for the
// job's repository is not shown (ADR-034), as dotted paths through objects and
// the arrays between them, each because it can belong to another job, names the
// deployment's own machinery rather than the job, or is the operator's alone:
//
//   - run_id is the run the lease was assigned, which for a pooled lease can be
//     another repository's job; github_run_id, the run that started, is kept;
//   - request_id is GitHub's runner request id of that assignment;
//   - launch_incarnation and holder_incarnation name node processes;
//   - window is an operator's question about a span of the series, which the
//     API does not ask;
//   - a test case's message is what the job wrote to a file past GitHub's
//     masking, which can hold a secret a test printed (guestreport.CaseResult).
//
// THE ONE LIST: the API's encoding and the schema generator both read it, so
// what is withheld and what the schema says is withheld cannot drift apart.
var WithheldFromReaders = []string{
	"run_id", "request_id", "launch_incarnation", "holder_incarnation", "window",
	"tests.results.suites.cases.message",
}

// ForRepositoryReader is the record as a person authorised for its repository
// is shown it: every member but WithheldFromReaders, as one JSON object.
func (r Record) ForRepositoryReader() (json.RawMessage, error) {
	whole, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("encode the job record: %w", err)
	}

	// NUMBERS KEPT AS WRITTEN: a counter past 2^53 read back as a float would be
	// another number.
	dec := json.NewDecoder(bytes.NewReader(whole))
	dec.UseNumber()

	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("read the job record back: %w", err)
	}

	for _, path := range WithheldFromReaders {
		withhold(doc, strings.Split(path, "."))
	}

	out, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("encode the job record for a reader: %w", err)
	}

	return out, nil
}

// withhold deletes the member path names under v, through every element of an
// array on the way.
func withhold(v any, path []string) {
	switch x := v.(type) {
	case map[string]any:
		if len(path) == 1 {
			delete(x, path[0])

			return
		}
		withhold(x[path[0]], path[1:])
	case []any:
		for _, e := range x {
			withhold(e, path)
		}
	}
}
