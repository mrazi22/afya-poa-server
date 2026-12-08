// Command console is the platform console: a separate binary with its own hostname and database
// role, so it cannot read clinical tables.
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "console: not implemented yet")
	os.Exit(1)
}
