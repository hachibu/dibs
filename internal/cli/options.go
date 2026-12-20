package cli

import "time"

// Options are the flags the commands share.
type Options struct {
	Owner   string
	TTL     time.Duration
	Wait    bool
	Timeout time.Duration
	Force   bool
	Prefix  string
	Argv    []string // run: the command
	Slots   int      // > 0: treat the key as a semaphore with this many slots
}
