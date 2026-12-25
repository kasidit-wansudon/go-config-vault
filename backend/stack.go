package backend

import (
	"context"
	"errors"
	"slices"
)

// Stack reads from several backends as if they were one. The first backend that
// has a key wins; changes go to the first one that can be written to.
type Stack []Backend

// Get does not fall through to the next backend when one fails: an old default
// instead of the real value would be worse than an error.
func (s Stack) Get(ctx context.Context, namespace, key string) (Entry, error) {
	for _, b := range s {
		if e, err := b.Get(ctx, namespace, key); !errors.Is(err, ErrNotFound) {
			return e, err
		}
	}
	return Entry{}, ErrNotFound
}

func (s Stack) List(ctx context.Context, namespace string) ([]Entry, error) {
	merged := make(map[string]Entry)
	for _, b := range s {
		entries, err := b.List(ctx, namespace)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if _, taken := merged[e.Key]; !taken {
				merged[e.Key] = e
			}
		}
	}
	return sorted(merged), nil
}

func (s Stack) Namespaces(ctx context.Context) ([]string, error) {
	var all []string
	for _, b := range s {
		names, err := b.Namespaces(ctx)
		if err != nil {
			return nil, err
		}
		all = append(all, names...)
	}
	slices.Sort(all)
	return slices.Compact(all), nil
}

func (s Stack) Set(ctx context.Context, e Entry) error {
	for _, b := range s {
		if err := b.Set(ctx, e); !errors.Is(err, ErrReadOnly) {
			return err
		}
		if err := shadows(ctx, b, e.Namespace, e.Key); err != nil {
			return err
		}
	}
	return ErrReadOnly
}

// Delete removes the key from every writable backend. A read-only default below
// them becomes visible again.
func (s Stack) Delete(ctx context.Context, namespace, key string) error {
	result := ErrNotFound
	for _, b := range s {
		err := b.Delete(ctx, namespace, key)
		switch {
		case err == nil:
			result = nil
		case errors.Is(err, ErrReadOnly):
			if err := shadows(ctx, b, namespace, key); err != nil && result != nil {
				return err
			}
		case !errors.Is(err, ErrNotFound):
			return err
		}
	}
	return result
}

func shadows(ctx context.Context, b Backend, namespace, key string) error {
	_, err := b.Get(ctx, namespace, key)
	if err == nil {
		return ErrShadowed
	}
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}
