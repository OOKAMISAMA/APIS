//go:build !embed_web

package webui

import "io/fs"

// DistFS returns (nil, false) when the binary is compiled without -tags embed_web,
// ensuring `go test ./...` and default `go build` never fail when web/dist is absent.
func DistFS() (fs.FS, bool) {
	return nil, false
}
