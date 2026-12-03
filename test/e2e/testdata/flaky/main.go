// Command flaky is the end-to-end test app: it answers with its VERSION and
// fails FAIL_RATE of requests with 500. /healthz always answers 200.
package main

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"time"
)

func main() {
	version := os.Getenv("VERSION")
	rate, _ := strconv.ParseFloat(os.Getenv("FAIL_RATE"), 64)
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprintln(w, "ok") })
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		if rand.Float64() < rate {
			http.Error(w, "flaky failure "+version, http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintln(w, "version "+version)
	})
	srv := &http.Server{Addr: ":8080", Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
