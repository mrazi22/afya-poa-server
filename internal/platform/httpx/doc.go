// Package httpx holds the small pieces every HTTP handler of the API shares: the request id, the
// recovery from a panic, and the one way a response and an error are written as JSON.
//
// It does not route: Go's http.ServeMux does, with one pattern per route ("GET /v1/..."). A module
// returns its routes as []Route and wiring mounts them, so a module never sees the server.
//
// Shared library. It imports no module and not internal/wiring.
package httpx
