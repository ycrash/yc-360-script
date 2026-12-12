//go:build linux

// tgkill sends a signal to one thread of a process, which kill cannot: a signal to a
// process goes to whichever of its threads takes it.
//
// Usage: tgkill <pid> <thread id> <signal number>
package main

import (
	"fmt"
	"os"
	"strconv"
	"syscall"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: tgkill <pid> <thread id> <signal number>")
		os.Exit(2)
	}

	numbers := make([]int, 3)

	for i, arg := range os.Args[1:] {
		n, err := strconv.Atoi(arg)
		if err != nil {
			fmt.Fprintf(os.Stderr, "tgkill: %q is not a number\n", arg)
			os.Exit(2)
		}

		numbers[i] = n
	}

	if err := syscall.Tgkill(numbers[0], numbers[1], syscall.Signal(numbers[2])); err != nil {
		fmt.Fprintln(os.Stderr, "tgkill:", err)
		os.Exit(1)
	}
}
