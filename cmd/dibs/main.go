// dibs: a global mutex backed by S3 conditional writes.
// The commands are minimal and scriptable; `dibs watch` is the full-screen, animated one.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime/debug"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/cli"
	dibsconfig "github.com/hachibu/dibs/internal/config"
	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/tui"
)

// version is set at build time: go build -ldflags "-X main.version=v1.2.3" ./cmd/dibs
// Without it, the module version embedded by `go install ...@vX.Y.Z` is used.
var version = ""

func buildVersion() string {
	if version != "" {
		return version
	}

	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}

	return "dev"
}

const usage = `usage: dibs <acquire|release|status|renew> KEY [flags]
       dibs run KEY [flags] -- COMMAND [ARGS...]
       dibs <list|watch|init|version> [flags]

KEY names the lock, e.g. deploy. Flags can go before or after it.

  -b BUCKET     S3 bucket (default: the one saved by init)
  -o OWNER      who you are (default: git user.email, then user.name, then user@host)
  --ttl D       acquire/renew: lease length, e.g. 5m; an expired lock can be taken over
  --wait        acquire: keep retrying until the lock is free
  --timeout D   acquire --wait: give up after this long
  --force       release/renew: act on a lock owned by someone else
  -p PREFIX     list/watch: only show keys with this prefix (default: all)
  --slots N, -n N
                acquire/run/release/renew/status: treat the key as a semaphore
                with N slots, so up to N holders at once

acquire  take the lock (exit 1 if held)       release  drop it
run      acquire, run COMMAND, release; exits with COMMAND's exit code. The lease
         (default 5m) renews while it runs, and your terminal stays attached.
status   exit 0 if free, 1 if held (--slots: if any slot is free)
list     show all locks under -p
renew    restart the lease                    init     create the bucket and save it as default
watch    live full-screen dashboard: select with arrows or mouse, a acquire, r release, n renew

version  print the version (also --version)
`

func exitf(code int, format string, a ...any) {
	fmt.Fprintf(os.Stderr, format, a...)
	os.Exit(code)
}

const (
	cmdInit = "init"
	cmdRun  = "run"
)

var commands = map[string]bool{
	"acquire": true, "release": true, cmdRun: true, "status": true, "list": true,
	"renew": true, cmdInit: true, "watch": true,
}

// takesKey lists the commands whose first argument is the lock key.
var takesKey = map[string]bool{"acquire": true, "release": true, cmdRun: true, "status": true, "renew": true}

var errNoKey = errors.New("a lock KEY is required, e.g. dibs run deploy -- ./deploy.sh")

// parseWithKey parses flags, then takes the first argument as the key, then
// parses flags again so they work on either side of it. The older -k KEY flag
// still works and wins. It returns the key and what is left (a run command).
func parseWithKey(fs *flag.FlagSet, args []string, keyFlag *string) (string, []string, error) {
	if err := fs.Parse(args); err != nil {
		return "", nil, err
	}

	rest := fs.Args()
	if *keyFlag != "" {
		return *keyFlag, rest, nil
	}

	// "--" before any key means the command came first: don't mistake it for the key.
	afterDashes := len(rest) < len(args) && args[len(args)-len(rest)-1] == "--"
	if len(rest) == 0 || rest[0] == "" || afterDashes {
		return "", nil, errNoKey
	}

	key := rest[0]

	if err := fs.Parse(rest[1:]); err != nil {
		return "", nil, err
	}

	return key, fs.Args(), nil
}

// parseOperands parses args into c's flags and returns what is left over: for
// run, the command; otherwise nothing. Commands that take a key also set c.key.
func parseOperands(cmd string, fs *flag.FlagSet, c *settings, args []string) []string {
	if !takesKey[cmd] {
		_ = fs.Parse(args) // ExitOnError: it exits on failure

		return fs.Args()
	}

	key, rest, err := parseWithKey(fs, args, &c.key)
	if err != nil {
		exitf(2, "%v\n\n%s", err, usage)
	}

	if cmd != cmdRun && len(rest) > 0 {
		exitf(2, "unexpected argument %q\n\n%s", rest[0], usage)
	}

	c.key = key

	return rest
}

// settings is everything parsed from the command line.
type settings struct {
	opts        cli.Options
	bucket, key string
}

// commandName returns the command name, handling --version.
func commandName(args []string) string {
	if len(args) < 2 {
		exitf(2, "%s", usage)
	}

	name := args[1]

	if name == "version" || name == "--version" || name == "-v" {
		_, _ = fmt.Fprintln(os.Stdout, "dibs", buildVersion())

		os.Exit(0)
	}

	if !commands[name] {
		exitf(2, "%s", usage)
	}

	return name
}

func parseArgs(cmd string, args []string) settings {
	var c settings

	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	fs.StringVar(&c.bucket, "b", dibsconfig.DefaultBucket(), "")
	fs.StringVar(&c.key, "k", "", "") // hidden: the older way to pass KEY
	fs.StringVar(&c.opts.Owner, "o", "", "")
	fs.DurationVar(&c.opts.TTL, "ttl", 0, "")
	fs.BoolVar(&c.opts.Wait, "wait", false, "")
	fs.DurationVar(&c.opts.Timeout, "timeout", 0, "")
	fs.StringVar(&c.opts.Prefix, "p", "", "")
	fs.BoolVar(&c.opts.Force, "force", false, "")
	fs.IntVar(&c.opts.Slots, "slots", 0, "")
	fs.IntVar(&c.opts.Slots, "n", 0, "") // short for --slots

	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }

	rest := parseOperands(cmd, fs, &c, args)

	if c.opts.Slots < 0 {
		exitf(2, "--slots (-n) must be positive\n")
	}

	if c.opts.Owner == "" {
		c.opts.Owner = dibsconfig.DefaultOwner()
	}

	if cmd == cmdRun {
		if c.opts.Argv = rest; len(c.opts.Argv) == 0 {
			exitf(2, "run needs a command after --\n\n%s", usage)
		}

		c.opts.Wait = true
		if c.opts.TTL == 0 {
			c.opts.TTL = 5 * time.Minute
		}

		c.opts.Owner += fmt.Sprintf(" (pid %d)", os.Getpid()) // unique, so a late release can't hit a successor's lock
	}

	switch {
	case c.bucket == "" && cmd != cmdInit:
		exitf(2, "no bucket: pass -b, or run `dibs init` once to create one and save it as your default (~/.dibs/config.json)\n\n%s", usage)
	case c.bucket == "" && cmd == cmdInit:
		var r [4]byte

		_, _ = rand.Read(r[:])
		c.bucket = "dibs-" + hex.EncodeToString(r[:])
	}

	return c
}

const noRegionHelp = `dibs: no AWS region is set.

  Pick the region for your bucket, then try again:
    export AWS_REGION=us-west-2
  or save it for good:
    aws configure set region us-west-2
`

const noCredentialsHelp = `dibs: could not find AWS credentials.

  Set them up with one of:
    aws configure                  an access key and secret
    aws sso login                  if your account uses SSO (also run this when a login expires)
    export AWS_PROFILE=<name>      to use a profile from ~/.aws/config
    export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...

  AWS said: %v
`

// checkCredentials fails early, with fix-it steps, instead of letting the first S3 call fail obscurely.
func checkCredentials(cfg aws.Config) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		exitf(1, noCredentialsHelp, err)
	}
}

func newStore(c settings) lock.Store {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		exitf(1, "%v\n", err)
	}

	region := cfg.Region
	if sb, sr := dibsconfig.Saved(); c.bucket != "" && c.bucket == sb && sr != "" {
		region = sr // the saved default knows which region it lives in
	}

	if region == "" {
		exitf(1, noRegionHelp)
	}

	checkCredentials(cfg)

	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.Region = region })

	return lock.NewStore(client, c.bucket, c.key, region)
}

func dispatch(cmd string, st lock.Store, c settings) int {
	switch cmd {
	case "acquire":
		return cli.Acquire(st, c.opts, os.Stdout)
	case "release":
		return cli.Release(st, c.opts)
	case cmdRun:
		return cli.Run(st, c.opts)
	case "status":
		return cli.Status(st, c.opts)
	case "list":
		return cli.List(st, c.opts.Prefix)
	case "renew":
		return cli.Renew(st, c.opts)
	case cmdInit:
		return cli.Init(st)
	case "watch":
		err := tui.Watch(st, c.opts.Prefix, c.opts.Owner)
		if err != nil {
			exitf(1, "%v\n", err)
		}
	}

	return 0
}

func main() {
	cmd := commandName(os.Args)
	c := parseArgs(cmd, os.Args[2:])

	os.Exit(dispatch(cmd, newStore(c), c))
}
