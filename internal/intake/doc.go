// Package intake is the Intake module: the patient record, consent, forms and red-flag rules, and uploaded files.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package intake
