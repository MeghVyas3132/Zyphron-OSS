// Shop is the paying app of the migration rehearsal: every request writes an
// order to Postgres and answers "<container> <the visitor's address>".
package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	who, _ := os.Hostname()
	var db *pgxpool.Pool
	if url := os.Getenv("DATABASE_URL"); url != "" {
		var err error
		if db, err = pgxpool.New(context.Background(), url); err != nil {
			log.Fatal(err)
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "nightly" { // its cron job
		if _, err := db.Exec(context.Background(), "insert into orders (by) values ('cron')"); err != nil {
			log.Fatal(err)
		}
		return
	}
	http.HandleFunc("/healthz", func(http.ResponseWriter, *http.Request) {})
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if db != nil {
			if _, err := db.Exec(r.Context(), "insert into orders (by) values ($1)", who); err != nil {
				log.Print(err)
				http.Error(w, "database", http.StatusInternalServerError)
				return
			}
		}
		// As behind a CDN: an address header the visitor could forge is dropped by the edge.
		if r.Header.Get("Cf-Connecting-Ip") != "" {
			http.Error(w, "the edge let a forged address through", http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Seen-Path", r.URL.RequestURI())
		_, _ = fmt.Fprintf(w, "%s %s", who, r.Header.Get("X-Real-Ip")) //nolint:gosec // a plain address, set by the edge
		if n, _ := strconv.Atoi(r.URL.Query().Get("pad")); n > 0 && n <= 10_000_000 {
			_, _ = w.Write(append([]byte{'\n'}, bytes.Repeat([]byte{'x'}, n)...))
		}
	})
	log.Fatal(http.ListenAndServe(":8080", nil)) //nolint:gosec // a rehearsal's app
}
