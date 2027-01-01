//go:build noui

package ui

import (
	"context"
	"net/http"

	"github.com/adityahimaone/orbit-gateway/internal/server"
)

// Options is what the page would need. This build has the engine only.
type Options struct {
	Server  *server.Server
	Version string
	Change  func(ctx context.Context, text string) string
}

// Handler serves nothing: this build was made without the page.
func Handler(Options) http.Handler { return http.NotFoundHandler() }
