package backend

import "context"

// Backend stores and retrieves configuration values.
type Backend interface {
    Get(ctx context.Context, namespace, key string) (string, error)
    Set(ctx context.Context, namespace, key, value string, secret bool) error
    Delete(ctx context.Context, namespace, key string) error
    List(ctx context.Context, namespace string) (map[string]string, error)
    Watch(ctx context.Context, namespace string, onChange func(key, value string)) error
}
