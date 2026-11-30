package jobrecord

import (
	"encoding/json"
	"fmt"
)

// WithheldFromReaders is every member of a Record a person authorised for the
// job's repository is not shown (ADR-034), each because it can belong to
// another job or names the deployment's own machinery rather than the job:
//
//   - run_id is the run the lease was assigned, which for a pooled lease can be
//     another repository's job; github_run_id, the run that started, is kept;
//   - request_id is GitHub's runner request id of that assignment;
//   - launch_incarnation and holder_incarnation name node processes;
//   - window is an operator's question about a span of the series, which the
//     API does not ask.
//
// THE ONE LIST: the API's encoding and the schema generator both read it, so
// what is withheld and what the schema says is withheld cannot drift apart.
var WithheldFromReaders = []string{"run_id", "request_id", "launch_incarnation", "holder_incarnation", "window"}

// ForRepositoryReader is the record as a person authorised for its repository
// is shown it: every member but WithheldFromReaders, as one JSON object.
func (r Record) ForRepositoryReader() (json.RawMessage, error) {
	whole, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("encode the job record: %w", err)
	}

	var members map[string]json.RawMessage
	if err := json.Unmarshal(whole, &members); err != nil {
		return nil, fmt.Errorf("read the job record back: %w", err)
	}

	for _, k := range WithheldFromReaders {
		delete(members, k)
	}

	out, err := json.Marshal(members)
	if err != nil {
		return nil, fmt.Errorf("encode the job record for a reader: %w", err)
	}

	return out, nil
}
