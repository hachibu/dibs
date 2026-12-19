package lock

import (
	"fmt"
	"math"
	"time"
)

// Dur formats a duration rounded to whole seconds.
func Dur(d time.Duration) string {
	if d < 0 {
		d = -d
	}

	return d.Round(time.Second).String()
}

// LeaseText says how much lease a lock has left.
func LeaseText(l Lock) string {
	switch {
	case l.TTLSeconds == 0:
		return "no expiry"
	case l.Expired():
		return "lease expired " + Dur(l.Remaining()) + " ago"
	}

	return Dur(l.Remaining()) + " left"
}

// Describe is a one-line summary of a lock's holder.
func Describe(l Lock) string {
	return fmt.Sprintf("%s (age %s, %s)", l.Owner, Dur(l.Age()), LeaseText(l))
}

// LeaseFrac is the fraction of the lease still remaining (1 when there is no expiry).
func LeaseFrac(l *Lock) float64 {
	if l.TTLSeconds == 0 {
		return 1
	}

	return math.Max(0, float64(l.Remaining())/float64(l.TTL()))
}
