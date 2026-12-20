// Command fakes3 serves an in-memory S3 (just enough for dibs) so you can try
// dibs and the examples without an AWS account. Everything is lost on exit.
//
//	go run ./examples/fakes3 &
//	export AWS_ENDPOINT_URL_S3=http://127.0.0.1:9000 AWS_REGION=us-east-1 \
//	       AWS_ACCESS_KEY_ID=fake AWS_SECRET_ACCESS_KEY=fake
//	dibs init -b demo
//	dibs acquire locks/db --slots 2
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/hachibu/dibs/internal/fakes3"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:9000", "listen address (use an IP so the SDK picks path-style URLs)")

	flag.Parse()

	log.Printf("fake S3 on http://%s (in memory, not for real use)", *addr)

	srv := &http.Server{Addr: *addr, Handler: fakes3.New(), ReadHeaderTimeout: 5 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
