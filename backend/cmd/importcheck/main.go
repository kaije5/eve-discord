// Command importcheck fails when the package graph breaks the module boundaries.
// Usage: go run ./cmd/importcheck [dir]   (dir defaults to the current module)
package main

import (
	"fmt"
	"os"

	"github.com/kaije5/eve-discord/backend/internal/archcheck"
)

func main() {
	dir := "."
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	violations, err := archcheck.CheckDir(dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "importcheck:", err)
		os.Exit(2)
	}
	for _, v := range violations {
		fmt.Fprintln(os.Stderr, v)
	}
	if len(violations) > 0 {
		fmt.Fprintf(os.Stderr, "importcheck: %d violation(s)\n", len(violations))
		os.Exit(1)
	}
	fmt.Println("importcheck: ok")
}
