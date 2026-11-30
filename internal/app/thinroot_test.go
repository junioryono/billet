package app

import (
	"github.com/junioryono/billet/internal/provider/firecracker"
	"github.com/junioryono/billet/internal/store/ceph"
	"github.com/junioryono/billet/internal/thinroot"
)

// A THIN ROOT DISK IS A FIRECRACKER ROOT DISK, AND THE CEPH STORE IS WHAT IT ASKS,
// each by its methods, so the provider imports neither and this package, which wires
// them, is where it is proved.
var (
	_ firecracker.RootDisk = (*thinroot.Disk)(nil)
	_ thinroot.Store       = (*ceph.Client)(nil)
)
