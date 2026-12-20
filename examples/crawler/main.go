// Command crawler is a small web crawler that shares one rate limit with every
// other copy of itself, on any machine, through a dibs semaphore in S3.
//
// Each request first takes a permit from a semaphore with N slots whose leases
// last one window and are never released. A slot only frees up when its lease
// runs out, so across all crawlers at most N requests start per window.
//
// With no -url it crawls a built-in demo site that answers 429 Too Many
// Requests when it's hit faster than the limit, and prints a per-second tally.
// Try -no-dibs to see what happens without the limit.
//
// To see the limit hold across processes, serve the demo site once and point
// several crawlers at it:
//
//	go run ./examples/crawler -serve 127.0.0.1:8080 -rate 2/1s
//	go run ./examples/crawler -url http://127.0.0.1:8080/ -rate 2/1s   # in 3 terminals
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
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

	"github.com/hachibu/dibs/internal/lock"
)

// out is where the crawl log and the site's tally go.
var out io.Writer = os.Stdout

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	var (
		bucket  = flag.String("b", os.Getenv("DIBS_BUCKET"), "S3 bucket (env DIBS_BUCKET)")
		key     = flag.String("k", "", "semaphore key (default crawl/<host>)")
		rate    = flag.String("rate", "2/1s", "at most N requests per window, shared by every crawler on this key")
		workers = flag.Int("workers", 6, "concurrent fetchers in this process")
		maxN    = flag.Int("max", 15, "stop after this many pages")
		start   = flag.String("url", "", "where to start (default: a built-in demo site)")
		serve   = flag.String("serve", "", "only serve the demo site on this address and log hits")
		noDibs  = flag.Bool("no-dibs", false, "crawl without the rate limit, to compare")
	)

	flag.Parse()

	n, window, err := parseRate(*rate)
	if err != nil {
		return fmt.Errorf("-rate: %w", err)
	}

	if *serve != "" {
		site := newDemoSite(n, window, true)
		log.Printf("demo site on http://%s/ allows %d requests per %s, else 429", *serve, n, window)

		srv := &http.Server{Addr: *serve, Handler: site, ReadHeaderTimeout: 5 * time.Second}

		return srv.ListenAndServe()
	}

	var site *demoSite

	if *start == "" {
		site = newDemoSite(n, window, false)
		srv := httptest.NewServer(site)

		defer srv.Close()

		*start = srv.URL + "/"
	}

	u, err := url.Parse(*start)
	if err != nil {
		return err
	}

	if *key == "" {
		*key = "crawl/" + u.Host
	}

	var lim limiter = noLimit{}

	if !*noDibs {
		if *bucket == "" {
			return errNoBucket
		}

		dl, err := newDibsLimiter(*bucket, *key, n, window)
		if err != nil {
			return err
		}

		lim = dl

		_, _ = fmt.Fprintf(out, "rate limit: %d per %s, shared through s3://%s/%s\n", n, window, *bucket, *key)
	}

	c := &crawler{lim: lim, host: u.Host, max: *maxN, t0: time.Now(), seen: map[string]bool{}}
	c.run(*start, *workers)

	if site != nil {
		site.report()
	}

	return nil
}

var (
	errNoBucket = errors.New("need a bucket: -b or DIBS_BUCKET (or run ./examples/fakes3, see its doc comment)")
	errRate     = errors.New("want N/DURATION like 5/10s, with a whole number of seconds")
)

// limiter blocks until this worker may send one request.
type limiter interface {
	Wait(ctx context.Context, worker int) (string, error)
}

type noLimit struct{}

func (noLimit) Wait(context.Context, int) (string, error) { return "-", nil }

// dibsLimiter takes a permit from a dibs semaphore and never gives it back:
// the permit's lease is the rate window.
type dibsLimiter struct {
	sem    lock.Semaphore
	window time.Duration
	owner  string
}

func newDibsLimiter(bucket, key string, n int, window time.Duration) (*dibsLimiter, error) {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		return nil, err
	}

	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}

	host, _ := os.Hostname()
	st := lock.NewStore(s3.NewFromConfig(cfg), bucket, key, cfg.Region)

	return &dibsLimiter{
		sem:    lock.NewSemaphore(st, n),
		window: window,
		owner:  fmt.Sprintf("crawler@%s (pid %d)", host, os.Getpid()),
	}, nil
}

func (d *dibsLimiter) Wait(ctx context.Context, worker int) (string, error) {
	for {
		l := lock.Lock{
			Owner:      fmt.Sprintf("%s w%d", d.owner, worker),
			AcquiredAt: time.Now().UTC(),
			TTLSeconds: int(d.window.Seconds()),
		}

		slot, _, err := d.sem.TryAcquire(ctx, l)

		var full *lock.FullError
		switch {
		case err == nil:
			return fmt.Sprintf("slot-%d", slot), nil
		case errors.Is(err, lock.ErrRace):
			continue // someone grabbed the slot we were looking at; look again
		case errors.As(err, &full):
			// Sleep until the oldest permit expires, plus jitter so waiters
			// across machines don't all stampede S3 at the same instant.
			wait := full.NextFree() + time.Duration(rand.Int64N(int64(150*time.Millisecond))) //nolint:gosec // jitter

			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return "", ctx.Err()
			}
		default:
			return "", err
		}
	}
}

type crawler struct {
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

	slot, err := c.lim.Wait(ctx, worker)
	if err != nil {
		log.Printf("w%d limiter: %v", worker, err)
		return
	}

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, page, nil)
	req.Header.Set("User-Agent", "dibs-crawler-example")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Printf("w%d %s: %v", worker, page, err)
		return
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()

	_, _ = fmt.Fprintf(out, "%6.2fs  w%d  %-7s %d  %s\n", time.Since(c.t0).Seconds(), worker, slot, resp.StatusCode, page)

	if resp.StatusCode != http.StatusOK {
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

// demoSite is a fake website with a strict rate limit: more than n requests
// in any window gets 429.
type demoSite struct {
	n      int
	window time.Duration
	live   bool

	mu   sync.Mutex
	t0   time.Time
	hits []time.Time // accepted requests, for the sliding window
	ok   map[int]int // per second since t0
	shed map[int]int
}

func newDemoSite(n int, window time.Duration, live bool) *demoSite {
	d := &demoSite{n: n, window: window, live: live, t0: time.Now(), ok: map[int]int{}, shed: map[int]int{}}
	if live {
		go d.logLoop()
	}

	return d
}

// grace absorbs the S3 round trip between taking a permit and the request landing.
const grace = 150 * time.Millisecond

func (d *demoSite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()

	now := time.Now()
	sec := int(now.Sub(d.t0).Seconds())

	recent := d.hits[:0]
	for _, h := range d.hits {
		if now.Sub(h) < d.window-grace {
			recent = append(recent, h)
		}
	}

	d.hits = recent

	throttled := len(d.hits) >= d.n
	if throttled {
		d.shed[sec]++
	} else {
		d.hits = append(d.hits, now)
		d.ok[sec]++
	}

	d.mu.Unlock()

	if throttled {
		http.Error(w, "slow down", http.StatusTooManyRequests)
		return
	}

	time.Sleep(30 * time.Millisecond) // pretend to work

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

	last := 0
	for s := range d.ok {
		last = max(last, s)
	}

	for s := range d.shed {
		last = max(last, s)
	}

	_, _ = fmt.Fprintf(out, "\ndemo site, per second (limit %d per %s):\n", d.n, d.window)

	total := 0

	for s := 0; s <= last; s++ {
		_, _ = fmt.Fprintf(out, "  %3ds  %-12s %s\n", s, strings.Repeat("█", d.ok[s]), throttledText(d.shed[s]))
		total += d.shed[s]
	}

	_, _ = fmt.Fprintf(out, "  429s: %d\n", total)
}

func throttledText(n int) string {
	if n == 0 {
		return ""
	}

	return fmt.Sprintf("%d throttled (429)", n)
}

func (d *demoSite) logLoop() {
	for range time.Tick(time.Second) {
		d.mu.Lock()
		sec := int(time.Since(d.t0).Seconds()) - 1
		ok, shed := d.ok[sec], d.shed[sec]
		d.mu.Unlock()

		if ok+shed > 0 {
			log.Printf("%-10s %d ok  %s", strings.Repeat("█", ok), ok, throttledText(shed))
		}
	}
}

// parseRate reads N/D, e.g. 5/10s or 2/s.
func parseRate(s string) (int, time.Duration, error) {
	ns, ds, ok := strings.Cut(s, "/")

	var n int
	if _, err := fmt.Sscan(ns, &n); !ok || err != nil || n < 1 {
		return 0, 0, fmt.Errorf("%w, got %q", errRate, s)
	}

	if ds != "" && !strings.ContainsAny(ds[:1], "0123456789") {
		ds = "1" + ds
	}

	d, err := time.ParseDuration(ds)
	if err != nil {
		return 0, 0, err
	}

	if d < time.Second || d%time.Second != 0 {
		return 0, 0, fmt.Errorf("%w, got %s", errRate, d)
	}

	return n, d, nil
}
