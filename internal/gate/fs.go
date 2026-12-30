package gate

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/agent-lend/agent-lend/internal/config"
)

var (
	// ErrPathOutsideRoots is returned when a path is outside --project and all --allow dirs.
	ErrPathOutsideRoots = errors.New("path is outside allowed roots")
	// ErrSensitivePath is returned when a path hits the hard-blocked sensitive path deny list.
	ErrSensitivePath = errors.New("access to sensitive path is blocked")
	// ErrAmbiguousPath is returned for Windows paths using alternate data streams or
	// trailing dots/spaces, which name the same file as a different-looking path.
	ErrAmbiguousPath = errors.New("path uses Windows alternate data stream or trailing dot/space syntax")
)

type rootEntry struct {
	absPath string // canonicalized absolute path of the root
	normKey string // normalized path for prefix matching (case-folded on darwin/windows)
	root    *os.Root
}

// ResolvedPath represents a validated path bound to a specific os.Root.
type ResolvedPath struct {
	Root    *os.Root
	RootDir string // canonical absolute path of the matched root
	RelPath string // clean slash-separated path relative to Root ("." for the root itself)
	AbsPath string // canonical absolute path
}

type fsPolicy struct {
	mu         sync.RWMutex
	closed     bool
	projectDir string
	goos       string
	roots      []rootEntry
	denyPaths  []string // normalized canonical paths (case-folded on darwin/windows)
}

func newFSPolicy(projectDir string, allowDirs []string, homeDir string, appPaths config.Paths, goos string) (*fsPolicy, error) {
	p := &fsPolicy{
		goos:      goos,
		denyPaths: buildDenyList(homeDir, appPaths, goos),
	}

	allDirs := make([]string, 0, 1+len(allowDirs))
	allDirs = append(allDirs, projectDir)
	allDirs = append(allDirs, allowDirs...)

	seen := make(map[string]struct{}, len(allDirs))
	for i, dir := range allDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			_ = p.Close()
			return nil, fmt.Errorf("resolve root %q: %w", dir, err)
		}
		resolved, err := filepath.EvalSymlinks(abs)
		if err != nil {
			_ = p.Close()
			return nil, fmt.Errorf("eval symlinks for root %q: %w", dir, err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			_ = p.Close()
			return nil, fmt.Errorf("stat root %q: %w", dir, err)
		}
		if !info.IsDir() {
			_ = p.Close()
			return nil, fmt.Errorf("root %q is not a directory", dir)
		}

		norm := normalizeForCompare(resolved, goos)
		if i == 0 {
			p.projectDir = resolved
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}

		root, err := os.OpenRoot(resolved)
		if err != nil {
			_ = p.Close()
			return nil, fmt.Errorf("open os.Root for %q: %w", resolved, err)
		}
		p.roots = append(p.roots, rootEntry{
			absPath: resolved,
			normKey: norm,
			root:    root,
		})
	}

	if len(p.roots) == 0 {
		return nil, errors.New("at least one allowed root directory is required")
	}

	// Sort most-specific (longest path) first so nested roots match accurately.
	sort.Slice(p.roots, func(i, j int) bool {
		return len(p.roots[i].normKey) > len(p.roots[j].normKey)
	})

	return p, nil
}

func (p *fsPolicy) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	var errs []error
	for i := range p.roots {
		if p.roots[i].root != nil {
			if err := p.roots[i].root.Close(); err != nil {
				errs = append(errs, err)
			}
			p.roots[i].root = nil
		}
	}
	return errors.Join(errs...)
}

// ResolvePath validates target (relative to baseDir or projectDir if not absolute),
// checks lexical and symlink-resolved forms against the sensitive-path deny list,
// and binds it to the matching os.Root.
func (g *Gate) ResolvePath(target string) (ResolvedPath, error) {
	return g.fs.resolve(target, g.fs.projectDir)
}

// ResolvePathFrom resolves target relative to baseDir (falling back to ProjectDir if baseDir is empty).
func (g *Gate) ResolvePathFrom(target, baseDir string) (ResolvedPath, error) {
	if baseDir == "" {
		baseDir = g.fs.projectDir
	}
	return g.fs.resolve(target, baseDir)
}

// IsSensitivePath reports whether absPath (or its symlink target) matches the hard-blocked deny list.
func (g *Gate) IsSensitivePath(absPath string) bool {
	return g.fs.isSensitive(absPath)
}

// SensitivePaths returns a copy of the configured normalized sensitive deny-list paths.
func (g *Gate) SensitivePaths() []string {
	out := make([]string, len(g.fs.denyPaths))
	copy(out, g.fs.denyPaths)
	return out
}

func (p *fsPolicy) resolve(target, baseDir string) (ResolvedPath, error) {
	if strings.TrimSpace(target) == "" {
		target = "."
	}
	if strings.ContainsRune(target, '\x00') {
		return ResolvedPath{}, errors.New("path contains null byte")
	}

	var candidate string
	if filepath.IsAbs(target) {
		candidate = filepath.Clean(target)
	} else if isRootedWithoutVolume(target) {
		// Windows opens \path and /path from the root of the current drive.
		candidate = filepath.Clean(filepath.VolumeName(baseDir) + target)
	} else {
		candidate = filepath.Clean(filepath.Join(baseDir, target))
	}

	if p.goos == "windows" && isAmbiguousWindowsPath(candidate) {
		return ResolvedPath{}, fmt.Errorf("%w: %s", ErrAmbiguousPath, candidate)
	}

	// 1. Check lexical path against deny list BEFORE any filesystem traversal.
	if p.matchesDenyList(candidate) {
		return ResolvedPath{}, fmt.Errorf("%w: %s", ErrSensitivePath, candidate)
	}

	// 2. Resolve symlinks on the longest existing prefix + lexical leaf, then check deny list AGAIN.
	// This blocks symlinks inside `--allow ~` pointing to `~/.ssh`, `~/.claude`, etc.
	resolved, err := resolveSymlinksPartial(candidate)
	if err != nil {
		return ResolvedPath{}, fmt.Errorf("resolve path %q: %w", target, err)
	}
	if p.matchesDenyList(resolved) {
		return ResolvedPath{}, fmt.Errorf("%w: %s", ErrSensitivePath, candidate)
	}

	// 3. Match the resolved path to an allowed os.Root.
	entry, rel, ok := p.matchRoot(resolved)
	if !ok {
		return ResolvedPath{}, fmt.Errorf("%w: %s", ErrPathOutsideRoots, candidate)
	}

	// 4. The lexical path must also sit inside an allowed root, so a symlink placed
	// outside every root cannot be used as a doorway into one.
	if _, _, lexOK := p.matchRoot(candidate); !lexOK {
		return ResolvedPath{}, fmt.Errorf("%w: %s", ErrPathOutsideRoots, candidate)
	}

	return ResolvedPath{
		Root:    entry.root,
		RootDir: entry.absPath,
		RelPath: rel,
		AbsPath: resolved,
	}, nil
}

func (p *fsPolicy) isSensitive(absPath string) bool {
	if absPath == "" {
		return false
	}
	clean := filepath.Clean(absPath)
	if p.matchesDenyList(clean) {
		return true
	}
	if resolved, err := resolveSymlinksPartial(clean); err == nil {
		if p.matchesDenyList(resolved) {
			return true
		}
	}
	return false
}

func (p *fsPolicy) matchesDenyList(absPath string) bool {
	norm := normalizeForCompare(absPath, p.goos)
	for _, denied := range p.denyPaths {
		if norm == denied || strings.HasPrefix(norm, denied+"/") {
			return true
		}
	}
	return false
}

func (p *fsPolicy) matchRoot(absPath string) (rootEntry, string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.closed {
		return rootEntry{}, "", false
	}
	norm := normalizeForCompare(absPath, p.goos)
	slashed := filepath.ToSlash(filepath.Clean(absPath))
	for _, entry := range p.roots {
		if entry.root == nil {
			continue
		}
		if norm == entry.normKey {
			return entry, ".", true
		}
		prefix := entry.normKey
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if strings.HasPrefix(norm, prefix) {
			rel, err := filepath.Rel(entry.absPath, absPath)
			if err == nil {
				rel = filepath.ToSlash(filepath.Clean(rel))
			}
			if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
				if len(slashed) > len(prefix) && normalizeForCompare(slashed[:len(prefix)], p.goos) == prefix {
					rel = filepath.ToSlash(filepath.Clean(slashed[len(prefix):]))
				} else {
					continue
				}
			}
			if rel == ".." || strings.HasPrefix(rel, "../") {
				continue
			}
			return entry, rel, true
		}
	}
	return rootEntry{}, "", false
}

// resolveSymlinksPartial resolves symlinks on the longest existing prefix of path and
// re-attaches any non-existent trailing components. Dangling symlinks are followed to
// their (missing) target so a write through them cannot land outside the checked path.
func resolveSymlinksPartial(path string) (string, error) {
	const maxHops = 40
	clean := filepath.Clean(path)
	for hops := 0; ; hops++ {
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			return filepath.Clean(resolved), nil
		}
		if hops > maxHops {
			return "", errors.New("too many levels of symbolic links")
		}

		// Find the longest prefix that exists.
		var tail []string
		cur := clean
		var resolvedPrefix string
		for {
			parent := filepath.Dir(cur)
			if parent == cur {
				return clean, nil
			}
			tail = append([]string{filepath.Base(cur)}, tail...)
			cur = parent
			if r, err := filepath.EvalSymlinks(cur); err == nil {
				resolvedPrefix = r
				break
			}
		}

		// If the first missing component is a dangling symlink, follow it and retry.
		first := filepath.Join(resolvedPrefix, tail[0])
		info, err := os.Lstat(first)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			return filepath.Clean(filepath.Join(append([]string{resolvedPrefix}, tail...)...)), nil
		}
		target, err := os.Readlink(first)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(resolvedPrefix, target)
		}
		clean = filepath.Clean(filepath.Join(append([]string{target}, tail[1:]...)...))
	}
}

// isRootedWithoutVolume reports a path that Windows opens from the root of a
// drive even though filepath.IsAbs calls it relative.
func isRootedWithoutVolume(path string) bool {
	return runtime.GOOS == "windows" && path != "" && os.IsPathSeparator(path[0]) && !filepath.IsAbs(path)
}

// isAmbiguousWindowsPath reports paths that Windows would map onto a different name:
// a ':' after the volume (alternate data streams such as file::$DATA) or a component
// ending in '.' or ' ' (which Win32 silently strips).
func isAmbiguousWindowsPath(path string) bool {
	rest := path
	if len(rest) >= 2 && rest[1] == ':' && isASCIILetter(rest[0]) {
		rest = rest[2:]
	}
	if strings.Contains(rest, ":") {
		return true
	}
	for _, comp := range strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' }) {
		if comp == "." || comp == ".." {
			continue
		}
		if strings.HasSuffix(comp, ".") || strings.HasSuffix(comp, " ") {
			return true
		}
	}
	return false
}

func normalizeForCompare(path, goos string) string {
	cleaned := filepath.ToSlash(filepath.Clean(path))
	cleaned = strings.TrimRight(cleaned, "/")
	if cleaned == "" {
		cleaned = "/"
	}
	if goos == "windows" || goos == "darwin" {
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

func buildDenyList(homeDir string, appPaths config.Paths, goos string) []string {
	var raw []string

	if homeDir != "" {
		home := filepath.Clean(homeDir)
		// Cross-platform secrets, shell rc files, cloud/package credentials, and Claude state.
		homeRel := []string{
			".ssh",
			".gnupg",
			".bashrc",
			".zshrc",
			".profile",
			".bash_profile",
			".zprofile",
			".claude",
			".claude.json",
			".aws",
			".kube",
			filepath.Join(".docker", "config.json"),
			".npmrc",
			".netrc",
			".pypirc",
			".git-credentials",
			// Shell, session and tool startup files that run code at login or on use.
			".zshenv",
			".zlogin",
			".bash_login",
			".bash_logout",
			".xprofile",
			".xinitrc",
			".pam_environment",
			".gitconfig",
			filepath.Join(".config", "git"),
			filepath.Join(".config", "fish"),
			filepath.Join(".config", "systemd", "user"),
			filepath.Join(".config", "environment.d"),
			filepath.Join(".local", "bin"),
			filepath.Join("Documents", "PowerShell"),
			filepath.Join("Documents", "WindowsPowerShell"),
			// Token and credential stores.
			filepath.Join(".config", "gh"),
			filepath.Join(".config", "gcloud"),
			".azure",
			".terraform.d",
			filepath.Join(".cargo", "credentials.toml"),
			filepath.Join(".cargo", "credentials"),
			".password-store",
			filepath.Join(".local", "share", "keyrings"),
			filepath.Join(".config", "autostart"),
			// Linux browser profiles
			filepath.Join(".config", "google-chrome"),
			filepath.Join(".config", "chromium"),
			filepath.Join(".config", "BraveSoftware"),
			filepath.Join(".config", "microsoft-edge"),
			filepath.Join(".config", "vivaldi"),
			filepath.Join(".config", "opera"),
			filepath.Join(".mozilla", "firefox"),
			// macOS keychains, launch agents, and browser profiles
			filepath.Join("Library", "Keychains"),
			filepath.Join("Library", "LaunchAgents"),
			filepath.Join("Library", "Application Support", "Google", "Chrome"),
			filepath.Join("Library", "Application Support", "Chromium"),
			filepath.Join("Library", "Application Support", "BraveSoftware"),
			filepath.Join("Library", "Application Support", "Microsoft Edge"),
			filepath.Join("Library", "Application Support", "Firefox"),
			filepath.Join("Library", "Safari"),
			// Windows startup & browser profiles (home-relative fallback)
			filepath.Join("AppData", "Roaming", "Microsoft", "Windows", "Start Menu", "Programs", "Startup"),
			filepath.Join("AppData", "Roaming", "Mozilla", "Firefox"),
			filepath.Join("AppData", "Local", "Google", "Chrome", "User Data"),
			filepath.Join("AppData", "Local", "Chromium", "User Data"),
			filepath.Join("AppData", "Local", "BraveSoftware"),
			filepath.Join("AppData", "Local", "Microsoft", "Edge", "User Data"),
		}
		for _, rel := range homeRel {
			raw = append(raw, filepath.Join(home, rel))
		}
	}

	// Windows environment-driven AppData paths (when set).
	if appData := os.Getenv("APPDATA"); appData != "" {
		raw = append(raw,
			filepath.Join(appData, "Microsoft", "Windows", "Start Menu", "Programs", "Startup"),
			filepath.Join(appData, "Mozilla", "Firefox"),
		)
	}
	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		raw = append(raw,
			filepath.Join(localAppData, "Google", "Chrome", "User Data"),
			filepath.Join(localAppData, "Chromium", "User Data"),
			filepath.Join(localAppData, "BraveSoftware"),
			filepath.Join(localAppData, "Microsoft", "Edge", "User Data"),
		)
	}

	// agent-lend's own config and data directories (certs, keys, peers, leases, audit log).
	if appPaths.ConfigDir != "" {
		raw = append(raw, appPaths.ConfigDir)
	}
	if appPaths.DataDir != "" {
		raw = append(raw, appPaths.DataDir)
	}

	seen := make(map[string]struct{}, len(raw)*2)
	out := make([]string, 0, len(raw))
	add := func(p string) {
		norm := normalizeForCompare(p, goos)
		if norm == "" || norm == "/" {
			return
		}
		if _, exists := seen[norm]; !exists {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}

	for _, p := range raw {
		add(p)
		if resolved, err := resolveSymlinksPartial(p); err == nil {
			add(resolved)
		}
	}
	sort.Strings(out)
	return out
}

// Open opens an existing file for reading through the validated os.Root.
func (g *Gate) Open(target string) (*os.File, ResolvedPath, error) {
	rp, err := g.ResolvePath(target)
	if err != nil {
		return nil, ResolvedPath{}, err
	}
	f, err := rp.Root.Open(rp.RelPath)
	if err != nil {
		return nil, rp, err
	}
	return f, rp, nil
}

// ReadFile reads a file's contents through the validated os.Root.
func (g *Gate) ReadFile(target string) ([]byte, ResolvedPath, error) {
	rp, err := g.ResolvePath(target)
	if err != nil {
		return nil, ResolvedPath{}, err
	}
	data, err := rp.Root.ReadFile(rp.RelPath)
	if err != nil {
		return nil, rp, err
	}
	return data, rp, nil
}

// Stat stats a path through the validated os.Root.
func (g *Gate) Stat(target string) (fs.FileInfo, ResolvedPath, error) {
	rp, err := g.ResolvePath(target)
	if err != nil {
		return nil, ResolvedPath{}, err
	}
	info, err := rp.Root.Stat(rp.RelPath)
	if err != nil {
		return nil, rp, err
	}
	return info, rp, nil
}

// ReadDir lists directory entries through the validated os.Root.
func (g *Gate) ReadDir(target string) ([]fs.DirEntry, ResolvedPath, error) {
	rp, err := g.ResolvePath(target)
	if err != nil {
		return nil, ResolvedPath{}, err
	}
	f, err := rp.Root.Open(rp.RelPath)
	if err != nil {
		return nil, rp, err
	}
	defer f.Close()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return nil, rp, err
	}
	// Filter out any child that lands on the sensitive deny list.
	filtered := make([]fs.DirEntry, 0, len(entries))
	for _, entry := range entries {
		childAbs := filepath.Join(rp.AbsPath, entry.Name())
		if g.IsSensitivePath(childAbs) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered, rp, nil
}

// WriteFileAtomic atomically writes data to target inside its validated os.Root
// using a temp file in the same directory followed by root.Rename.
func (g *Gate) WriteFileAtomic(rp ResolvedPath, data []byte, perm fs.FileMode) error {
	if rp.Root == nil {
		return errors.New("resolved path has nil os.Root")
	}
	if perm == 0 {
		perm = 0o644
	}

	// Ensure parent directories exist inside the os.Root.
	parentRel := filepath.ToSlash(filepath.Dir(filepath.FromSlash(rp.RelPath)))
	if parentRel != "." && parentRel != "" {
		if err := rp.Root.MkdirAll(parentRel, 0o755); err != nil {
			return fmt.Errorf("create parent directories: %w", err)
		}
	}

	// Preserve existing file mode if the file already exists.
	if info, err := rp.Root.Lstat(rp.RelPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing to overwrite symlink %s directly", rp.RelPath)
		}
		if info.Mode().Perm() != 0 {
			perm = info.Mode().Perm()
		}
	}

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("generate temp suffix: %w", err)
	}
	tmpName := fmt.Sprintf(".%s.tmp-%s", filepath.Base(filepath.FromSlash(rp.RelPath)), hex.EncodeToString(suffix[:]))
	tmpRel := tmpName
	if parentRel != "." && parentRel != "" {
		tmpRel = parentRel + "/" + tmpName
	}

	f, err := rp.Root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = rp.Root.Remove(tmpRel)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := rp.Root.Rename(tmpRel, rp.RelPath); err != nil {
		return fmt.Errorf("atomic rename: %w", err)
	}
	cleanup = false
	return nil
}

// MatchesDenyList reports whether absPath lexically falls on the sensitive deny list,
// without touching the filesystem. Use it for cheap filtering during directory walks;
// IsSensitivePath additionally resolves symlinks.
func (g *Gate) MatchesDenyList(absPath string) bool {
	return g.fs.matchesDenyList(filepath.Clean(absPath))
}

func isASCIILetter(c byte) bool {
	c |= 0x20
	return c >= 'a' && c <= 'z'
}
