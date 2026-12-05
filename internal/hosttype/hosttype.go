// Package hosttype says whether this host is an EC2 instance, and of which type, as its
// own firmware tables say: on a Nitro instance the kernel's DMI names the vendor
// "Amazon EC2" and the product as the instance type, read locally, with no network and
// no credential (#1030). A node uses it to hold back what a nested-virtualisation type
// was measured to cost, and `billet check` to say when a type was never measured.
//
// Three answers: an EC2 instance of a type; not an EC2 instance (a vendor that is not
// Amazon's, or a host with no DMI at all, as a Mac has); and could not tell, a read that
// failed or an EC2 vendor beside a product that names no type. Could-not-tell is never
// read as not EC2. A leaf: the standard library only, since sysfs is a pseudo-filesystem
// regularfile refuses by design.
package hosttype

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Kind is what a reading found. The zero value is could-not-tell.
type Kind int

const (
	// Unknown is a reading that could not tell.
	Unknown Kind = iota
	// NotEC2 is a host whose firmware names another vendor, or none.
	NotEC2
	// EC2 is an EC2 instance of the type Answer.Type names.
	EC2
)

// Answer is one reading.
type Answer struct {
	Kind Kind
	// Type is the instance type, for EC2.
	Type string
	// Reason says why a reading could not tell.
	Reason string
}

// ec2Vendor is the vendor a Nitro instance's DMI names.
const ec2Vendor = "Amazon EC2"

// maxField bounds one DMI field: each is a line of a few dozen bytes.
const maxField = 256

// instanceType is the shape of an EC2 instance type (`m8i.xlarge`, `m8i.metal-48xl`,
// `u-6tb1.metal`), and nothing else a product name could hold.
var instanceType = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z0-9-]+$`)

// Read reads this host's answer from the kernel's DMI.
func Read() Answer { return read("/sys/class/dmi/id") }

func read(dir string) Answer {
	vendor, err := field(dir, "sys_vendor")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// NO FIRMWARE TABLE NAMES A VENDOR: a Mac, or a VM given no DMI. An EC2 instance
		// always has one, so this is a positive answer, not a read that failed.
		return Answer{Kind: NotEC2}
	case err != nil:
		return Answer{Reason: err.Error()}
	case vendor != ec2Vendor:
		return Answer{Kind: NotEC2}
	}

	product, err := field(dir, "product_name")
	switch {
	case err != nil:
		return Answer{Reason: "the host is an EC2 instance and its type could not be read: " + err.Error()}
	case !instanceType.MatchString(product):
		return Answer{Reason: fmt.Sprintf("the host is an EC2 instance and its DMI product (%d bytes) names no "+
			"instance type", len(product))}
	}

	return Answer{Kind: EC2, Type: product}
}

// field reads one DMI field, trimmed of the newline the kernel ends it with.
func field(dir, name string) (string, error) {
	path := filepath.Join(dir, name)
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxField+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("read %s: %w", path, err)
	case len(b) > maxField:
		return "", fmt.Errorf("%s is longer than %d bytes", path, maxField)
	}

	return strings.TrimSpace(string(b)), nil
}
