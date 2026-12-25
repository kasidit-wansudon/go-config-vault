package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// writable returns the backends that must behave the same. MySQL only takes
// part if VAULT_TEST_MYSQL_DSN names a database; its table is emptied.
func writable(t *testing.T) map[string]Backend {
	y, err := NewYAML(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inner, err := NewYAML(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s, err := Seal(inner, make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]Backend{"yaml": y, "sealed yaml": s}
	if dsn := os.Getenv("VAULT_TEST_MYSQL_DSN"); dsn != "" {
		m, err := OpenMySQL(t.Context(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { m.Close() })
		if err := errors.Join(m.CreateTable(t.Context()), m.CreateTable(t.Context())); err != nil {
			t.Fatal(err)
		}
		if _, err := m.db.Exec("DELETE FROM config_entries"); err != nil {
			t.Fatal(err)
		}
		all["mysql"] = m
	}
	return all
}

func TestContract(t *testing.T) {
	for name, b := range writable(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			const ns = "shop/production"
			if _, err := b.Get(ctx, ns, "x"); !errors.Is(err, ErrNotFound) {
				t.Errorf("Get of nothing: %v", err)
			}
			if err := b.Delete(ctx, ns, "x"); !errors.Is(err, ErrNotFound) {
				t.Errorf("Delete of nothing: %v", err)
			}
			// Values that a careless YAML or SQL layer would change.
			values := map[string]string{
				"number": "08080", "bool": "yes", "null": "null", "tilde": "~", "empty": "", "space": "  x ",
				"lines": "a\nb\n\n", "crlf": "a\r\nb", "thai": "สวัสดี 🚲", "quote": `'"\`, "colon": "a: b # c",
				"tab": "\ta\nb", "separator": "\t\u2028\n\u0085", "bell": "\a\n\ufeff",
				"tag": "!secret x", "sql": "'; DROP TABLE config_entries; --", "case": "lower", "CASE": "upper",
				"long": strings.Repeat("é", MaxValueSize/2),
			}
			before := time.Now().Add(-2 * time.Second)
			for k, v := range values {
				if err := b.Set(ctx, Entry{Namespace: ns, Key: k, Value: v, Secret: len(k)%2 == 0}); err != nil {
					t.Fatalf("Set %s: %v", k, err)
				}
			}
			list, err := b.List(ctx, ns)
			if err != nil || len(list) != len(values) {
				t.Fatalf("List: %d entries, %v", len(list), err)
			}
			if !slices.IsSortedFunc(list, func(a, b Entry) int { return strings.Compare(a.Key, b.Key) }) {
				t.Errorf("not ordered: %v", list)
			}
			for _, e := range list {
				got, err := b.Get(ctx, ns, e.Key)
				if err != nil || got != e || e.Namespace != ns {
					t.Errorf("Get and List differ for %s: %v", e.Key, err)
				}
				if e.Value != values[e.Key] || e.Secret != (len(e.Key)%2 == 0) {
					t.Errorf("%s = %.40q (secret %t), want %.40q", e.Key, e.Value, e.Secret, values[e.Key])
				}
				if e.UpdatedAt.Before(before) || e.UpdatedAt.After(time.Now().Add(2*time.Second)) {
					t.Errorf("%s updated at %v, now is %v", e.Key, e.UpdatedAt, time.Now())
				}
			}

			if err := b.Set(ctx, Entry{Namespace: ns, Key: "bool", Value: "changed"}); err != nil {
				t.Fatal(err)
			}
			if e, _ := b.Get(ctx, ns, "bool"); e.Value != "changed" || e.Secret {
				t.Errorf("after overwrite: %v", e)
			}
			b.Set(ctx, Entry{Namespace: "a/b", Key: "k", Value: "v"})
			if names, err := b.Namespaces(ctx); err != nil || !slices.Equal(names, []string{"a/b", ns}) {
				t.Errorf("Namespaces = %v, %v", names, err)
			}
			if err := b.Delete(ctx, "a/b", "k"); err != nil {
				t.Error(err)
			}
			if names, _ := b.Namespaces(ctx); !slices.Equal(names, []string{ns}) {
				t.Errorf("a namespace without entries is still listed: %v", names)
			}
			for _, bad := range []Entry{
				{Namespace: "../etc", Key: "k"}, {Namespace: "a/..", Key: "k"}, {Namespace: "a/b/c", Key: "k"},
				{Namespace: "A/b", Key: "k"}, {Namespace: "a/b", Key: ""}, {Namespace: "a/b", Key: "x/y"},
				{Namespace: "a/b", Key: "k", Value: "\x00"}, {Namespace: "a/b", Key: "k", Value: strings.Repeat("x", MaxValueSize+1)},
			} {
				if err := b.Set(ctx, bad); !errors.Is(err, ErrInvalid) {
					t.Errorf("Set %.20q %q: %v", bad.Namespace, bad.Key, err)
				}
			}
		})
	}
}

func TestConcurrentWritesAreAllKept(t *testing.T) {
	for name, b := range writable(t) {
		t.Run(name, func(t *testing.T) {
			var wg sync.WaitGroup
			for i := range 30 {
				wg.Go(func() {
					if err := b.Set(t.Context(), Entry{Namespace: "a/b", Key: fmt.Sprint("k", i), Value: "v"}); err != nil {
						t.Error(err)
					}
				})
				wg.Go(func() { // a reader must never see half a file
					if _, err := b.List(t.Context(), "a/b"); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if list, _ := b.List(t.Context(), "a/b"); len(list) != 30 {
				t.Errorf("%d of 30 entries left", len(list))
			}
		})
	}
}

func yamlFile(t *testing.T, content string) (*YAML, string) {
	dir := t.TempDir()
	file := filepath.Join(dir, "app", "production.yaml")
	if err := errors.Join(os.Mkdir(filepath.Dir(file), 0o755), os.WriteFile(file, []byte(content), 0o640)); err != nil {
		t.Fatal(err)
	}
	y, err := NewYAML(dir)
	if err != nil {
		t.Fatal(err)
	}
	return y, file
}

func TestYAMLKeepsWhatPeopleWrote(t *testing.T) {
	y, file := yamlFile(t, `# Owned by the shop team.

# Same as in nginx.conf.
port: 8080 # behind nginx
# Rotate in March.
token: !secret old
unused: x
`)
	ctx := t.Context()
	if e, err := y.Get(ctx, "app/production", "port"); err != nil || e.Value != "8080" {
		t.Errorf("port = %v, %v", e, err)
	}
	err := errors.Join(
		y.Set(ctx, Entry{Namespace: "app/production", Key: "token", Value: "new", Secret: true}),
		y.Set(ctx, Entry{Namespace: "app/production", Key: "port", Value: "9090"}),
		y.Set(ctx, Entry{Namespace: "app/production", Key: "zone", Value: "mx"}),
		y.Delete(ctx, "app/production", "unused"),
	)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(file)
	want := `# Owned by the shop team.

# Same as in nginx.conf.
port: "9090" # behind nginx
# Rotate in March.
token: !secret new
zone: mx
`
	if string(got) != want {
		t.Errorf("file is now\n%s\nwant\n%s", got, want)
	}
	if info, _ := os.Stat(file); info.Mode().Perm() != 0o640 {
		t.Errorf("mode changed to %v", info.Mode())
	}
	if rest, _ := filepath.Glob(filepath.Join(filepath.Dir(file), ".tmp-*")); len(rest) > 0 {
		t.Errorf("left behind: %v", rest)
	}
}

// The rest of a file is written again too. This text of two lines can be typed
// by hand, but the YAML library does not write it in a way it can read.
func TestYAMLSurvivesTabs(t *testing.T) {
	y, _ := yamlFile(t, "script: |2\n  \tone\n  two\n")
	if err := y.Set(t.Context(), Entry{Namespace: "app/production", Key: "other", Value: "x"}); err != nil {
		t.Fatal(err)
	}
	if e, err := y.Get(t.Context(), "app/production", "script"); err != nil || e.Value != "\tone\ntwo\n" {
		t.Errorf("script = %q, %v", e.Value, err)
	}
}

// An alias must keep its value when the one it points to changes or goes.
func TestYAMLAliases(t *testing.T) {
	const content = "main: &db !secret one\nreplica: *db # for reports\n"
	for want, change := range map[string]func(*YAML) error{
		"replica: !secret one # for reports\nmain: two\n": func(y *YAML) error {
			return errors.Join(y.Delete(t.Context(), "app/production", "main"),
				y.Set(t.Context(), Entry{Namespace: "app/production", Key: "main", Value: "two"}))
		},
		"main: two\nreplica: !secret one # for reports\n": func(y *YAML) error {
			return y.Set(t.Context(), Entry{Namespace: "app/production", Key: "main", Value: "two"})
		},
	} {
		y, file := yamlFile(t, content)
		if err := change(y); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(file); string(got) != want {
			t.Errorf("file is now\n%s\nwant\n%s", got, want)
		}
	}
}

func TestYAMLMistakesNameTheLine(t *testing.T) {
	for content, want := range map[string]string{
		"a: 1\nb: [1, 2]\n":  "line 2",
		"a: 1\nb: 2\na: 3\n": "line 3",
		"- a\n":              "line 1",
		"a: 1\nb c: 2\n":     "line 2",
		"a: 'x\n":            "production.yaml",
		"a: 1\n---\nb: 2\n":  "one document",
	} {
		y, file := yamlFile(t, content)
		if _, err := y.List(t.Context(), "app/production"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", content, err)
		}
		// A file we do not understand must not be overwritten.
		if err := y.Set(t.Context(), Entry{Namespace: "app/production", Key: "k"}); err == nil {
			t.Errorf("%q: Set went through", content)
		}
		if now, _ := os.ReadFile(file); string(now) != content {
			t.Errorf("%q was changed to %q", content, now)
		}
	}
	for _, content := range []string{"", "# later\n", "null\n", "{}\n"} {
		y, file := yamlFile(t, content)
		if list, err := y.List(t.Context(), "app/production"); err != nil || len(list) != 0 {
			t.Errorf("%q: %v, %v", content, list, err)
		}
		err := y.Set(t.Context(), Entry{Namespace: "app/production", Key: "k", Value: "v"})
		if list, listErr := y.List(t.Context(), "app/production"); errors.Join(err, listErr) != nil || len(list) != 1 {
			t.Errorf("%q after Set: %v, %v, %v", content, list, err, listErr)
		}
		if now, _ := os.ReadFile(file); strings.HasPrefix(content, "#") && string(now) != "# later\n\nk: v\n" {
			t.Errorf("%q became %q", content, now)
		}
	}
}

func TestSeal(t *testing.T) {
	ctx := t.Context()
	raw, _ := yamlFile(t, "")
	key := []byte("0123456789abcdef0123456789abcdef")
	b, err := Seal(raw, key)
	if err != nil {
		t.Fatal(err)
	}
	const ns = "app/production"
	b.Set(ctx, Entry{Namespace: ns, Key: "a", Value: "hunter2", Secret: true})
	b.Set(ctx, Entry{Namespace: ns, Key: "open", Value: "hello"})

	stored, _ := raw.Get(ctx, ns, "a")
	if strings.Contains(stored.Value, "hunter2") || !strings.HasPrefix(stored.Value, sealPrefix) {
		t.Fatalf("stored as %q", stored.Value)
	}
	if e, _ := raw.Get(ctx, ns, "open"); e.Value != "hello" {
		t.Errorf("ordinary values should stay readable, got %q", e.Value)
	}
	if e, err := b.Get(ctx, ns, "a"); err != nil || e.Value != "hunter2" {
		t.Errorf("Get = %q, %v", e.Value, err)
	}

	// Somebody with access to the file, but not to the key, removes the mark ...
	raw.Set(ctx, Entry{Namespace: ns, Key: "a", Value: stored.Value})
	if e, err := b.Get(ctx, ns, "a"); err != nil || !e.Secret {
		t.Errorf("the value lost its secrecy: %v, %v", e, err)
	}
	// ... or moves the value to a key or namespace that is shown to more people.
	raw.Set(ctx, Entry{Namespace: ns, Key: "b", Value: stored.Value})
	raw.Set(ctx, Entry{Namespace: "app/staging", Key: "a", Value: stored.Value})
	for _, at := range [][2]string{{ns, "b"}, {"app/staging", "a"}} {
		if e, err := b.Get(ctx, at[0], at[1]); err == nil {
			t.Errorf("opened at %v: %v", at, e)
		}
	}

	if err := b.Set(ctx, Entry{Namespace: ns, Key: "c", Value: sealPrefix + "x"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a value that looks sealed: %v", err)
	}
	other, _ := Seal(raw, make([]byte, 32))
	none, _ := Seal(raw, nil)
	for name, b := range map[string]Backend{"wrong key": other, "no key": none} {
		if e, err := b.Get(ctx, ns, "a"); err == nil {
			t.Errorf("%s: got %q", name, e.Value)
		}
	}
	if _, err := Seal(raw, []byte("short")); err == nil {
		t.Error("a short key was accepted")
	}
}

// down is a backend whose database is away.
type down struct{ Backend }

var errDown = errors.New("connection refused")

func (down) Get(context.Context, string, string) (Entry, error) { return Entry{}, errDown }
func (down) List(context.Context, string) ([]Entry, error)      { return nil, errDown }
func (down) Set(context.Context, Entry) error                   { return errDown }

func TestStack(t *testing.T) {
	ctx := t.Context()
	const ns = "app/production"
	env, err := FromEnv([]string{
		"PATH=/bin", "CFG__APP__PRODUCTION__DB_PASSWORD=a=b", "CFG__APP__PRODUCTION__PORT=1", "CFGX__A__B__C=1",
	}, "CFG", []string{"*_password"})
	if err != nil {
		t.Fatal(err)
	}
	file, _ := yamlFile(t, "port: 2\nhost: file\n")
	defaults, _ := NewStatic(Entry{Namespace: ns, Key: "port", Value: "3"}, Entry{Namespace: ns, Key: "host", Value: "default"},
		Entry{Namespace: "app/staging", Key: "host", Value: "s"})
	s := Stack{env, file, defaults}

	list, err := s.List(ctx, ns)
	if got := fmt.Sprint(list); err != nil || got != "[app/production/db_password=*** app/production/host=file app/production/port=1]" {
		t.Errorf("List = %v, %v", got, err)
	}
	for _, e := range list {
		if got, err := s.Get(ctx, ns, e.Key); err != nil || got != e {
			t.Errorf("Get and List differ: %v, %v", got, err)
		}
	}
	if names, _ := s.Namespaces(ctx); !slices.Equal(names, []string{ns, "app/staging"}) {
		t.Errorf("Namespaces = %v", names)
	}

	if err := s.Set(ctx, Entry{Namespace: ns, Key: "port", Value: "4"}); !errors.Is(err, ErrShadowed) {
		t.Errorf("Set of a key fixed by the environment: %v", err)
	}
	if err := s.Delete(ctx, ns, "port"); !errors.Is(err, ErrShadowed) {
		t.Errorf("Delete of a key fixed by the environment: %v", err)
	}
	if e, _ := file.Get(ctx, ns, "port"); e.Value != "2" {
		t.Errorf("the refused change was made anyway: %v", e)
	}
	if err := s.Delete(ctx, ns, "host"); err != nil {
		t.Error(err)
	}
	if e, _ := s.Get(ctx, ns, "host"); e.Value != "default" {
		t.Errorf("after Delete: %v, want the default", e)
	}
	if err := s.Delete(ctx, ns, "host"); err == nil {
		t.Error("a default cannot be deleted")
	}
	if err := (Stack{defaults}).Set(ctx, Entry{Namespace: ns, Key: "new"}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("nothing writable: %v", err)
	}

	broken := Stack{down{}, defaults}
	if e, err := broken.Get(ctx, ns, "port"); !errors.Is(err, errDown) {
		t.Errorf("an outage must not reveal the default: %v, %v", e, err)
	}
	if _, err := broken.List(ctx, ns); !errors.Is(err, errDown) {
		t.Errorf("List during an outage: %v", err)
	}
}

func TestSecretsAreNotPrinted(t *testing.T) {
	e := Entry{Namespace: "a/b", Key: "k", Value: "hunter2", Secret: true}
	var log strings.Builder
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "entry", e, "list", []Entry{e})
	js, _ := json.Marshal([]Entry{e})
	for _, s := range []string{fmt.Sprint(e), fmt.Sprintf("%+v %#v %s", e, e, []Entry{e}), log.String(), string(js)} {
		if strings.Contains(s, "hunter2") || !strings.Contains(s, "a/b/k") {
			t.Errorf("printed as %s", s)
		}
	}
}
