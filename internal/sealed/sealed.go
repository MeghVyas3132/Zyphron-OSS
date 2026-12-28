// Package sealed keeps one value of the owner's settings in the database,
// sealed with the master key, and in memory once read.
package sealed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/MeghVyas3132/Zyphron-OSS/internal/server/compile"
)

// Secrets keeps sealed secrets (the database).
type Secrets interface {
	PutSecret(ctx context.Context, name string, sealed []byte) error
	Secret(ctx context.Context, name string) ([]byte, error)
}

// Box seals secrets at rest (secret.Box).
type Box interface {
	Seal(plain []byte) ([]byte, error)
	Open(sealed []byte) ([]byte, error)
}

// Value is a T stored under Name.
type Value[T any] struct {
	Name    string
	Secrets Secrets
	Box     Box // nil: nothing is stored, and nothing can be

	mu   sync.Mutex
	read bool
	now  *T
}

// Get returns the value; nil: there is none.
func (v *Value[T]) Get(ctx context.Context) (*T, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.read || v.Box == nil {
		return v.now, nil
	}
	b, err := v.Secrets.Secret(ctx, v.Name)
	if errors.Is(err, compile.ErrNotFound) {
		v.read = true
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if b, err = v.Box.Open(b); err != nil {
		return nil, fmt.Errorf("the stored %s settings: %w", v.Name, err)
	}
	var out *T // null once forgotten
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("the stored %s settings: %w", v.Name, err)
	}
	v.now, v.read = out, true
	return out, nil
}

// Put stores next; nil forgets the value.
func (v *Value[T]) Put(ctx context.Context, next *T) error {
	if v.Box == nil {
		return errors.New("the server has no master key to seal this with")
	}
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if b, err = v.Box.Seal(b); err != nil {
		return err
	}
	if err := v.Secrets.PutSecret(ctx, v.Name, b); err != nil {
		return err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.now, v.read = next, true
	return nil
}
