// Command flaky is the end-to-end test app: it answers with its VERSION and
// fails FAIL_RATE of requests with 500. /healthz answers 200 until /break is
// asked for: from then on everything answers 503, until it is restarted.
package main

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

func main() {
	version := os.Getenv("VERSION")
	rate, _ := strconv.ParseFloat(os.Getenv("FAIL_RATE"), 64)
	var broken atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/break", func(http.ResponseWriter, *http.Request) { broken.Store(true) })
	mux.HandleFunc("/args", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprintf(w, "%q\n", os.Args[1:]) })
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprintln(w, "ok") })
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// Only visitors meet the fault, so that what they get is what a release
		// is judged by, and not Zyphron's own test requests.
		if r.Header.Get("X-Zyphron-Upstream") == "" && rand.Float64() < rate {
			http.Error(w, "flaky failure "+version, http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintln(w, "version "+version)
	})
	srv := &http.Server{Addr: ":8080", Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			http.Error(w, "broken", http.StatusServiceUnavailable)
			return
		}
		mux.ServeHTTP(w, r)
	}), ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
