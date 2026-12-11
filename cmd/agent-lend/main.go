// Command agent-lend borrows and lends Claude Code quota between paired
// machines. See `agent-lend help`.
package main

import "os"

func main() {
	os.Exit(run(os.Args[1:], streams{in: os.Stdin, out: os.Stdout, err: os.Stderr}))
}
