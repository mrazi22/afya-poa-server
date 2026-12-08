// Package identity is the Identity module: staff and patient sign-in, memberships and roles, doctor registration and the Google connection.
//
// Other modules import only this package (its api.go and events.go), never anything under
// internal/. They meet in internal/wiring, not by importing each other.
package identity
