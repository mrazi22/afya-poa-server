// Package messaging is the Messaging module: the only sender of SMS and email: templates, consent classes, credits and short links.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package messaging
