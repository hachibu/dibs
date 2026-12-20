package main

import (
	"errors"
	"flag"
	"io"
	"reflect"
	"testing"
	"time"
)

type parsed struct {
	key  string
	rest []string
	ttl  time.Duration
	n    int
	err  error
}

func parse(t *testing.T, args ...string) parsed {
	t.Helper()

	var (
		k string
		p parsed
	)

	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&k, "k", "", "")
	fs.DurationVar(&p.ttl, "ttl", 0, "")
	fs.IntVar(&p.n, "n", 0, "")

	p.key, p.rest, p.err = parseWithKey(fs, args, &k)

	return p
}

func TestParseWithKey(t *testing.T) {
	cases := []struct {
		name string
		args []string
		key  string
		rest []string
		ttl  time.Duration
		n    int
	}{
		{"key then command", []string{"locks/a", "--", "echo", "hi"}, "locks/a", []string{"echo", "hi"}, 0, 0},
		{"flags before key", []string{"-n", "3", "--ttl", "5m", "locks/a", "--", "x"}, "locks/a", []string{"x"}, 5 * time.Minute, 3},
		{"flags after key", []string{"locks/a", "-n", "3", "--ttl", "5m", "--", "x"}, "locks/a", []string{"x"}, 5 * time.Minute, 3},
		{"flags on both sides", []string{"--ttl", "1m", "locks/a", "-n", "2", "--", "x"}, "locks/a", []string{"x"}, time.Minute, 2},
		{"just a key", []string{"locks/a"}, "locks/a", nil, 0, 0},
		{"old -k flag", []string{"-k", "locks/a", "--", "x"}, "locks/a", []string{"x"}, 0, 0},
		{"command flags are left alone", []string{"locks/a", "--", "ls", "-n", "3"}, "locks/a", []string{"ls", "-n", "3"}, 0, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parse(t, tc.args...)
			if got.err != nil {
				t.Fatal(got.err)
			}

			sameRest := reflect.DeepEqual(got.rest, tc.rest) || len(got.rest) == 0 && len(tc.rest) == 0
			if got.key != tc.key || got.ttl != tc.ttl || got.n != tc.n || !sameRest {
				t.Fatalf("got key=%q rest=%q ttl=%s n=%d; want key=%q rest=%q ttl=%s n=%d",
					got.key, got.rest, got.ttl, got.n, tc.key, tc.rest, tc.ttl, tc.n)
			}
		})
	}
}

func TestParseWithKeyNeedsAKey(t *testing.T) {
	for _, args := range [][]string{nil, {"--ttl", "1m"}, {"--", "echo", "hi"}, {"-n", "2", "--", "echo", "hi"}} {
		if got := parse(t, args...); !errors.Is(got.err, errNoKey) {
			t.Fatalf("args %q: err = %v, want errNoKey", args, got.err)
		}
	}
}
