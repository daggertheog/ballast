// Package handler is the Vercel Go function entrypoint. All routes are rewritten here.
package handler

import (
	"net/http"
	"sync"

	"github.com/daggertheog/ballast/internal/web"
)

var (
	once sync.Once
	h    http.Handler
)

func Handler(w http.ResponseWriter, r *http.Request) {
	once.Do(func() { h = web.Handler(web.ConfigFromEnv()) })
	h.ServeHTTP(w, r)
}
