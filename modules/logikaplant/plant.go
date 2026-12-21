// Package logikaplant turns on one of the bugs planted for Logika's demo (logika-demo/run.sh), each behind
// LOGIKA_PLANT; it is never set in production.
package logikaplant

import "os"

// Planted reports whether LOGIKA_PLANT names this bug.
func Planted(bug string) bool {
	return os.Getenv("LOGIKA_PLANT") == bug
}
