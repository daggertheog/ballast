// Command ballast-server serves the demo locally or in a container.
package main

import (
	"bufio"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/daggertheog/ballast/internal/web"
)

func main() {
	loadDotEnv(".env.local")
	addr := ":" + envOr("PORT", "8080")
	cfg := web.ConfigFromEnv()
	if cfg.Password == "" {
		log.Println("warning: BALLAST_PASSWORD is not set; every authenticated route will refuse access")
	}
	log.Printf("ballast demo on %s", addr)
	log.Fatal(http.ListenAndServe(addr, web.Handler(cfg)))
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(strings.TrimSpace(sc.Text()), "=")
		if ok && !strings.HasPrefix(k, "#") && os.Getenv(strings.TrimSpace(k)) == "" {
			os.Setenv(strings.TrimSpace(k), strings.Trim(strings.TrimSpace(v), `"'`))
		}
	}
}
