// Package consultation is the Consultation module: the consult state machine, scheduling and appointments, and the durable timers behind them.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package consultation
