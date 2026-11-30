// Command openapigen writes internal/api/openapi.json, the control plane API's
// OpenAPI document, from internal/api's routes and the Go types they answer with
// (ADR-034). The app's client is generated from that document.
//
// COMMITTED RATHER THAN BUILT AT RELEASE TIME, as internal/notices is: the
// binary embeds the file and serves it at /api/v1/openapi.json. The test beside
// this file regenerates it and fails when the committed file differs, so a type
// cannot change without the document changing with it.
//
// Run it from the repository's root:
//
//	go run ./scripts/openapigen
package main

import (
	"fmt"
	"os"

	"github.com/junioryono/billet/internal/api/apischema"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "openapigen: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	body, err := apischema.Generate(".")
	if err != nil {
		return err
	}

	return os.WriteFile(apischema.Committed, body, 0o600)
}
