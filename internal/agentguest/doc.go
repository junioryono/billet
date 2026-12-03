// Package agentguest is the guest's half of a workspace agent's authentication
// (#513): mounting the owner's credential home its receiver was handed, with the
// agents' directories in it, and answering git for the repository token its receiver
// holds (#1191). Only `billet guest` imports it; the words both halves share are
// internal/agentauth.
//
// IT RUNS IN THE GUEST AND TRUSTS WHAT IT IS HANDED ONLY FOR WHAT THE NODE PUT THERE:
// every document is parsed strictly and validated before anything acts on it, and
// nothing here writes a secret anywhere but the one place it is for (the kernel's mount
// call, or the helper's stdout).
package agentguest
