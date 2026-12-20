package main

import (
	"errors"
	"flag"
	"io"
	"reflect"
	"slices"
	"strings"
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
		{
			"key then command",
			[]string{"locks/a", "--", "echo", "hi"},
			"locks/a",
			[]string{"echo", "hi"},
			0,
			0,
		},
		{
			"flags before key",
			[]string{"-n", "3", "--ttl", "5m", "locks/a", "--", "x"},
			"locks/a",
			[]string{"x"},
			5 * time.Minute,
			3,
		},
		{
			"flags after key",
			[]string{"locks/a", "-n", "3", "--ttl", "5m", "--", "x"},
			"locks/a",
			[]string{"x"},
			5 * time.Minute,
			3,
		},
		{
			"flags on both sides",
			[]string{"--ttl", "1m", "locks/a", "-n", "2", "--", "x"},
			"locks/a",
			[]string{"x"},
			time.Minute,
			2,
		},
		{"just a key", []string{"locks/a"}, "locks/a", nil, 0, 0},
		{"old -k flag", []string{"-k", "locks/a", "--", "x"}, "locks/a", []string{"x"}, 0, 0},
		{
			"command flags are left alone",
			[]string{"locks/a", "--", "ls", "-n", "3"},
			"locks/a",
			[]string{"ls", "-n", "3"},
			0,
			0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parse(t, tc.args...)
			if got.err != nil {
				t.Fatal(got.err)
			}

			sameRest := reflect.DeepEqual(got.rest, tc.rest) ||
				len(got.rest) == 0 && len(tc.rest) == 0
			if got.key != tc.key || got.ttl != tc.ttl || got.n != tc.n || !sameRest {
				t.Fatalf("got key=%q rest=%q ttl=%s n=%d; want key=%q rest=%q ttl=%s n=%d",
					got.key, got.rest, got.ttl, got.n, tc.key, tc.rest, tc.ttl, tc.n)
			}
		})
	}
}

func TestParseWithKeyNeedsAKey(t *testing.T) {
	cases := [][]string{
		nil,
		{"--ttl", "1m"},
		{"--", "echo", "hi"},
		{"-n", "2", "--", "echo", "hi"},
		{""},
		{"", "--", "x"},
	}
	for _, args := range cases {
		if got := parse(t, args...); !errors.Is(got.err, errNoKey) {
			t.Fatalf("args %q: err = %v, want errNoKey", args, got.err)
		}
	}
}

// fuzzFlags builds a flag set like the real one, minus the key flag.
func fuzzFlags() (*flag.FlagSet, *string) {
	var (
		k string
		n int
		d time.Duration
		s string
		w bool
	)

	fs := flag.NewFlagSet("fuzz", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.IntVar(&n, "n", 0, "")
	fs.IntVar(&n, "slots", 0, "")
	fs.DurationVar(&d, "ttl", 0, "")
	fs.StringVar(&s, "o", "", "")
	fs.BoolVar(&w, "wait", false, "")

	return fs, &k
}

func FuzzParseWithKey(f *testing.F) {
	valueFlags := map[string]bool{"n": true, "slots": true, "ttl": true, "o": true}

	f.Add("build -ttl 5m", "make test")
	f.Add("-n 3 build", "")
	f.Add("build --slots=2", "-n 9 -x")
	f.Add("--", "build")
	f.Add("", "")
	f.Add("-n", "")
	f.Add("-n 0x10 key", "--")
	f.Add("key -n 99999999999999999999", "")
	f.Add("- key", "-ttl 1s")
	f.Add("-wait", "-wait")

	f.Fuzz(func(t *testing.T, head, tail string) {
		headArgs, tailArgs := strings.Split(head, " "), strings.Split(tail, " ")
		if head == "" {
			headArgs = nil
		}

		if tail == "" {
			tailArgs = nil
		}

		args := append(append(slices.Clone(headArgs), "--"), tailArgs...)

		fs, k := fuzzFlags()

		key, rest, err := parseWithKey(fs, args, k)
		if err != nil {
			return
		}

		if key == "" {
			t.Fatalf("empty key from %q", args)
		}

		if strings.HasPrefix(key, "-") && key != "-" {
			t.Fatalf("flag %q returned as key from %q", key, args)
		}

		// Skip inputs where our own "--" could be a flag's value or a head token.
		if slices.Contains(headArgs, "--") {
			return
		}

		if n := len(headArgs); n > 0 && valueFlags[strings.TrimLeft(headArgs[n-1], "-")] {
			return
		}

		if !slices.Equal(rest[max(0, len(rest)-len(tailArgs)):], tailArgs) {
			t.Fatalf("args after -- changed: got rest %q for %q", rest, args)
		}
	})
}
