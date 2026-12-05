package hosttype

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dmi writes a DMI directory holding the fields given; a field given as nil is a
// directory where the file should be, so its read fails.
func dmi(t *testing.T, fields map[string]*string) string {
	t.Helper()
	dir := t.TempDir()
	for name, value := range fields {
		path := filepath.Join(dir, name)
		if value == nil {
			if err := os.Mkdir(path, 0o755); err != nil {
				t.Fatal(err)
			}

			continue
		}
		if err := os.WriteFile(path, []byte(*value), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func s(v string) *string { return &v }

// THREE ANSWERS, and could-not-tell is never not-EC2: a failed read of an EC2 host's
// type would otherwise read as "not EC2", and a nested host would be sized as if it
// cost nothing.
func TestAHostIsEC2NotEC2OrCouldNotTell(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		fields map[string]*string
		want   Answer
	}{
		// AS A NESTED m8i.xlarge AND A METAL HOST REPORTED THEMSELVES (the bare-metal
		// hosts record, 2026-12-05).
		"nested": {map[string]*string{"sys_vendor": s("Amazon EC2\n"), "product_name": s("m8i.xlarge\n")},
			Answer{Kind: EC2, Type: "m8i.xlarge"}},
		"metal": {map[string]*string{"sys_vendor": s("Amazon EC2\n"), "product_name": s("m8i.metal-48xl\n")},
			Answer{Kind: EC2, Type: "m8i.metal-48xl"}},
		"another vendor": {map[string]*string{"sys_vendor": s("QEMU\n"), "product_name": s("Standard PC\n")},
			Answer{Kind: NotEC2}},
		"no dmi":         {map[string]*string{}, Answer{Kind: NotEC2}},
		"vendor unread":  {map[string]*string{"sys_vendor": nil}, Answer{}},
		"product unread": {map[string]*string{"sys_vendor": s("Amazon EC2\n"), "product_name": nil}, Answer{}},
		"product absent": {map[string]*string{"sys_vendor": s("Amazon EC2\n")}, Answer{}},
		"product not a type": {map[string]*string{"sys_vendor": s("Amazon EC2\n"),
			"product_name": s("Not Specified\n")}, Answer{}},
		// A TYPE'S SHAPE PAST THE BOUND: read whole, it would be a type; cut at the bound,
		// it would be another; so it is neither.
		// AT THE BOUND EXACTLY, it is read whole.
		"product at the bound": {map[string]*string{"sys_vendor": s("Amazon EC2\n"),
			"product_name": s("m8i." + strings.Repeat("x", maxField-4))},
			Answer{Kind: EC2, Type: "m8i." + strings.Repeat("x", maxField-4)}},
		"product too long": {map[string]*string{"sys_vendor": s("Amazon EC2\n"),
			"product_name": s("m8i." + strings.Repeat("x", maxField))}, Answer{}},
	} {
		got := read(dmi(t, c.fields))
		if got.Kind != c.want.Kind || got.Type != c.want.Type {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
		if got.Kind == Unknown && got.Reason == "" {
			t.Errorf("%s: could not tell, and says no reason", name)
		}
	}
}
