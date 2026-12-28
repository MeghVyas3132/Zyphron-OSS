package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
)

type recorder struct {
	head http.Header
	code int
	body bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.head }
func (r *recorder) WriteHeader(c int) {
	if r.code == 0 {
		r.code = c
	}
}
func (r *recorder) Write(b []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(b)
}

// Call calls the API in-process as the owner, whom the caller authenticated.
func Call(ctx context.Context, to http.Handler, method, path string, body any) (int, []byte) {
	var b []byte
	if body != nil {
		var err error
		if b, err = json.Marshal(body); err != nil {
			return http.StatusInternalServerError, nil
		}
	}
	req, err := http.NewRequestWithContext(AsOwner(ctx), method, path, bytes.NewReader(b)) //nolint:gosec // served in-process below, never sent
	if err != nil {
		return http.StatusBadRequest, []byte(`{"error":"bad name"}`)
	}
	rec := &recorder{head: http.Header{}}
	to.ServeHTTP(rec, req)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	return rec.code, rec.body.Bytes()
}
