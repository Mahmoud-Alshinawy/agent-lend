package main

import (
	"errors"
	"fmt"
	"golang.org/x/term"
	"os"
)

func cmdConfigGemini(a *app, args []string) error {
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	switch {
	case len(args) == 1 && args[0] == "--status":
		_, err = paths.GeminiKey()
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(a.out, "Gemini Developer API key not configured")
			return nil
		}
		if err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Gemini Developer API key configured (local check only)")
	case len(args) == 1 && args[0] == "--remove":
		if err = paths.RemoveGeminiKey(); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Gemini Developer API key removed")
	case len(args) == 0:
		f, ok := a.in.(*os.File)
		if !ok || !term.IsTerminal(int(f.Fd())) {
			return errors.New("run agent-lend config gemini in a terminal for hidden input")
		}
		fmt.Fprint(a.err, "Native Antigravity borrowing bills your Gemini Developer API account.\nGemini API key (hidden): ")
		key, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(a.err)
		defer clear(key)
		if err != nil {
			return errors.New("could not read Gemini API key")
		}
		if err = paths.SaveGeminiKey(key); err != nil {
			return err
		}
		fmt.Fprintln(a.out, "Gemini Developer API key saved for native Antigravity lending")
	default:
		return usagef("usage: agent-lend config gemini [--status|--remove] (never pass a key on the command line)")
	}
	return nil
}
