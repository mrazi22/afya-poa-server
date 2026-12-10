// Package crypto holds the platform's cryptographic helpers: keyed hashes of values that must be
// comparable but not readable (KeyedHasher), and, later, envelope encryption with per-clinic keys
// held in Infisical.
//
// Shared library. It imports no module and not internal/wiring.
package crypto
