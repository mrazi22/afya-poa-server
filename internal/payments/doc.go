// Package payments is the Payments module: M-Pesa payments (prompt and manual path), confirmation, receipts and refunds.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package payments
