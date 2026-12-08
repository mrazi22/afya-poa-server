// Package wiring is the composition root: the only place where modules meet.
//
// One file per module builds it with its real adapters and satisfies its ports from other
// modules' public APIs. The process files (api, worker, console) say which modules each process
// loads. Removing a module means deleting its folder and its file here; the compiler then lists
// every remaining reference.
package wiring
