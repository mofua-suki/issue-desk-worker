// Command check-test-quality checks test quality rules from the repository root.
package main

import (
	"fmt"
	"os"

	"issue-desk-worker/internal/testlint"
)

func main() {
	problems, err := testlint.CheckRepository(".")
	for _, problem := range problems {
		fmt.Fprintln(os.Stderr, problem)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	if err != nil || len(problems) != 0 {
		os.Exit(1)
	}
}
