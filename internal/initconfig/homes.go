package initconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/junioryono/billet/internal/config"
)

// The outputs the root module, and a hybrid root that composes the homes, declare for
// server.workspaces.homes.efs (#1184).
const (
	HomesOutputFileSystemID  = "homes_file_system_id"
	HomesOutputRegion        = "homes_region"
	HomesOutputClientRoleARN = "homes_client_role_arn"
)

// ParseHomesOutput reads the EFS homes block from `terraform output -json`, every field by
// name, so an operator never copies an id by hand. An empty output is a root whose
// enable_homes is off, said as such.
func ParseHomesOutput(raw []byte) (config.EFSHomesConfig, error) {
	var doc map[string]struct {
		Value any `json:"value"`
	}

	if err := json.Unmarshal(raw, &doc); err != nil {
		return config.EFSHomesConfig{}, fmt.Errorf("--terraform-output: not the JSON `terraform output -json` "+
			"writes: %w", err)
	}

	var e config.EFSHomesConfig

	// IN A FIXED ORDER, so a refusal names the same output every run.
	for _, f := range []struct {
		name string
		dst  *string
	}{
		{HomesOutputFileSystemID, &e.FileSystemID}, {HomesOutputRegion, &e.Region},
		{HomesOutputClientRoleARN, &e.ClientRoleARN},
	} {
		entry, ok := doc[f.name]
		if !ok {
			return config.EFSHomesConfig{}, fmt.Errorf("--terraform-output: no output named %q, so this root does "+
				"not export the homes; re-export billet's module's homes_* outputs as its own", f.name)
		}

		s, ok := entry.Value.(string)
		switch {
		case !ok:
			return config.EFSHomesConfig{}, fmt.Errorf("--terraform-output: output %q is not a string; save "+
				"`terraform output -json` again after an apply", f.name)
		case strings.TrimSpace(s) == "":
			return config.EFSHomesConfig{}, fmt.Errorf("--terraform-output: output %q is empty, so this root "+
				"was applied with enable_homes off; set enable_homes = true, apply, and save its outputs again",
				f.name)
		}

		*f.dst = strings.TrimSpace(s)
	}

	return e, nil
}

// HomesBlock renders the homes: block, which goes under server.workspaces, for backend,
// with e's EFS fields for efs and c's CephFS fields for cephfs, checked as Load checks
// it: a block billet would refuse is never printed.
func HomesBlock(backend string, e *config.EFSHomesConfig, c *config.CephFSHomesConfig) (string, error) {
	h := config.HomesConfig{Backend: backend}

	switch backend {
	case config.HomesEFS:
		switch {
		case e == nil:
			return "", errors.New("an efs homes block needs its file system, region and client role")
		case c != nil:
			return "", errors.New("an efs homes block names no CephFS volume")
		}

		if errs := config.CheckEFSHomes(*e); len(errs) > 0 {
			return "", errors.Join(errs...)
		}

		h.EFS = e
	case config.HomesCephFS:
		switch {
		case e != nil:
			return "", errors.New("a cephfs homes block names no EFS file system")
		case c == nil:
			return "", errors.New("a cephfs homes block needs its volume and group, which the control plane " +
				"provisions every home in")
		}

		if errs := config.CheckCephFSHomes(*c, ""); len(errs) > 0 {
			return "", errors.Join(errs...)
		}

		h.CephFS = c
	default:
		return "", fmt.Errorf("%q is not a homes backend: %s or %s", backend, config.HomesCephFS, config.HomesEFS)
	}

	doc := map[string]any{"homes": h}

	out, err := yaml.Marshal(doc)
	if err != nil {
		return "", err
	}

	return string(out), nil
}
