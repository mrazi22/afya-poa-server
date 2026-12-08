// Command migrate applies every module's migrations, in dependency order (tenancy first).
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "migrate: not implemented yet")
	os.Exit(1)
}
