//go:build !race

package extract

// raceEnabled reports whether the binary was built with -race.
const raceEnabled = false
