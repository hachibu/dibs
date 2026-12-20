// Command crawler is a small web crawler that shares a concurrency limit with
// every other copy of itself, on any machine, through a dibs semaphore in S3.
//
// Each request runs inside a dibs.Semaphore, so across all crawlers at most N
// requests are in flight at once.
//
// With no -url it crawls a built-in demo site that answers 503 Service
// Unavailable when more than N requests hit it at the same time, and prints
// a per-second tally. Try -slots 0 (no limit) to see what happens without dibs.
//
// To see the limit hold across processes, serve the demo site once and point
// several crawlers at it:
//
//	go run ./demo/crawler -serve 127.0.0.1:8080 -slots 2
//	go run ./demo/crawler -url http://127.0.0.1:8080/ -slots 2   # in 3 terminals
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/hachibu/dibs/pkg/dibs"
)

func main() {
	o, err := parseFlags(os.Args[1:])

	switch {
	case errors.Is(err, flag.ErrHelp):
		return
	case err != nil:
		os.Exit(2) // the flag package has printed the problem and the usage
	}

	if err := run(o); err != nil {
		log.Fatal(err)
	}
}

// options are the command-line flags.
type options struct {
	bucket, key, start, serve string
	slots, workers, maxN      int
}

func parseFlags(args []string) (options, error) {
	var o options

	fs := flag.NewFlagSet("crawler", flag.ContinueOnError)
	fs.StringVar(&o.bucket, "b", "", "S3 bucket (required unless -slots 0)")
	fs.StringVar(&o.key, "k", "", "semaphore key (default crawl/<host>)")
	fs.IntVar(&o.slots, "slots", 2,
		"at most N requests in flight at once, shared by every crawler on this key (0: no limit)")
	fs.IntVar(&o.workers, "workers", 6, "concurrent fetchers in this process")
	fs.IntVar(&o.maxN, "max", 15, "stop after this many pages")
	fs.StringVar(&o.start, "url", "", "where to start (default: a built-in demo site)")
	fs.StringVar(&o.serve, "serve", "", "only serve the demo site on this address and log hits")

	return o, fs.Parse(args)
}

func run(o options) error {
	if o.slots < 0 {
		return errSlots
	}

	// The demo site always enforces a limit; with -slots 0 it uses the default 2.
	siteCap := o.slots
	if siteCap == 0 {
		siteCap = 2
	}

	if o.serve != "" {
		site := newDemoSite(siteCap, true)
		log.Printf("demo site: %d at once, else 503", siteCap)

		srv := &http.Server{Addr: o.serve, Handler: site, ReadHeaderTimeout: 5 * time.Second}

		return srv.ListenAndServe()
	}

	var site *demoSite

	if o.start == "" {
		site = newDemoSite(siteCap, false)
		srv := httptest.NewServer(site)

		defer srv.Close()

		o.start = srv.URL + "/"
	}

	u, err := url.Parse(o.start)
	if err != nil {
		return err
	}

	if o.key == "" {
		o.key = "crawl/" + u.Host
	}

	var lim limiter = noLimit{}

	if o.slots > 0 {
		if o.bucket == "" {
			return errNoBucket
		}

		dl, err := newDibsLimiter(o.bucket, o.key, o.slots)
		if err != nil {
			return err
		}

		lim = dl

		_, _ = fmt.Fprintf(
			os.Stdout,
			"concurrency limit: %d at once, shared through s3://%s/%s\n",
			o.slots,
			o.bucket,
			o.key,
		)
	}

	c := &crawler{
		out:  os.Stdout,
		lim:  lim,
		host: u.Host,
		max:  o.maxN,
		t0:   time.Now(),
		seen: map[string]bool{},
	}
	c.run(o.start, o.workers)

	if site != nil {
		site.report()
	}

	return nil
}

var (
	errNoBucket = errors.New("need a bucket: pass -b NAME")
	errSlots    = errors.New("-slots must be 0 (no limit) or more")
)

// limiter runs fn once a request may go out, and frees its place when fn returns.
// note reports what the worker is doing while it waits, for the crawl log.
type limiter interface {
	Do(ctx context.Context, note func(string), fn func(context.Context) error) error
}

type noLimit struct{}

func (noLimit) Do(ctx context.Context, _ func(string), fn func(context.Context) error) error {
	return fn(ctx)
}

// dibsLimiter holds a slot of a dibs.Semaphore for the length of each request.
type dibsLimiter struct{ sem *dibs.Semaphore }

func (l dibsLimiter) Do(
	ctx context.Context,
	note func(string),
	fn func(context.Context) error,
) error {
	lease, err := l.sem.TryAcquire(ctx)
	if errors.Is(err, dibs.ErrHeld) { // every slot is taken: say so, then wait for one
		note("⏳ waiting for a lock (all slots held)")

		lease, err = l.sem.Acquire(ctx)
	}

	if err != nil {
		return err
	}

	note(fmt.Sprintf("🔒 got a lock (slot #%d)", lease.Slot()))

	defer func() { _ = lease.Release(context.WithoutCancel(ctx)) }()

	return fn(ctx)
}

// newDibsLimiter is the whole integration: a dibs.Semaphore shared by every
// crawler that uses the same bucket and key.
func newDibsLimiter(bucket, key string, n int) (limiter, error) {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		return nil, err
	}

	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}

	c := dibs.New(s3.NewFromConfig(cfg), bucket, dibs.WithOwner("crawler"))

	return dibsLimiter{c.Semaphore(key, n)}, nil
}

type crawler struct {
	out  io.Writer // the crawl log
	lim  limiter
	host string
	max  int
	t0   time.Time

	mu      sync.Mutex
	seen    map[string]bool
	pending sync.WaitGroup
	queue   chan string
}

func (c *crawler) run(start string, workers int) {
	c.queue = make(chan string, c.max)
	c.seen[start] = true
	c.pending.Add(1)

	c.queue <- start

	go func() { c.pending.Wait(); close(c.queue) }()

	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for u := range c.queue {
				c.fetch(w, u)
				c.pending.Done()
			}
		})
	}

	wg.Wait()
	log.Printf("crawled %d pages in %s", len(c.seen), time.Since(c.t0).Round(100*time.Millisecond))
}

var hrefRe = regexp.MustCompile(`href="([^"#]+)`)

func (c *crawler) fetch(worker int, page string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	var (
		status int
		body   []byte
	)

	// The request is the only part that holds a slot; parsing the page does not.
	note := func(msg string) {
		_, _ = fmt.Fprintf(c.out, "%6.2fs  w%d  %s\n", time.Since(c.t0).Seconds(), worker, msg)
	}

	err := c.lim.Do(ctx, note, func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, page, nil)
		if err != nil {
			return err
		}

		req.Header.Set("User-Agent", "dibs-crawler-example")

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}

		defer func() { _ = resp.Body.Close() }()

		status = resp.StatusCode
		body, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))

		return nil
	})
	if err != nil {
		log.Printf("w%d %s: %v", worker, page, err)
		return
	}

	_, _ = fmt.Fprintf(
		c.out,
		"%6.2fs  w%d  %d  %s\n",
		time.Since(c.t0).Seconds(),
		worker,
		status,
		page,
	)

	if status != http.StatusOK {
		return
	}

	base, _ := url.Parse(page)
	for _, m := range hrefRe.FindAllStringSubmatch(string(body), -1) {
		ref, err := base.Parse(m[1])
		if err != nil || ref.Host != c.host {
			continue
		}

		c.enqueue(ref.String())
	}
}

func (c *crawler) enqueue(u string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.seen[u] || len(c.seen) >= c.max {
		return
	}

	c.seen[u] = true
	c.pending.Add(1)

	c.queue <- u // never blocks: the buffer holds max URLs
}

// demoSite is a fake website that can only serve n requests at the same time:
// a request that arrives while n others are in flight gets a 503.
type demoSite struct {
	out  io.Writer // the site's tally
	n    int
	live bool

	mu       sync.Mutex
	t0       time.Time
	inflight int
	peak     int         // most requests in flight at once
	ok       map[int]int // per second since t0
	shed     map[int]int
}

// work is how long the site takes to answer, long enough for requests to overlap.
const work = 300 * time.Millisecond

func newDemoSite(n int, live bool) *demoSite {
	d := &demoSite{
		out:  os.Stdout,
		n:    n,
		live: live,
		t0:   time.Now(),
		ok:   map[int]int{},
		shed: map[int]int{},
	}
	if live {
		go d.logLoop()
	}

	return d
}

func (d *demoSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()

	sec := int(time.Since(d.t0).Seconds())

	if d.inflight >= d.n {
		d.shed[sec]++
		d.mu.Unlock()
		http.Error(w, "too busy", http.StatusServiceUnavailable)

		return
	}

	d.inflight++
	d.peak = max(d.peak, d.inflight)
	d.ok[sec]++
	d.mu.Unlock()

	time.Sleep(work) // pretend to work

	d.mu.Lock()
	d.inflight--
	d.mu.Unlock()

	// Every page links to a few others, so the crawl fans out.
	var page int

	_, _ = fmt.Sscanf(r.URL.Path, "/page/%d", &page)

	var b strings.Builder
	fmt.Fprintf(&b, "<h1>page %d</h1>\n", page)

	for _, next := range []int{2*page + 1, 2*page + 2, 3*page + 5, page + 7} {
		fmt.Fprintf(&b, "<a href=\"/page/%d\">page %d</a>\n", next, next)
	}

	_, _ = io.WriteString(w, b.String())
}

func (d *demoSite) report() {
	d.mu.Lock()
	defer d.mu.Unlock()

	_, _ = fmt.Fprintf(
		d.out,
		"\ndemo site (handles %d at once): peak %d in flight, %d served, %d turned away (503)\n",
		d.n,
		d.peak,
		sum(d.ok),
		sum(d.shed),
	)
}

func sum(m map[int]int) int {
	t := 0
	for _, v := range m {
		t += v
	}

	return t
}

func throttledText(n int) string {
	if n == 0 {
		return ""
	}

	return fmt.Sprintf("%d turned away (503)", n)
}

func (d *demoSite) logLoop() {
	for range time.Tick(time.Second) {
		d.mu.Lock()
		sec := int(time.Since(d.t0).Seconds()) - 1
		ok, shed, peak := d.ok[sec], d.shed[sec], d.peak
		d.mu.Unlock()

		if ok+shed > 0 {
			log.Printf("%2d ok  %-22s peak %d of %d", ok, throttledText(shed), peak, d.n)
		}
	}
}
