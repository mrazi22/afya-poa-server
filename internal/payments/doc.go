// Package payments is the Payments module: M-Pesa payments (prompt and manual path), confirmation, receipts and refunds.
//
// M0 is the money core: the schema, the state machines of a payment and its attempts, Confirm (the one transaction
// that makes a payment real, with a gapless receipt number and the handler Consultation registers), and the fake
// gateway. The doors to it (routes, jobs, the Daraja adapter) arrive in M1 to M3; see docs/adr/0020.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package payments
