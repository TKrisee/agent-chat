package runner

import "time"

// One rule covers every provider: a turn that sends no output for the stall
// window is stopped and reported as stalled, and the Lead decides what next.
// The CLIs time out their own API streams and tools; the window only has to
// outlast the longest tool the app grants: a one-hour check that waited
// 10 minutes for its turn.
const defaultStallTimeout = time.Hour + 15*time.Minute

const stallDetail = "Slop Machine stopped the turn after the provider sent no output"
