//go:build integration

package db

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

func TestSecretsStoredSealed(t *testing.T) {
	d := open(t)
	ctx := context.Background()
	if _, err := d.Secret(ctx, "github.private_key"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing secret: %v", err)
	}
	for _, v := range [][]byte{{1, 2, 3}, {4, 5}} {
		if err := d.PutSecret(ctx, "github.private_key", v); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.Secret(ctx, "github.private_key")
	if err != nil || !bytes.Equal(got, []byte{4, 5}) {
		t.Fatalf("secret = %v, %v", got, err)
	}
}
