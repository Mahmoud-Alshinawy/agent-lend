package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/agent-lend/agent-lend/internal/config"
	"github.com/agent-lend/agent-lend/internal/lender"
)

func cmdInit(ctx context.Context, a *app, args []string) error {
	fs := a.flags("init", "")
	nameFlag := fs.String("name", "", "display name other machines see (default: this machine's hostname)")
	if err := parseNoArgs(fs, args); err != nil {
		return err
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	lcfg, err := loadLender(paths)
	if err != nil {
		return err
	}
	bcfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}

	host, _ := os.Hostname()
	name := firstNonEmpty(strings.TrimSpace(*nameFlag), lcfg.DisplayName, bcfg.DisplayName, host)
	if name == "" {
		name = "agent-lend"
	}

	roleIdx, err := a.pick("How will you use this machine?", "Pick a role", []string{
		"Lend my agents to others (and borrow too)",
		"Just borrow from someone else",
	}, 0)
	if err != nil {
		return err
	}
	lends := roleIdx == 0

	bcfg.DisplayName = name
	if err := config.SaveBorrowerConfig(paths.BorrowerConfigPath(), bcfg); err != nil {
		return err
	}
	if !lends {
		fmt.Fprintf(a.out, "Ready as %s! Ask the lender to run `agent-lend invite`, then run `agent-lend join` here.\n", name)
		return nil
	}

	reservePresets := []int{25, 40, 15}
	resIdx, err := a.pick("Lender safety reserve (% of your 5-hour quota never lent out):", "Pick reserve", []string{
		"25% (Recommended)",
		"40% (Conservative)",
		"15% (Generous)",
		"Custom %...",
	}, 0)
	if err != nil {
		return err
	}
	var reserve int
	if resIdx < len(reservePresets) {
		reserve = reservePresets[resIdx]
	} else {
		v, err := a.promptInt("Safety reserve % (1-99)", 1, 99)
		if err != nil {
			return err
		}
		reserve = int(v)
	}
	if lender.ValidateReservePct(reserve) != nil {
		return usagef("reserve must be a whole number between 1 and 99, not %d", reserve)
	}

	lcfg.DisplayName = name
	lcfg.ReservePct = reserve
	if err := config.SaveLenderConfig(paths.LenderConfigPath(), lcfg); err != nil {
		return err
	}

	startIdx, err := a.pick("Start the lender daemon automatically at login?", "Auto-start", []string{
		"Yes, install and start now (Recommended)",
		"No, I'll start it manually with `agent-lend lend`",
	}, 0)
	if err != nil {
		return err
	}
	if startIdx == 0 {
		in, err := a.installer()
		if err != nil {
			return err
		}
		if err := in.Install(ctx); err != nil {
			return fmt.Errorf("install auto-start: %w", err)
		}
		fmt.Fprintf(a.out, "Ready as %s (reserve %d%%, daemon running).\n", name, reserve)
		fmt.Fprintln(a.out, "Next: run `agent-lend invite` to pair a friend, or `agent-lend watch` for the live dashboard.")
	} else {
		fmt.Fprintf(a.out, "Ready as %s (reserve %d%%).\n", name, reserve)
		fmt.Fprintln(a.out, "Next: run `agent-lend lend` when you want to start lending, then `agent-lend invite`.")
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
		fmt.Fprintln(a.out, "If LAN pairing times out, run `agent-lend doctor` here for firewall guidance. Only allow trusted borrowers.")
	}
	return nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func loadLender(p config.Paths) (config.LenderConfig, error) {
	cfg, err := config.LoadLenderConfig(p.LenderConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return config.DefaultLenderConfig(), nil
	}
	return cfg, err
}

func loadBorrower(p config.Paths) (config.BorrowerConfig, error) {
	cfg, err := config.LoadBorrowerConfig(p.BorrowerConfigPath())
	if errors.Is(err, os.ErrNotExist) {
		return config.DefaultBorrowerConfig(), nil
	}
	return cfg, err
}

func cmdConfig(_ context.Context, a *app, args []string) error {
	if len(args) > 0 && args[0] == "gemini" {
		return cmdConfigGemini(a, args[1:])
	}
	fs := a.flags("config", "get|set <key> [value]")
	fs.Usage = func() {
		fmt.Fprintln(a.err, "Usage: agent-lend config get <key>")
		fmt.Fprintln(a.err, "       agent-lend config gemini [--status|--remove]")
		fmt.Fprintln(a.err, "       agent-lend config set <key> <value>")
		fmt.Fprintln(a.err, "\nKeys:")
		for _, k := range configKeys() {
			fmt.Fprintf(a.err, "  %s\n", k)
		}
		fmt.Fprintln(a.err, "\nBefore enabling lender.opencode_go_enabled, confirm Use balance is off and the paid budget is $0 in the OpenCode workspace.")
	}
	pos, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		fs.Usage()
		return usagef("config needs get or set and a key")
	}
	paths, err := a.resolvePaths()
	if err != nil {
		return err
	}
	section, field, ok := strings.Cut(pos[1], ".")
	if !ok || (section != "lender" && section != "borrower") {
		return usagef("unknown key %q (run `agent-lend config -h` for the list)", pos[1])
	}

	switch pos[0] {
	case "get":
		if len(pos) != 2 {
			return usagef("config get takes one key")
		}
		var target any
		if section == "lender" {
			cfg, err := loadLender(paths)
			if err != nil {
				return err
			}
			target = &cfg
		} else {
			cfg, err := loadBorrower(paths)
			if err != nil {
				return err
			}
			target = &cfg
		}
		v, err := getField(target, field)
		if err != nil {
			return usageError{err.Error()}
		}
		fmt.Fprintln(a.out, v)
		return nil
	case "set":
		if len(pos) != 3 {
			return usagef("config set takes a key and a value")
		}
		return a.setConfigKey(paths, section, field, pos[2])
	}
	return usagef("config needs get or set, not %q", pos[0])
}

// setConfigKey validates and saves one lender.* or borrower.* setting.
func (a *app) setConfigKey(paths config.Paths, section, field, raw string) error {
	if section == "lender" {
		cfg, err := loadLender(paths)
		if err != nil {
			return err
		}
		if err := setField(&cfg, field, raw); err != nil {
			return usageError{err.Error()}
		}
		if field == "reserve_pct" {
			if err := lender.ValidateReservePct(cfg.ReservePct); err != nil {
				return usageError{err.Error()}
			}
		}
		if field == "opencode_go_enabled" && cfg.OpenCodeGoEnabled {
			fmt.Fprintln(a.err, "Confirm Use balance is off and the paid budget is $0 in the OpenCode workspace before enabling Go lending. Agent-lend cannot verify these settings.")
		}
		return config.SaveLenderConfig(paths.LenderConfigPath(), cfg)
	}
	if section != "borrower" {
		return usagef("unknown key %q (run `agent-lend config -h` for the list)", section+"."+field)
	}
	cfg, err := loadBorrower(paths)
	if err != nil {
		return err
	}
	if err := setField(&cfg, field, raw); err != nil {
		return usageError{err.Error()}
	}
	return config.SaveBorrowerConfig(paths.BorrowerConfigPath(), cfg)
}

var durationType = reflect.TypeOf(config.Duration{})

// configKeys lists every settable key, derived from the config structs'
// JSON names so the CLI never drifts from the files.
func configKeys() []string {
	var keys []string
	for prefix, v := range map[string]any{"lender": config.LenderConfig{}, "borrower": config.BorrowerConfig{}} {
		t := reflect.TypeOf(v)
		for i := 0; i < t.NumField(); i++ {
			keys = append(keys, prefix+"."+jsonName(t.Field(i)))
		}
	}
	sort.Strings(keys)
	return keys
}

func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	if name == "" {
		return f.Name
	}
	return name
}

func lookupField(ptr any, key string) (reflect.Value, error) {
	v := reflect.ValueOf(ptr).Elem()
	for i := 0; i < v.NumField(); i++ {
		if jsonName(v.Type().Field(i)) == key {
			return v.Field(i), nil
		}
	}
	if _, ok := ptr.(*config.LenderConfig); ok && slices.Contains(config.ChatOnlyLenderKeys, key) {
		return reflect.Value{}, fmt.Errorf("lender.%s only affected chat mode, which was removed", key)
	}
	return reflect.Value{}, fmt.Errorf("unknown key %q (run `agent-lend config -h` for the list)", key)
}

func getField(ptr any, key string) (string, error) {
	f, err := lookupField(ptr, key)
	if err != nil {
		return "", err
	}
	switch {
	case f.Type() == durationType:
		return f.Interface().(config.Duration).String(), nil
	case f.Kind() == reflect.Slice:
		return strings.Join(f.Interface().([]string), ","), nil
	case isBoolPtr(f):
		// Optional booleans (share_usage_summary) default to on when unset.
		return strconv.FormatBool(f.IsNil() || f.Elem().Bool()), nil
	}
	return fmt.Sprint(f.Interface()), nil
}

func setField(ptr any, key, raw string) error {
	f, err := lookupField(ptr, key)
	if err != nil {
		return err
	}
	switch {
	case f.Type() == durationType:
		d, err := time.ParseDuration(raw)
		if err != nil {
			return fmt.Errorf("%s needs a duration like 30m or 2h: %w", key, err)
		}
		f.Set(reflect.ValueOf(config.DurationOf(d)))
	case f.Kind() == reflect.String:
		f.SetString(raw)
	case f.Kind() == reflect.Int:
		n, err := strconv.Atoi(raw)
		if err != nil {
			return fmt.Errorf("%s needs a whole number", key)
		}
		f.SetInt(int64(n))
	case f.Kind() == reflect.Bool:
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return fmt.Errorf("%s needs true or false", key)
		}
		f.SetBool(b)
	case isBoolPtr(f):
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return fmt.Errorf("%s needs true or false", key)
		}
		f.Set(reflect.ValueOf(&b))
	case f.Kind() == reflect.Slice:
		var items listFlag
		_ = items.Set(raw)
		f.Set(reflect.ValueOf([]string(items)))
	default:
		return fmt.Errorf("%s cannot be set from the command line", key)
	}
	return nil
}

func isBoolPtr(f reflect.Value) bool {
	return f.Kind() == reflect.Pointer && f.Type().Elem().Kind() == reflect.Bool
}
