package lock_test

// TestSpecTraces replays behaviours of the TLA+ spec (spec/MutexTrace.tla) against the
// real lock code and fails wherever the code disagrees with the spec. spec/README.md
// ("Replaying behaviours against the code") describes the trace format and the design.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/internal/clocktest"
	"github.com/hachibu/dibs/internal/lock"
	"github.com/hachibu/dibs/internal/s3test"
)

var specTraces = flag.String( //nolint:gochecknoglobals // a test flag, like -dibs.bucket
	"dibs.spectraces",
	"testdata/spectraces",
	"directory of spec behaviours (*.ndjson, searched recursively) for TestSpecTraces",
)

// specHeader is the first line of a behaviour: the constants the replay needs.
type specHeader struct {
	TTL     int               `json:"ttl"`
	Clients map[string]string `json:"clients"` // client -> owner name
}

// specStep is one step of a behaviour. Request steps (Req set) carry the outcome the
// Go call must report ("continue" while it has more requests to make) and the object
// S3 must hold afterwards.
type specStep struct {
	Step   int         `json:"step"`
	Act    string      `json:"act"`
	Client string      `json:"client"`
	Clock  int         `json:"clock"`
	Acq    int         `json:"acq"`
	Req    string      `json:"req"`
	Fresh  bool        `json:"fresh"`
	Out    string      `json:"out"`
	S3     *specObject `json:"s3"`

	line string // as in the file, for messages
}

type specObject struct {
	Exists bool   `json:"exists"`
	Owner  string `json:"owner"`
	Acq    int    `json:"acq"`
}

func (o specObject) String() string {
	if !o.Exists {
		return "no object"
	}

	return fmt.Sprintf("{owner %q, acquired_at t=%d}", o.Owner, o.Acq)
}

// specEpoch is the time at tick 0 of the spec's clock; each tick is one second.
func specEpoch() time.Time { return clocktest.New().Now() }

func specTime(t int) time.Time { return specEpoch().Add(time.Duration(t) * time.Second) }

// specFiles lists the behaviours under -dibs.spectraces.
func specFiles(t *testing.T) []string {
	t.Helper()

	var files []string

	err := filepath.WalkDir(*specTraces, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".ndjson") {
			files = append(files, p)
		}

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	if len(files) == 0 {
		t.Fatalf("no behaviours in %s (make spec-traces writes them)", *specTraces)
	}

	return files
}

func TestSpecTraces(t *testing.T) {
	t.Parallel()

	files := specFiles(t)
	seen := map[string]int{}

	for _, f := range files {
		h, steps := readBehaviour(t, f)
		for _, s := range steps {
			if s.Req != "" {
				seen[s.Act+" "+s.Out]++
			}
		}

		t.Run(filepath.ToSlash(f), func(t *testing.T) {
			t.Parallel()
			replay(t, f, h, steps)
		})
	}

	keys := make([]string, 0, len(seen))
	for k, n := range seen {
		keys = append(keys, fmt.Sprintf("%s=%d", k, n))
	}

	sort.Strings(keys)
	t.Logf("%d behaviours; request steps by outcome: %s", len(files), strings.Join(keys, ", "))
}

// TestSpecTracesCoverOutcomes checks that the committed corpus reaches every outcome the
// code can report, so a regenerated corpus cannot quietly lose the interesting races.
func TestSpecTracesCoverOutcomes(t *testing.T) {
	t.Parallel()

	if *specTraces != "testdata/spectraces" {
		t.Skip("coverage is checked on the committed corpus only")
	}

	want := []string{
		"Create ok", "Create continue", "AcqGet held", "AcqGet race", "AcqGet continue",
		"Take ok", "Take race", "RenGet held", "RenGet not_held", "RenGet continue",
		"RenPut ok", "RenPut renew_race", "RenPut no_such_key", "RelGet held",
		"RelGet not_held", "RelGet continue", "RelDel ok", "RelDel continue",
		"RelDel not_held", "RelDel release_race",
	}
	seen := map[string]bool{"Crash": false, "Pause": false}

	for _, f := range specFiles(t) {
		_, steps := readBehaviour(t, f)
		for _, s := range steps {
			seen[strings.TrimSpace(s.Act+" "+s.Out)] = true
		}
	}

	for _, w := range append(want, "Crash", "Pause") {
		if !seen[w] {
			t.Errorf("no behaviour in %s has a %q step", *specTraces, w)
		}
	}
}

func readBehaviour(t *testing.T, path string) (specHeader, []specStep) {
	t.Helper()

	f, err := os.Open(path) //nolint:gosec // test data chosen by the test flag
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = f.Close() }()

	var (
		h     specHeader
		steps []specStep
	)

	sc := bufio.NewScanner(f)
	for n := 0; sc.Scan(); n++ {
		var err error
		if n == 0 {
			err = json.Unmarshal(sc.Bytes(), &h)
		} else {
			var s specStep

			err = json.Unmarshal(sc.Bytes(), &s)
			s.line = sc.Text()
			steps = append(steps, s)
		}

		if err != nil {
			t.Fatalf("%s:%d: %v", path, n+1, err)
		}
	}

	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}

	return h, steps
}

// specExchange is one S3 request a client's Go call is making, held at the gate.
type specExchange struct {
	req  *http.Request
	resp chan specAnswer
}

type specAnswer struct {
	resp *http.Response
	err  error
}

// specGate is a client's HTTP client. Every request waits at the gate until the replay
// forwards it at the step the spec takes it, so the requests of all clients reach S3
// in the spec's order.
type specGate struct{ reqs chan specExchange }

func (g specGate) Do(r *http.Request) (*http.Response, error) {
	ex := specExchange{req: r, resp: make(chan specAnswer, 1)}

	select {
	case g.reqs <- ex:
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}

	a := <-ex.resp

	return a.resp, a.err
}

type specResult struct {
	prev *lock.Lock
	err  error
}

// specCall is a client's Go call in progress: TryAcquire, Renew or Release.
type specCall struct {
	name   string
	cancel context.CancelFunc
	done   chan specResult
	// held is the call's request that S3 has answered but the call has not seen yet:
	// it gets ans at the client's next step, so what it does with it happens then.
	held *specExchange
	ans  specAnswer
}

// deliver gives the call the answer to its held request.
func (cl *specCall) deliver(a specAnswer) {
	if cl.held != nil {
		cl.held.resp <- a

		cl.held = nil
	}
}

type specClient struct {
	name, owner string
	clock       *clocktest.Clock
	st          lock.Store
	gate        specGate
	lock        lock.Lock // the lock BeginAcquire built
	call        *specCall
	dead        bool
}

type specReplayer struct {
	t     *testing.T
	file  string
	ttl   int
	fake  *s3test.Server
	fwd   *http.Client
	steps []specStep
	cur   int // index into steps
	cs    map[string]*specClient
}

const (
	specBucket = "test"
	specKey    = "k"
	waitLimit  = 10 * time.Second
)

func replay(t *testing.T, file string, h specHeader, steps []specStep) {
	t.Helper()

	// The spec's clocks tick in whole seconds, so two writes can have the same body (same
	// owner name, same acquired_at), which real clocks, with their nanoseconds, never
	// give. S3's ETag is the body's MD5, so such a write would bring an old ETag back;
	// the spec assumes every write gets a new one (see the README).
	fake := s3test.New().UniqueETags()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	r := &specReplayer{
		t: t, file: file, ttl: h.TTL, fake: fake, fwd: srv.Client(), steps: steps,
		cs: map[string]*specClient{},
	}

	for name, owner := range h.Clients {
		g := specGate{reqs: make(chan specExchange)}
		s3c := s3.New(s3.Options{
			BaseEndpoint: aws.String(srv.URL),
			UsePathStyle: true,
			Region:       "us-east-1",
			Credentials:  aws.AnonymousCredentials{},
			HTTPClient:   g,
			Retryer:      aws.NopRetryer{},
		})
		clk := clocktest.New()
		r.cs[name] = &specClient{
			name: name, owner: owner, clock: clk, gate: g,
			st: lock.NewStore(s3c, specBucket, specKey, "us-east-1").WithClock(clk.Now),
		}
	}

	defer r.abandonAll()

	for r.cur = range steps {
		r.step(steps[r.cur])
	}
}

// failf stops the replay with the behaviour, the step and the last few steps before it.
func (r *specReplayer) failf(format string, args ...any) {
	r.t.Helper()

	s := r.steps[r.cur]

	var b strings.Builder

	for _, p := range r.steps[max(0, r.cur-8) : r.cur+1] {
		fmt.Fprintf(&b, "\n    %s", p.line)
	}

	r.t.Fatalf("%s, step %d (%s by %s): %s\n  the spec's steps up to here:%s",
		r.file, s.Step, s.Act, s.Client, fmt.Sprintf(format, args...), b.String())
}

func (r *specReplayer) step(s specStep) {
	r.t.Helper()

	if s.Act == "Tick" {
		return // each client step carries its own clock reading
	}

	c := r.cs[s.Client]
	if c == nil {
		r.failf("unknown client %q", s.Client)
		return
	}

	if c.dead {
		r.failf("client %s crashed earlier", c.name)
	}

	c.clock.Advance(specTime(s.Clock).Sub(c.clock.Now()))

	switch s.Act {
	case "Pause", "Resume", "BeginRenew", "BeginRelease":
		// No request. A frozen client's call (if any) waits at its gate.
	case "BeginAcquire":
		c.lock = lock.Lock{Owner: c.owner, AcquiredAt: specTime(s.Acq), TTLSeconds: r.ttl}
	case "Crash":
		r.abandon(c)
		c.dead = true
	default:
		r.request(c, s)
	}
}

// start begins the Go call that the step's request is the first of.
func (r *specReplayer) start(c *specClient, act string) {
	r.t.Helper()

	var (
		name string
		fn   func(context.Context) (*lock.Lock, error)
	)

	switch act {
	case "Create":
		name = "TryAcquire"
		l := c.lock
		fn = func(ctx context.Context) (*lock.Lock, error) { return c.st.TryAcquire(ctx, l) }
	case "RenGet":
		name = "Renew"
		fn = func(ctx context.Context) (*lock.Lock, error) {
			return c.st.Renew(ctx, c.owner, 0, false)
		}
	case "RelGet":
		name = "Release"
		fn = func(ctx context.Context) (*lock.Lock, error) {
			return c.st.Release(ctx, c.owner, false)
		}
	default:
		r.failf("%s has no call in progress to continue", c.name)
	}

	ctx, cancel := context.WithCancel(context.Background()) //nolint:gosec // see call.cancel
	cl := &specCall{name: name, cancel: cancel, done: make(chan specResult, 1)}
	c.call = cl

	go func() {
		prev, err := fn(ctx)
		cl.done <- specResult{prev, err}
	}()
}

func (r *specReplayer) request(c *specClient, s specStep) {
	r.t.Helper()

	if c.call == nil {
		r.start(c, s.Act)
	} else {
		c.call.deliver(c.call.ans)
	}

	cl := c.call
	ex := r.nextRequest(c, s)
	cl.held, cl.ans = &ex, specAnswer{err: context.Canceled} // until S3 answers

	r.checkRequest(c, s, ex.req)

	cl.ans = r.forward(ex.req)

	if s.Out != "continue" {
		cl.deliver(cl.ans)
		r.finish(c, s)
	}

	r.checkObject(s)
}

// nextRequest waits for the call's next request, which the spec says it makes now.
func (r *specReplayer) nextRequest(c *specClient, s specStep) specExchange {
	r.t.Helper()

	select {
	case ex := <-c.gate.reqs:
		return ex
	case res := <-c.call.done:
		name := c.call.name
		c.call = nil

		r.failf("the spec's next request is %s, but %s returned %s",
			s.Req, name, describeResult(res))
	case <-time.After(waitLimit):
		r.failf("%s's call made no request and did not return within %s", c.name, waitLimit)
	}

	return specExchange{}
}

// finish waits for the call to return and compares its result with the spec's outcome.
func (r *specReplayer) finish(c *specClient, s specStep) {
	r.t.Helper()

	cl := c.call

	select {
	case res := <-cl.done:
		c.call = nil

		cl.cancel()

		if got := specOutcome(res); got != s.Out {
			r.failf("%s returned %s, the spec says %q", cl.name, describeResult(res), s.Out)
		}

		if s.Act == "Take" && s.Out == "ok" && res.prev == nil {
			r.failf("TryAcquire took the lock over but returned no previous lock")
		}

		if s.Act == "Create" && s.Out == "ok" && res.prev != nil {
			r.failf("TryAcquire created the lock but returned a previous lock %+v", *res.prev)
		}
	case ex := <-c.gate.reqs:
		ex.resp <- specAnswer{err: context.Canceled}

		r.failf("the spec says %s returns here (%q), but it went on to send %s",
			cl.name, s.Out, describeRequest(ex.req))
	case <-time.After(waitLimit):
		r.failf("%s did not return within %s", cl.name, waitLimit)
	}
}

// checkRequest compares the request with the one the spec takes at this step, and the
// spec's view of the client's ETag (fresh) with S3's.
func (r *specReplayer) checkRequest(c *specClient, s specStep, req *http.Request) {
	r.t.Helper()

	if got := describeRequest(req); got != s.Req {
		r.failf("%s sent %s, the spec sends %s", c.name, got, s.Req)
	}

	m := req.Header.Get("If-Match")
	if m == "" {
		return
	}

	if _, etag, ok := r.fake.Object(specBucket, specKey); ok && (m == etag) != s.Fresh {
		r.failf("the ETag %s read is current: %t (S3's ETag is %s), the spec says %t",
			c.name, m == etag, etag, s.Fresh)
	}
}

// forward sends the request to S3 now and reads the whole answer.
func (r *specReplayer) forward(req *http.Request) specAnswer {
	r.t.Helper()

	resp, err := r.fwd.Do(req) //nolint:gosec // the test's own S3 server
	if err != nil {
		r.failf("forwarding %s: %v", describeRequest(req), err)
	}

	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if err != nil {
		r.failf("reading the specAnswer to %s: %v", describeRequest(req), err)
	}

	resp.Body = io.NopCloser(bytes.NewReader(body))

	return specAnswer{resp: resp}
}

// checkObject compares the object in S3 with the one the spec says is there.
func (r *specReplayer) checkObject(s specStep) {
	r.t.Helper()

	if s.S3 == nil {
		return
	}

	got := specObject{}

	if body, _, ok := r.fake.Object(specBucket, specKey); ok {
		var l lock.Lock
		if err := json.Unmarshal(body, &l); err != nil {
			r.failf("S3 object %q is not a lock: %v", body, err)
		}

		acq := int(l.AcquiredAt.Sub(specEpoch()) / time.Second)
		got = specObject{Exists: true, Owner: l.Owner, Acq: acq}

		if !specTime(acq).Equal(l.AcquiredAt) || l.TTLSeconds != r.ttl {
			r.failf("S3 object %s: acquired_at not on a tick, or ttl_seconds not %d", body, r.ttl)
		}
	}

	want := *s.S3
	if !want.Exists {
		want = specObject{}
	}

	if got != want {
		r.failf("S3 object after the step:\n    code: %s\n    spec: %s", got, want)
	}
}

// abandon ends a client's call in progress, as a crash does: its pending request fails.
func (r *specReplayer) abandon(c *specClient) {
	cl := c.call
	if cl == nil {
		return
	}

	c.call = nil

	cl.cancel()
	cl.deliver(specAnswer{err: context.Canceled})

	select {
	case <-cl.done:
	case ex := <-c.gate.reqs:
		ex.resp <- specAnswer{err: context.Canceled}

		<-cl.done
	}
}

func (r *specReplayer) abandonAll() {
	for _, c := range r.cs {
		r.abandon(c)
	}
}

func describeRequest(req *http.Request) string {
	switch {
	case req.Header.Get("If-None-Match") != "":
		return req.Method + " If-None-Match"
	case req.Header.Get("If-Match") != "":
		return req.Method + " If-Match"
	}

	return req.Method
}

// outcome names a call's result the way the spec's traces do.
func specOutcome(res specResult) string {
	var he *lock.HeldError

	switch err := res.err; {
	case err == nil:
		return "ok"
	case errors.Is(err, lock.ErrRace):
		return "race"
	case errors.As(err, &he):
		return "held"
	case errors.Is(err, lock.ErrNotHeld):
		return "not_held"
	case errors.Is(err, lock.ErrReleaseRace):
		return "release_race"
	case errors.Is(err, lock.ErrRenewRace):
		return "renew_race"
	case lock.IsCode(err, "NoSuchKey"):
		return "no_such_key"
	}

	return "error"
}

func describeResult(res specResult) string {
	if res.err == nil {
		return "success"
	}

	return fmt.Sprintf("%q (%s)", res.err, specOutcome(res))
}
