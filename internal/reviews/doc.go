// Package reviews is the Reviews module: review requests to completed patients, the two gates and counts.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package reviews
