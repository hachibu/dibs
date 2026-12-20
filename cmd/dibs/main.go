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

	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" &&
		bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}

	return "dev"
}

const usage = `usage: dibs <acquire|release|status|renew> KEY [flags]
       dibs run KEY [flags] -- COMMAND [ARGS...]
       dibs <list|watch|init|version> [flags]

KEY names the lock, e.g. deploy. Flags can go before or after it.

  -b BUCKET     S3 bucket (default: the one saved by init)
  -o OWNER      who you are (default: git user.email, else user.name, plus this machine's
                short hostname, e.g. "ray@example.com (laptop)"; else user@host). An OWNER
                you pass is used as is: don't share one across machines, or one machine
                could renew or release a lock another took over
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
         (default 5m) renews while it runs, and your terminal stays attached. If
         the lock is lost (taken over, deleted, or not renewed for a whole lease),
         run stops COMMAND (SIGTERM, then SIGKILL after 10s) and exits 75.
status   exit 0 if free, 1 if held (--slots: if any slot is free)
list     show all locks under -p
renew    restart the lease                    init     create the bucket and save it as default
watch    live full-screen dashboard: select with arrows or mouse, a acquire, r release, n renew

version  print the version (also --version)
`

// exitError ends dibs: main prints msg to stderr and exits with code.
type exitError struct {
	msg  string
	code int
}

func (e *exitError) Error() string { return e.msg }

// usageError is a mistake on the command line: exit code 2.
func usageError(format string, a ...any) error {
	return &exitError{msg: fmt.Sprintf(format, a...), code: 2}
}

// failure is anything else that stops dibs: exit code 1.
func failure(format string, a ...any) error {
	return &exitError{msg: fmt.Sprintf(format, a...), code: 1}
}

// flagError turns a flag parse error into an exit. The flag package has already
// printed the problem and the usage, so there is nothing more to say.
func flagError(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return &exitError{code: 0}
	}

	return &exitError{code: 2}
}

const (
	cmdInit    = "init"
	cmdRun     = "run"
	cmdVersion = "version"
)

// isCommand reports whether name is one of dibs's commands.
func isCommand(name string) bool {
	return takesKey(name) || name == "list" || name == cmdInit || name == "watch"
}

// takesKey reports whether the command's first argument is the lock key.
func takesKey(cmd string) bool {
	switch cmd {
	case "acquire", "release", cmdRun, "status", "renew":
		return true
	}

	return false
}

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
func parseOperands(cmd string, fs *flag.FlagSet, c *settings, args []string) ([]string, error) {
	if !takesKey(cmd) {
		if err := fs.Parse(args); err != nil {
			return nil, flagError(err)
		}

		return fs.Args(), nil
	}

	key, rest, err := parseWithKey(fs, args, &c.key)

	switch {
	case errors.Is(err, errNoKey):
		return nil, usageError("%v\n\n%s", err, usage)
	case err != nil:
		return nil, flagError(err)
	case cmd != cmdRun && len(rest) > 0:
		return nil, usageError("unexpected argument %q\n\n%s", rest[0], usage)
	}

	c.key = key

	return rest, nil
}

// settings is everything parsed from the command line.
type settings struct {
	opts        cli.Options
	bucket, key string
}

// commandName returns the command name, with --version and -v as "version".
func commandName(args []string) (string, error) {
	if len(args) < 2 {
		return "", usageError("%s", usage)
	}

	name := args[1]

	switch {
	case name == cmdVersion || name == "--version" || name == "-v":
		return cmdVersion, nil
	case !isCommand(name):
		return "", usageError("%s", usage)
	}

	return name, nil
}

func parseArgs(cmd string, args []string) (settings, error) {
	var c settings

	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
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

	rest, err := parseOperands(cmd, fs, &c, args)
	if err != nil {
		return c, err
	}

	if c.opts.Slots < 0 {
		return c, usageError("--slots (-n) must be positive\n")
	}

	if c.opts.Owner == "" {
		c.opts.Owner = dibsconfig.DefaultOwner()
	}

	if cmd == cmdRun {
		if c.opts.Argv = rest; len(c.opts.Argv) == 0 {
			return c, usageError("run needs a command after --\n\n%s", usage)
		}

		c.opts.Wait = true
		if c.opts.TTL == 0 {
			c.opts.TTL = 5 * time.Minute
		}

		// unique, so a late release can't hit a successor's lock
		c.opts.Owner += fmt.Sprintf(" (pid %d)", os.Getpid())
	}

	switch {
	case c.bucket == "" && cmd != cmdInit:
		return c, usageError(
			"no bucket: pass -b, or run `dibs init` once to create one and save it as "+
				"your default (~/.dibs/config.json)\n\n%s",
			usage,
		)
	case c.bucket == "" && cmd == cmdInit:
		var r [4]byte

		_, _ = rand.Read(r[:])
		c.bucket = "dibs-" + hex.EncodeToString(r[:])
	}

	return c, nil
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

// checkCredentials fails early, with fix-it steps, instead of letting the first S3
// call fail obscurely.
func checkCredentials(cfg aws.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return failure(noCredentialsHelp, err)
	}

	return nil
}

func newStore(c settings) (lock.Store, error) {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		return lock.Store{}, failure("%v\n", err)
	}

	region := cfg.Region
	if sb, sr := dibsconfig.Saved(); c.bucket != "" && c.bucket == sb && sr != "" {
		region = sr // the saved default knows which region it lives in
	}

	if region == "" {
		return lock.Store{}, failure("%s", noRegionHelp)
	}

	if err := checkCredentials(cfg); err != nil {
		return lock.Store{}, err
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) { o.Region = region })

	return lock.NewStore(client, c.bucket, c.key, region), nil
}

func dispatch(cmd string, st lock.Store, c settings) (int, error) {
	switch cmd {
	case "acquire":
		return cli.Acquire(st, c.opts, os.Stdout), nil
	case "release":
		return cli.Release(st, c.opts), nil
	case cmdRun:
		return cli.Run(st, c.opts), nil
	case "status":
		return cli.Status(st, c.opts), nil
	case "list":
		return cli.List(st, c.opts.Prefix), nil
	case "renew":
		return cli.Renew(st, c.opts), nil
	case cmdInit:
		return cli.Init(st), nil
	case "watch":
		err := tui.Watch(st, c.opts.Prefix, c.opts.Owner)
		if err != nil {
			return 0, failure("%v\n", err)
		}
	}

	return 0, nil
}

// run is dibs without the exit, so main is the only place that exits.
func run(args []string) (int, error) {
	cmd, err := commandName(args)
	if err != nil {
		return 0, err
	}

	if cmd == cmdVersion {
		_, _ = fmt.Fprintln(os.Stdout, "dibs", buildVersion())

		return 0, nil
	}

	c, err := parseArgs(cmd, args[2:])
	if err != nil {
		return 0, err
	}

	st, err := newStore(c)
	if err != nil {
		return 0, err
	}

	return dispatch(cmd, st, c)
}

func main() {
	code, err := run(os.Args)

	var exit *exitError

	switch {
	case errors.As(err, &exit):
		_, _ = fmt.Fprint(os.Stderr, exit.msg)
		code = exit.code
	case err != nil:
		_, _ = fmt.Fprintln(os.Stderr, "dibs:", err)
		code = 1
	}

	os.Exit(code)
}
