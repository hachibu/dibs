package cli

import "time"

// Options are the flags the commands share.
type Options struct {
	Owner   string
	TTL     time.Duration
	Wait    bool
	Timeout time.Duration
	Poll    time.Duration
	Force   bool
	Prefix  string
	Share   bool     // run: publish the command and its recent output for `watch`
	Argv    []string // run: the command
}
