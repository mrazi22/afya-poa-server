// Package records is the Records module: reports, prescriptions, tests, the thread and record export.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package records
