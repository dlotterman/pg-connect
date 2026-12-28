//go:build harness && race

package netstack

// raceEnabled: the stall probe reads gVisor's endpoints without their locks,
// which the race detector reports by design.
const raceEnabled = true
