//go:build !race

package fleetops

// raceBuild says this test binary was built with -race, which slows what a bound
// measures by about ten times.
const raceBuild = false
