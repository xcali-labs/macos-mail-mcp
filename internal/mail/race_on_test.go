//go:build race

package mail

// raceDetector says whether the tests run under the race detector, which makes
// code several times slower. Time limits in tests allow for it.
const raceDetector = true
