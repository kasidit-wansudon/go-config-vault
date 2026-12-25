// Watch prints a configuration value, and again each time it changes.
//
//	VAULT_TOKEN=... go run ./examples/watch app/production database_url
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"

	vault "github.com/kasidit-wansudon/go-config-vault/client"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: watch <namespace> <key>")
	}
	namespace, key := os.Args[1], os.Args[2]
	addr := os.Getenv("VAULT_ADDR")
	if addr == "" {
		addr = "http://localhost:8080"
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	client := vault.NewClient(addr,
		vault.WithNamespace(namespace),
		vault.WithAuthToken(os.Getenv("VAULT_TOKEN")),
		vault.WithErrorHandler(func(err error) { log.Print(err) }),
	)
	defer client.Close()

	value, err := client.Lookup(ctx, key)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("now    ", value)
	client.Watch(key, func(v string) { fmt.Println("changed", v) })
	<-ctx.Done()
}
