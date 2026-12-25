package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/kasidit-wansudon/go-config-vault/backend"
	"github.com/kasidit-wansudon/go-config-vault/server"
)

// config is the configuration file. Fields of type envString may contain
// ${NAME}, which is replaced by that environment variable.
type config struct {
	Server struct {
		Host          string
		Port          int           // 0 takes any free one
		TLSCert       string        `yaml:"tls_cert"`
		TLSKey        string        `yaml:"tls_key"`
		PollInterval  time.Duration `yaml:"poll_interval"`
		EncryptionKey envString     `yaml:"encryption_key"`
		AuthToken     envString     `yaml:"auth_token"`
		Tokens        []struct {
			Name        string
			Token       envString
			Namespaces  []string
			Write       bool
			ReadSecrets bool `yaml:"read_secrets"`
		}
	}
	Backends []struct {
		Type        string
		Path        string    // yaml
		DSN         envString // mysql
		CreateTable bool      `yaml:"create_table"` // mysql
		Prefix      string    // env
		Secrets     []string  // env
	}
	Namespaces map[string]yaml.Node
}

type envString string

var variable = regexp.MustCompile(`\$\{(\w+)\}`)

func (s *envString) UnmarshalYAML(n *yaml.Node) error {
	var missing []string
	*s = envString(variable.ReplaceAllStringFunc(n.Value, func(m string) string {
		name := m[2 : len(m)-1]
		v := os.Getenv(name)
		if v == "" {
			missing = append(missing, name)
		}
		return v
	}))
	if missing != nil {
		return fmt.Errorf("line %d: environment variable %v is not set", n.Line, missing)
	}
	return nil
}

func readConfig(file string) (*config, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var c config
	c.Server.Port = 8080
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true) // a misspelt "read_secrets" should not go unnoticed
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if (c.Server.TLSCert == "") != (c.Server.TLSKey == "") {
		return nil, fmt.Errorf("%s: tls_cert and tls_key belong together", file)
	}
	for _, t := range c.Server.Tokens {
		if len(t.Namespaces) == 0 { // forgetting them must not mean all
			return nil, fmt.Errorf(`%s: token %q: name its namespaces, or ["*/*"] for all`, file, t.Name)
		}
	}
	return &c, nil
}

func (c *config) tokens() []server.Token {
	var all []server.Token
	if c.Server.AuthToken != "" {
		all = append(all, server.Token{Name: "admin", Value: string(c.Server.AuthToken), Write: true})
	}
	for _, t := range c.Server.Tokens {
		all = append(all, server.Token{
			Name: t.Name, Value: string(t.Token), Namespaces: t.Namespaces, Write: t.Write, ReadSecrets: t.ReadSecrets,
		})
	}
	return all
}

// backend builds the stack: the backends in the order of the file, and the
// namespaces of the file itself as defaults at the bottom.
func (c *config) backend(ctx context.Context) (_ backend.Backend, _ func(), err error) {
	var closers []func() error
	closeAll := func() {
		for _, f := range closers {
			f()
		}
	}
	defer func() {
		if err != nil {
			closeAll()
		}
	}()

	var key []byte
	if c.Server.EncryptionKey != "" {
		if key, err = base64.StdEncoding.DecodeString(string(c.Server.EncryptionKey)); err != nil {
			return nil, nil, errors.New("encryption_key is not base64")
		}
	}
	var stack backend.Stack
	for i, b := range c.Backends {
		var one backend.Backend
		switch b.Type {
		case "yaml":
			one, err = backend.NewYAML(b.Path)
		case "mysql":
			var db *backend.MySQL
			if db, err = backend.OpenMySQL(ctx, string(b.DSN)); err == nil {
				closers = append(closers, db.Close)
				if one = db; b.CreateTable {
					err = db.CreateTable(ctx)
				}
			}
		case "env":
			if b.Prefix == "" {
				err = errors.New("prefix is missing")
				break
			}
			one, err = backend.FromEnv(os.Environ(), b.Prefix, b.Secrets)
		default:
			err = errors.New("want yaml, mysql or env")
		}
		if err != nil {
			return nil, nil, fmt.Errorf("backend %d (%s): %w", i+1, b.Type, err)
		}
		if one, err = backend.Seal(one, key); err != nil {
			return nil, nil, err
		}
		stack = append(stack, one)
	}

	var defaults []backend.Entry
	for ns, node := range c.Namespaces {
		entries, err := backend.ParseYAML(ns, &node)
		if err != nil {
			return nil, nil, fmt.Errorf("namespace %s: %w", ns, err)
		}
		defaults = slices.Concat(defaults, entries)
	}
	bottom, err := backend.NewStatic(defaults...)
	if err != nil {
		return nil, nil, err
	}
	return append(stack, bottom), closeAll, nil
}
