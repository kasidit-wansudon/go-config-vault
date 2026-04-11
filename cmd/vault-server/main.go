package main

import (
    "log"
    "net/http"
    "os"
)

func main() {
    port := os.Getenv("PORT")
    if port == "" {
        port = "8080"
    }
    log.Printf("🔐 Config Vault server starting on :%s", port)
    log.Fatal(http.ListenAndServe(":"+port, nil))
}
