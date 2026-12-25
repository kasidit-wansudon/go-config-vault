// Package backend stores configuration entries. The implementations are a
// directory of YAML files, a MySQL table, and read-only values from the
// environment or the server's own configuration. Stack puts them on top of each
// other, Seal encrypts what is secret.
package backend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
)

var (
	ErrNotFound = errors.New("not found")
	// ErrReadOnly is returned by backends that cannot be changed.
	ErrReadOnly = errors.New("read-only")
	// ErrShadowed means that a change would have no effect, because a read-only
	// backend with higher priority has the same key.
	ErrShadowed = errors.New("key is fixed by a read-only backend")
	// ErrInvalid is wrapped by all complaints about names and values.
	ErrInvalid = errors.New("invalid")
)

// Entry is one configuration value. Printed, logged or marshalled, it does not
// show its value if it is secret.
type Entry struct {
	Namespace string
	Key       string
	Value     string
	Secret    bool
	UpdatedAt time.Time // zero if the backend does not know
	UpdatedBy string
}

func (e Entry) String() string {
	v := e.Value
	if e.Secret {
		v = "***"
	}
	return fmt.Sprintf("%s/%s=%s", e.Namespace, e.Key, v)
}

func (e Entry) GoString() string             { return e.String() }
func (e Entry) LogValue() slog.Value         { return slog.StringValue(e.String()) }
func (e Entry) MarshalText() ([]byte, error) { return []byte(e.String()), nil }

// Backend stores entries. Namespaces look like "app/production".
type Backend interface {
	// Get returns ErrNotFound if there is no such key.
	Get(ctx context.Context, namespace, key string) (Entry, error)
	// List returns the entries of a namespace ordered by key. A namespace
	// without entries does not exist, which is not an error.
	List(ctx context.Context, namespace string) ([]Entry, error)
	// Namespaces returns the namespaces that have entries, in order.
	Namespaces(ctx context.Context) ([]string, error)
	Set(ctx context.Context, e Entry) error
	// Delete returns ErrNotFound if there is no such key.
	Delete(ctx context.Context, namespace, key string) error
}

// MaxValueSize leaves room for encryption in a MySQL TEXT column of 64 KiB.
const MaxValueSize = 32 << 10

// Names end up in file paths, URLs and environment variables, so they are kept
// boring. Namespaces are lower case because some file systems ignore case.
var (
	namespaceRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,98}/[a-z0-9][a-z0-9_-]{0,98}$`)
	keyRE       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,199}$`)
)

// CheckNamespace accepts "<app>/<environment>".
func CheckNamespace(ns string) error {
	if !namespaceRE.MatchString(ns) {
		return fmt.Errorf("%w namespace %q: want <app>/<environment> in lower case letters, digits, - and _", ErrInvalid, ns)
	}
	return nil
}

func CheckKey(key string) error {
	if !keyRE.MatchString(key) {
		return fmt.Errorf("%w key %q: want up to 200 letters, digits, _, . and -", ErrInvalid, key)
	}
	return nil
}

// Check validates an entry before it is stored.
func (e Entry) Check() error {
	if err := errors.Join(CheckNamespace(e.Namespace), CheckKey(e.Key)); err != nil {
		return err
	}
	limit := MaxValueSize
	if strings.HasPrefix(e.Value, sealPrefix) {
		limit = MaxValueSize*4/3 + 100 // the same, encrypted and in base64
	}
	if len(e.Value) > limit {
		return fmt.Errorf("%w value: longer than %d bytes", ErrInvalid, MaxValueSize)
	}
	if strings.ContainsRune(e.Value, 0) {
		return fmt.Errorf("%w value: contains a zero byte", ErrInvalid)
	}
	return nil
}
