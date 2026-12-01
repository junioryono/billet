package nodeapi

import "testing"

// A GATEWAY IS PASSED TO A GUEST ONLY IN A GATEWAY'S SHAPE (#744): its host, port and host
// key land in the guest's metadata and a line of its log, so a value with a shell's or a
// terminal's characters in it, or a key that is not an OpenSSH fingerprint, is not passed on.
func TestAnSSHAttachSpecIsAGatewaysShapeOrNothing(t *testing.T) {
	t.Parallel()

	const key = "SHA256:47DEQpj8HBSa+/TImW+5JCeuQeRkm5NMpJWZG3hSuFU"

	good := SSHAttachSpec{Host: "ci.example.com", Port: 2222, HostKey: key}

	for name, spec := range map[string]SSHAttachSpec{
		"a name":        good,
		"an address":    {Host: "203.0.113.7", Port: 22, HostKey: key},
		"an IPv6 one":   {Host: "2001:db8::1", Port: 2222, HostKey: key},
		"the last port": {Host: "ci.example.com", Port: 65535, HostKey: key},
	} {
		if !spec.Valid() {
			t.Errorf("%s: %+v refused", name, spec)
		}
	}

	for name, spec := range map[string]SSHAttachSpec{
		"no host":           {Port: 2222, HostKey: key},
		"a shell's host":    {Host: "ci.example.com;reboot", Port: 2222, HostKey: key},
		"a newline":         {Host: "ci.example.com\nx", Port: 2222, HostKey: key},
		"an escape":         {Host: "ci\x1b[2Jexample.com", Port: 2222, HostKey: key},
		"no port":           {Host: "ci.example.com", HostKey: key},
		"past the ports":    {Host: "ci.example.com", Port: 65536, HostKey: key},
		"no key":            {Host: "ci.example.com", Port: 2222},
		"an MD5 key":        {Host: "ci.example.com", Port: 2222, HostKey: "MD5:" + key[7:]},
		"a short key":       {Host: "ci.example.com", Port: 2222, HostKey: key[:40]},
		"a key with spaces": {Host: "ci.example.com", Port: 2222, HostKey: key[:42] + " "},
	} {
		if spec.Valid() {
			t.Errorf("%s: %+v accepted", name, spec)
		}
	}

	var none *SSHAttachSpec
	if none.Valid() {
		t.Error("no spec is valid")
	}
}
