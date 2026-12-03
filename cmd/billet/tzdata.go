package main

// THE ZONE DATABASE TRAVELS WITH THE BINARY (#1321): a schedule's rule is read in the
// deployment's IANA timezone, and a static binary copied to a host without zoneinfo would
// otherwise refuse every zone but UTC, the control plane's every scheduled slot with it.
import _ "time/tzdata"
