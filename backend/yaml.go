package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v3"
)

const secretTag = "!secret"

// YAML keeps each namespace in a file: app/production is <dir>/app/production.yaml,
// a flat mapping. The tag !secret marks a secret:
//
//	database_url: mysql://db/app
//	jwt_secret: !secret 9f2c
//
// Files may be edited while the server runs. Comments and order survive
// changes made through Set and Delete.
type YAML struct {
	dir string
	mu  sync.Mutex // one change at a time
}

func NewYAML(dir string) (*YAML, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	return &YAML{dir: dir}, nil
}

func (y *YAML) Get(_ context.Context, namespace, key string) (Entry, error) {
	entries, _, err := y.read(namespace)
	if err != nil {
		return Entry{}, err
	}
	e, ok := entries[key]
	if !ok {
		return Entry{}, ErrNotFound
	}
	return e, nil
}

func (y *YAML) List(_ context.Context, namespace string) ([]Entry, error) {
	entries, _, err := y.read(namespace)
	return sorted(entries), err
}

func (y *YAML) Namespaces(context.Context) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(y.dir, "*", "*.yaml"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, f := range files {
		rel, err := filepath.Rel(y.dir, f)
		if err != nil {
			return nil, err
		}
		ns := strings.TrimSuffix(filepath.ToSlash(rel), ".yaml")
		if CheckNamespace(ns) != nil {
			continue // somebody else's file
		}
		if entries, _, err := y.read(ns); err != nil {
			return nil, err
		} else if len(entries) > 0 {
			names = append(names, ns)
		}
	}
	slices.Sort(names)
	return names, nil
}

func (y *YAML) Set(_ context.Context, e Entry) error {
	if err := e.Check(); err != nil {
		return err
	}
	y.mu.Lock()
	defer y.mu.Unlock()
	_, doc, err := y.read(e.Namespace)
	if err != nil {
		return err
	}
	tag := "!!str"
	if e.Secret {
		tag = secretTag
	}
	value := &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: e.Value}
	mapping := doc.Content[0]
	if i := find(mapping, e.Key); i >= 0 {
		old := mapping.Content[i+1]
		value.LineComment, value.HeadComment, value.FootComment = old.LineComment, old.HeadComment, old.FootComment
		mapping.Content[i+1] = value
	} else {
		mapping.Content = append(mapping.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: e.Key}, value)
	}
	return y.write(e.Namespace, doc)
}

func (y *YAML) Delete(_ context.Context, namespace, key string) error {
	y.mu.Lock()
	defer y.mu.Unlock()
	_, doc, err := y.read(namespace)
	if err != nil {
		return err
	}
	mapping := doc.Content[0]
	i := find(mapping, key)
	if i < 0 {
		return ErrNotFound
	}
	mapping.Content = slices.Delete(mapping.Content, i, i+2)
	return y.write(namespace, doc)
}

func (y *YAML) path(namespace string) string {
	return filepath.Join(y.dir, filepath.FromSlash(namespace)+".yaml")
}

// document puts a mapping into a file that has none yet.
func document(comment string) *yaml.Node {
	return &yaml.Node{Kind: yaml.DocumentNode, HeadComment: comment, Content: []*yaml.Node{{Kind: yaml.MappingNode}}}
}

// read returns the entries of a file and the document they came from, which
// always holds a mapping.
func (y *YAML) read(namespace string) (map[string]Entry, *yaml.Node, error) {
	if err := CheckNamespace(namespace); err != nil {
		return nil, nil, err
	}
	f, err := os.Open(y.path(namespace))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, document(""), nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	var data bytes.Buffer
	if _, err := data.ReadFrom(f); err != nil {
		return nil, nil, err
	}
	var doc yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(data.Bytes()))
	if err := dec.Decode(&doc); err != nil && err != io.EOF {
		return nil, nil, fmt.Errorf("%s: %w", f.Name(), err)
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		return nil, nil, fmt.Errorf("%s: want one document, found something after ---", f.Name())
	}
	if doc.Kind == 0 { // empty, or nothing but comments
		return nil, document(strings.TrimSpace(data.String())), nil
	}
	mapping := doc.Content[0]
	list, err := ParseYAML(namespace, mapping)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", f.Name(), err)
	}
	if mapping.Kind != yaml.MappingNode { // null
		doc.Content[0] = &yaml.Node{Kind: yaml.MappingNode}
	}
	inline(mapping)
	entries := make(map[string]Entry, len(list))
	for _, e := range list {
		e.UpdatedAt = info.ModTime().UTC().Truncate(time.Second)
		entries[e.Key] = e
	}
	return entries, &doc, nil
}

// write replaces the file in one step, so that nobody reads half of it and a
// crash leaves the old one.
func (y *YAML) write(namespace string, doc *yaml.Node) error {
	data, err := encode(namespace, doc)
	if err != nil {
		return err
	}
	target := y.path(namespace)
	mode := fs.FileMode(0o600)
	if info, err := os.Stat(target); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // fails once renamed
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Chmod(mode), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

// encode reads its result again before anybody relies on it. The library writes
// some texts of several lines in a form that it then refuses, for example when
// the first line starts with a tab. In double quotes they are safe.
func encode(namespace string, doc *yaml.Node) ([]byte, error) {
	mapping := doc.Content[0]
	want, err := ParseYAML(namespace, mapping)
	if err != nil {
		return nil, err
	}
	for _, quote := range []bool{false, true} {
		if quote {
			for _, n := range mapping.Content {
				if strings.ContainsAny(n.Value, "\n\u0085\u2028\u2029") {
					n.Style = yaml.DoubleQuotedStyle
				}
			}
		}
		var data bytes.Buffer
		enc := yaml.NewEncoder(&data)
		enc.SetIndent(2)
		if err := enc.Encode(doc); err != nil {
			return nil, err
		}
		var again yaml.Node
		if yaml.Unmarshal(data.Bytes(), &again) != nil || len(again.Content) == 0 {
			continue
		}
		if got, err := ParseYAML(namespace, again.Content[0]); err == nil && slices.Equal(got, want) {
			return data.Bytes(), nil
		}
	}
	return nil, fmt.Errorf("%w value: cannot be written as YAML", ErrInvalid)
}

// inline writes out aliases. Otherwise a change of the value they point to would
// change them as well, or leave them pointing to nothing.
func inline(mapping *yaml.Node) {
	for i, n := range mapping.Content {
		if n.Kind == yaml.AliasNode {
			v := *n.Alias
			v.HeadComment, v.LineComment, v.FootComment = n.HeadComment, n.LineComment, n.FootComment
			mapping.Content[i] = &v
		}
	}
	for _, n := range mapping.Content {
		n.Anchor = ""
	}
}

func find(mapping *yaml.Node, key string) int {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return i
		}
	}
	return -1
}

// ParseYAML reads the entries of one namespace from a mapping of keys to scalars.
func ParseYAML(namespace string, mapping *yaml.Node) ([]Entry, error) {
	if mapping.Kind != yaml.MappingNode {
		if mapping.Tag == "!!null" {
			return nil, nil
		}
		return nil, fmt.Errorf("line %d: want a mapping of keys to values", mapping.Line)
	}
	seen := make(map[string]bool)
	var entries []Entry
	for i := 0; i < len(mapping.Content); i += 2 {
		k, v := mapping.Content[i], mapping.Content[i+1]
		if v.Kind == yaml.AliasNode {
			v = v.Alias
		}
		if v.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("line %d: %s must be a single value, not a list or mapping", k.Line, k.Value)
		}
		if seen[k.Value] {
			return nil, fmt.Errorf("line %d: %s appears twice", k.Line, k.Value)
		}
		seen[k.Value] = true
		e := Entry{Namespace: namespace, Key: k.Value, Value: v.Value, Secret: v.Tag == secretTag}
		if v.Tag == "!!null" {
			e.Value = ""
		}
		if err := e.Check(); err != nil {
			return nil, fmt.Errorf("line %d: %w", k.Line, err)
		}
		entries = append(entries, e)
	}
	return entries, nil
}
