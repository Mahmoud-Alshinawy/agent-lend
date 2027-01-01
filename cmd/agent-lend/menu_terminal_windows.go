package main

import "os"

func ttyNames() (in, out string) { return "CONIN$", "CONOUT$" }

func ownsTerminal(*os.File) bool { return true }
