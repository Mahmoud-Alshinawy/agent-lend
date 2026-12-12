package gate

import (
	"path/filepath"
	"testing"
)

func TestAnalyzeUnixShellAllowlist_HardenedEdgeCases(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	mustWrite(t, filepath.Join(env.project, "a.go"), "package a\n")
	g := newTestGate(t, env.config(ModeAllowlist, &fakeApprover{}))
	validate := func(target, cwd string) error {
		_, err := g.ResolvePathFrom(target, cwd)
		return err
	}
	prefixes := [][]string{{"ls"}, {"cat"}, {"echo"}, {"tar"}, {"rsync"}, {"git", "status"}}

	blocked := []string{
		// Control-flow / expansion clauses must fail closed.
		`for HOME in .; do echo hi; done`,
		`[[ -f /etc/passwd ]] && echo hi`,
		`case x in *) echo hi;; esac`,
		`(( 1 + 1 ))`,
		`echo ${HOME}`,
		`echo $((1+1))`,
		// Bash [!...] vs Go filepath.Glob [^...] mismatch.
		`cat [!z]*`,
		// Attached short-flag paths must still be validated.
		`cat -f/etc/passwd`,
		`tar -cf/tmp/out.tar .`,
		// Redirects targeting protected build/git config files.
		`echo bad > .git/config`,
		`echo bad > Makefile`,
		// Exec-capable options including GNU long-option abbreviations.
		`tar --use-compress-prog=sh -cf a.tar .`,
		`tar --use-c=sh -cf a.tar .`,
		`tar --rsh-command=sh -cf a.tar .`,
		`rsync --rsh=sh a b`,
		`rsync -e sh a b`,
	}

	for _, cmd := range blocked {
		if res := analyzeUnixShell(cmd, env.project, prefixes, validate); res.AutoApprove {
			t.Errorf("analyzeUnixShell(%q) = allowed, want blocked", cmd)
		}
	}
}

func TestFSPolicy_DeniesClaudeJSON(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	cfg := env.config(ModeAuto, &fakeApprover{})
	cfg.AllowDirs = []string{env.home}
	g := newTestGate(t, cfg)
	secret := filepath.Join(env.home, ".claude.json")
	mustWrite(t, secret, `{"oauth":"secret"}`)
	if _, err := g.ResolvePath(secret); err == nil {
		t.Fatal("ResolvePath(~/.claude.json) succeeded, want deny")
	}
}
