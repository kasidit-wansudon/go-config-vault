package backend

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
)

// Static is a read-only backend that never changes.
type Static struct {
	entries map[string]map[string]Entry
}

func NewStatic(entries ...Entry) (*Static, error) {
	s := &Static{entries: make(map[string]map[string]Entry)}
	for _, e := range entries {
		if err := e.Check(); err != nil {
			return nil, err
		}
		if s.entries[e.Namespace] == nil {
			s.entries[e.Namespace] = make(map[string]Entry)
		}
		if _, dup := s.entries[e.Namespace][e.Key]; dup {
			return nil, fmt.Errorf("%s/%s is defined twice", e.Namespace, e.Key)
		}
		s.entries[e.Namespace][e.Key] = e
	}
	return s, nil
}

// FromEnv reads variables named PREFIX__APP__ENVIRONMENT__KEY. All parts become
// lower case: CFG__SHOP__PRODUCTION__DB_URL is db_url in shop/production. Keys
// that match one of the secret patterns, such as "*_password", are secret.
func FromEnv(environ []string, prefix string, secret []string) (*Static, error) {
	var entries []Entry
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		rest, ok := strings.CutPrefix(name, prefix+"__")
		if !ok {
			continue
		}
		parts := strings.SplitN(strings.ToLower(rest), "__", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("environment variable %s: want %s__APP__ENVIRONMENT__KEY", name, prefix)
		}
		e := Entry{Namespace: parts[0] + "/" + parts[1], Key: parts[2], Value: value}
		for _, pattern := range secret {
			match, err := path.Match(pattern, e.Key)
			if err != nil {
				return nil, fmt.Errorf("secret pattern %q: %w", pattern, err)
			}
			e.Secret = e.Secret || match
		}
		entries = append(entries, e)
	}
	return NewStatic(entries...)
}

func (s *Static) Get(_ context.Context, namespace, key string) (Entry, error) {
	e, ok := s.entries[namespace][key]
	if !ok {
		return Entry{}, ErrNotFound
	}
	return e, nil
}

func (s *Static) List(_ context.Context, namespace string) ([]Entry, error) {
	return sorted(s.entries[namespace]), nil
}

func (s *Static) Namespaces(context.Context) ([]string, error) {
	return slices.Sorted(maps.Keys(s.entries)), nil
}

func (s *Static) Set(context.Context, Entry) error             { return ErrReadOnly }
func (s *Static) Delete(context.Context, string, string) error { return ErrReadOnly }

func sorted(entries map[string]Entry) []Entry {
	return slices.SortedFunc(maps.Values(entries), func(a, b Entry) int { return strings.Compare(a.Key, b.Key) })
}
