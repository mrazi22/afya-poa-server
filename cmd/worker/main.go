// Command worker runs one background role per process: relay, timers, notify, calendar or
// documents. One binary, started once per role in production.
package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
)

var roles = []string{"relay", "timers", "notify", "calendar", "documents"}

func main() {
	role := flag.String("role", "", "role to run: relay, timers, notify, calendar or documents")
	flag.Parse()

	if !slices.Contains(roles, *role) {
		fmt.Fprintf(os.Stderr, "worker: -role must be one of %v\n", roles)
		os.Exit(2)
	}
	fmt.Fprintf(os.Stderr, "worker: role %q is not implemented yet\n", *role)
	os.Exit(1)
}
