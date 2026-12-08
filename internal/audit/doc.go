// Package audit is the Audit module: the append-only accountability record of who did what, when and why, chained per clinic and witnessed off the server.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package audit
