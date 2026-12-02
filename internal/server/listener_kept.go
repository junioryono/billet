package server

import "time"

// KeptAssignmentUrgency is how long after billet received a direct assignment no runner
// has taken that its tier buys a runner for it ahead of the admission order (#950,
// ADR-045). GitHub cancels such an assignment five minutes after it made it
// (assignment-protocol.md U4), a runner must register before then to be given it
// (U9), and GitHub took a median 37 s and a p90 of 121 s from a runner's registration
// to giving it a job on the reference deployment's week to 2026-11-30, behind a
// launch of 30 to 65 s on a busy node (#708). Two minutes leaves three for the
// purchase, the launch and the pairing.
const KeptAssignmentUrgency = 2 * time.Minute
