// Package tenancy is the Tenancy module: clinic identity, lifecycle, plans and invoices, the platform console, and the tenant context every request runs in.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package tenancy
