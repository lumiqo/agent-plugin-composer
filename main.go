package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"go.yaml.in/yaml/v3"
)

const usage = `usage:
  apc install [flags] domain/owner/repo   build an image from a remote repository
  apc build [flags] [directory]           build an image from a local repository
  apc setup [flags] [directory]           run setup in place for development
  apc link [directory]                    use a local directory for its identity in later builds and installs
  apc unlink [domain/owner/repo]          remove a link (default: the identity of the current directory)
  apc list [--json] [--host [--dest directory]]  list plugin images and optional host installations
  apc list --links                        show links
  apc remove [--dry-run] [--json] [--keep-latest] target
                                          remove an image (tag or ID) or every image of an identity
  apc remove [--dry-run] [--json] [--keep-latest] --host [--build] [--dest directory] identity[@hash]
                                          remove host installations
  apc path [--dest directory] [--build] domain/owner/repo
  apc inspect [--version ref] [--no-links] domain/owner/repo
                                          print identity, commit and image use without running setup`

func main() {
	if e := run(os.Args[1:]); e != nil && !errors.Is(e, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "apc:", e)
		os.Exit(1)
	}
}

func writeJSON(path string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	return writeAtomic(path, append(b, '\n'))
}

func writeAtomic(path string, b []byte) error {
	if e := os.MkdirAll(filepath.Dir(path), 0755); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".apc-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(b)
	ce := f.Close()
	if e != nil {
		return e
	}
	if ce != nil {
		return ce
	}
	if e = os.Chmod(f.Name(), 0644); e != nil {
		return e
	}
	return os.Rename(f.Name(), path)
}

func inside(root, path string) bool {
	rel, e := filepath.Rel(root, path)
	return e == nil && filepath.IsLocal(rel)
}

// checkLinks requires relative links that stay inside dir. Entries listed in
// live are links to linked repositories; links into them are not resolved.
func checkLinks(dir string, live ...string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		if slices.Contains(live, path) {
			return nil
		}
		target, e := os.Readlink(path)
		if e != nil {
			return e
		}
		lexical := filepath.Join(filepath.Dir(path), target)
		if filepath.IsAbs(target) || !inside(dir, lexical) {
			return fmt.Errorf("invalid or external link %s", path)
		}
		for _, l := range live {
			if inside(l, lexical) {
				return nil
			}
		}
		resolved, e := filepath.EvalSymlinks(path)
		if e != nil || !inside(dir, resolved) {
			return fmt.Errorf("invalid or external link %s", path)
		}
		return nil
	})
}

func digest(dir string) (string, error) {
	h := sha256.New()
	h.Write([]byte("apc-setup-bin-v1\x00"))
	e := filepath.WalkDir(dir, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return nil
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		var b []byte
		if d.Type()&fs.ModeSymlink != 0 {
			var s string
			s, e = os.Readlink(path)
			b = []byte(s)
		} else {
			b, e = os.ReadFile(path)
		}
		if e != nil {
			return e
		}
		fmt.Fprintf(h, "%q %d %x\n", strings.TrimPrefix(path, dir), info.Mode(), sha256.Sum256(b))
		return nil
	})
	return fmt.Sprintf("%x", h.Sum(nil)), e
}

func environment(name string) bool {
	return name == ".venv" || name == "node_modules" || name == "__pycache__"
}

func stripEnvironments(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if environment(d.Name()) {
			if e = os.RemoveAll(path); e != nil {
				return e
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
}

// sourceFiles lists the files of a local source. Inside a Git work tree it
// honours ignore rules; elsewhere it takes every file except .git.
func sourceFiles(src string) ([]string, error) {
	if out, e := git(src, "rev-parse", "--is-inside-work-tree"); e == nil && out == "true" {
		files, e := git(src, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
		if e != nil {
			return nil, e
		}
		return strings.Split(files, "\x00"), nil
	}
	var names []string
	e := filepath.WalkDir(src, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if path == src {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || environment(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, e := filepath.Rel(src, path)
		if e != nil {
			return e
		}
		names = append(names, filepath.ToSlash(rel))
		return nil
	})
	return names, e
}

func snapshot(src, dst string) error {
	files, e := sourceFiles(src)
	if e != nil {
		return e
	}
	if e = os.MkdirAll(dst, 0755); e != nil {
		return e
	}
	for _, name := range files {
		if name == "" || name == ".lumiqo/apc.lock" {
			continue
		}
		skip := false
		for _, s := range strings.Split(name, "/") {
			if environment(s) || s == ".git" {
				skip = true
			}
		}
		if skip {
			continue
		}
		from, to := filepath.Join(src, name), filepath.Join(dst, name)
		info, e := os.Lstat(from)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(from))
		if err != nil {
			return err
		}
		if parent != filepath.Dir(from) {
			return fmt.Errorf("source traverses symlink: %s", name)
		}
		if e = os.MkdirAll(filepath.Dir(to), 0755); e != nil {
			return e
		}
		switch {
		case info.Mode().IsRegular():
			b, e := os.ReadFile(from)
			if e != nil {
				return e
			}
			if e = os.WriteFile(to, b, info.Mode().Perm()); e != nil {
				return e
			}
		case info.Mode()&fs.ModeSymlink != 0:
			link, e := os.Readlink(from)
			if e != nil {
				return e
			}
			if e = os.Symlink(link, to); e != nil {
				return e
			}
		default:
			return fmt.Errorf("unsupported source %s", name)
		}
	}
	return checkLinks(dst)
}

func dataHome() (string, error) {
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		home, e := os.UserHomeDir()
		if e != nil {
			return "", e
		}
		data = filepath.Join(home, ".local/share")
	}
	return filepath.Join(data, "apc"), nil
}

func cacheHome() (string, error) {
	cache, e := os.UserCacheDir()
	if e != nil {
		return "", e
	}
	cache = filepath.Join(cache, "apc")
	return cache, os.MkdirAll(cache, 0755)
}

// installLockPath runs under lockCache. Cache and state may be on different
// filesystems, so publish the complete lock before removing the old copy.
func installLockPath(cache, id string) (string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if state == "" {
		home, e := os.UserHomeDir()
		if e != nil {
			return "", e
		}
		state = filepath.Join(home, ".local/state")
	}
	path := filepath.Join(state, "apc", "locks", id, "apc.lock")
	if _, e := os.Stat(path); !os.IsNotExist(e) {
		return path, e
	}
	legacy := filepath.Join(cache, "locks", id, "apc.lock")
	b, e := os.ReadFile(legacy)
	if os.IsNotExist(e) {
		return path, nil
	}
	if e != nil {
		return "", e
	}
	if e = writeAtomic(path, b); e != nil {
		return "", e
	}
	return path, os.Remove(legacy)
}

// lockCache serializes every command that touches the cache, installations or links.
func lockCache(cache string) (*os.File, error) {
	guard, e := os.Open(cache)
	if e != nil {
		return nil, e
	}
	if e = syscall.Flock(int(guard.Fd()), syscall.LOCK_EX); e != nil {
		guard.Close()
		return nil, e
	}
	return guard, nil
}

// localRoot reads a local directory. Its identity comes from the repo field of
// .lumiqo/apc.yaml, never from Git remotes.
func localRoot(arg string) (string, *node, error) {
	if arg == "" {
		arg = "."
	}
	src, e := filepath.Abs(arg)
	if e != nil {
		return "", nil, e
	}
	if src, e = filepath.EvalSymlinks(src); e != nil {
		return "", nil, e
	}
	if info, e := os.Stat(src); e != nil || !info.IsDir() {
		return "", nil, fmt.Errorf("expected a directory: %s", arg)
	}
	if meta, e := os.Lstat(filepath.Join(src, ".lumiqo")); e == nil && !meta.IsDir() {
		return "", nil, fmt.Errorf(".lumiqo must be a directory")
	}
	n := &node{dir: src}
	n.Repo = src
	if e = n.read(); e != nil {
		return "", nil, e
	}
	n.Repo = n.Identity
	if n.Repo == "" {
		if n.Repo, e = canonical("local/workspace/" + filepath.Base(src)); e != nil {
			return "", nil, e
		}
	}
	return src, n, nil
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "install", "build", "setup":
		return assemble(args[0], args[1:])
	case "link":
		return link(args[1:])
	case "unlink":
		return unlink(args[1:])
	case "list":
		return list(args[1:])
	case "remove":
		return remove(args[1:])
	case "path":
		return path(args[1:])
	case "inspect":
		return inspect(args[1:])
	}
	return errors.New(usage)
}

func defaultDest(cmd string) (string, error) {
	data, e := dataHome()
	return filepath.Join(data, map[string]string{"install": "plugins", "build": "builds", "setup": "dev"}[cmd]), e
}

func path(args []string) error {
	flags := flag.NewFlagSet("path", flag.ContinueOnError)
	var dest string
	var build bool
	flags.StringVar(&dest, "dest", "", "plugins directory (default $XDG_DATA_HOME/apc/plugins, or apc/builds with --build)")
	flags.BoolVar(&build, "build", false, "look up a local build instead of an installation")
	if e := flags.Parse(args); e != nil {
		return e
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("expected one identity")
	}
	if dest == "" {
		cmd := "install"
		if build {
			cmd = "build"
		}
		var e error
		if dest, e = defaultDest(cmd); e != nil {
			return e
		}
	}
	id, e := canonical(flags.Arg(0))
	if e != nil {
		return e
	}
	target, e := filepath.Abs(filepath.Join(dest, id))
	if e != nil {
		return e
	}
	info, e := os.Stat(filepath.Join(target, installMarker))
	if e != nil {
		return e
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("invalid installation marker for %s", id)
	}
	_, e = fmt.Println(target)
	return e
}

// inspect resolves a remote root without composing it, so a client can decide
// how to install a plugin before any of its commands run.
func inspect(args []string) error {
	flags := flag.NewFlagSet("inspect", flag.ContinueOnError)
	var version string
	var noLinks bool
	flags.StringVar(&version, "version", "HEAD", "remote root ref")
	flags.BoolVar(&noLinks, "no-links", false, "ignore links")
	if e := flags.Parse(args); e != nil {
		return e
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("expected domain/owner/repo")
	}
	id, e := canonical(flags.Arg(0))
	if e != nil {
		return e
	}
	if !refName.MatchString(version) || strings.Contains(version, "..") {
		return fmt.Errorf("invalid root version")
	}
	links := map[string]string{}
	if !noLinks {
		data, e := dataHome()
		if e != nil {
			return e
		}
		if links, e = readLinks(filepath.Join(data, "links")); e != nil {
			return e
		}
	}
	cache, e := cacheHome()
	if e != nil {
		return e
	}
	guard, e := lockCache(cache)
	if e != nil {
		return e
	}
	defer guard.Close()
	tmp, e := os.MkdirTemp("", "apc-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(tmp)
	r := resolver{cache: filepath.Join(cache, "git"), tmp: tmp, locked: map[string]pin{}, loaded: map[requirement]*node{}, links: links, linked: map[string]*node{}}
	n, e := r.load(requirement{id, version})
	if e != nil {
		return e
	}
	docker, e := n.ownsImage(n.dir)
	if e != nil {
		return e
	}
	out := map[string]any{"identity": id, "docker": docker}
	if n.Commit != "" {
		out["commit"] = n.Commit
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}

func assemble(cmd string, args []string) error {
	flags := flag.NewFlagSet(cmd, flag.ContinueOnError)
	var dest, version string
	var opt imageOptions
	var machine, update, noImage, host, noHost, noLinks, versioned bool
	flags.StringVar(&dest, "dest", "", map[string]string{
		"install": "plugins directory (default $XDG_DATA_HOME/apc/plugins)",
		"build":   "builds directory (default $XDG_DATA_HOME/apc/builds)",
		"setup":   "development environments directory (default $XDG_DATA_HOME/apc/dev)",
	}[cmd])
	flags.BoolVar(&machine, "json", false, "print the result as JSON")
	flags.BoolVar(&update, "update", false, "refresh Git refs")
	flags.BoolVar(&noLinks, "no-links", false, "ignore links")
	if cmd == "install" {
		flags.StringVar(&version, "version", "HEAD", "remote root ref")
	}
	if cmd != "setup" {
		flags.StringVar(&opt.tag, "tag", "", "image tag")
		flags.StringVar(&opt.base, "base", "", "base image for a plugin that declares none")
		flags.StringVar(&opt.user, "user", "", "numeric UID:GID that owns the plugin and runs setup in the image")
		flags.BoolVar(&versioned, "versioned", false, "install with --host under <identity>@<hash>, never replacing another version")
		flags.BoolVar(&noImage, "no-image", false, "skip the Docker image (requires --host)")
		flags.BoolVar(&host, "host", false, "also install on the host")
		flags.BoolVar(&noHost, "no-host", false, "skip host installation (default, accepted for compatibility)")
	}
	if e := flags.Parse(args); e != nil {
		return e
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("expected one root")
	}
	if cmd == "setup" {
		host, noImage = true, true
	}
	if host && noHost {
		return fmt.Errorf("--host and --no-host cannot be combined")
	}
	if noImage && !host {
		return fmt.Errorf("--no-image requires --host (otherwise there is nothing to do)")
	}
	if noImage && (opt.base != "" || opt.user != "" || opt.tag != "") {
		return fmt.Errorf("--base, --user and --tag require an image")
	}
	if !host && versioned {
		return fmt.Errorf("--versioned requires --host")
	}
	if e := opt.validate(); e != nil {
		return e
	}
	var e error
	if host && dest == "" {
		if dest, e = defaultDest(cmd); e != nil {
			return e
		}
	}
	data, e := dataHome()
	if e != nil {
		return e
	}
	links := map[string]string{}
	if !noLinks {
		if links, e = readLinks(filepath.Join(data, "links")); e != nil {
			return e
		}
	}
	cache, e := cacheHome()
	if e != nil {
		return e
	}
	guard, e := lockCache(cache)
	if e != nil {
		return e
	}
	defer guard.Close()
	tmp, e := os.MkdirTemp("", "apc-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(tmp)
	r := resolver{cache: filepath.Join(cache, "git"), tmp: tmp, locked: map[string]pin{}, loaded: map[requirement]*node{}, links: links, linked: map[string]*node{}}

	// Determine the root identity and the lock location. install never reads
	// the working directory; build and setup take it as the root.
	var id, src, lockPath string
	var local *node
	if cmd == "install" {
		if flags.NArg() != 1 {
			return fmt.Errorf("expected domain/owner/repo")
		}
		if id, e = canonical(flags.Arg(0)); e != nil {
			return e
		}
		if !refName.MatchString(version) || strings.Contains(version, "..") {
			return fmt.Errorf("invalid root version")
		}
		if lockPath, e = installLockPath(cache, id); e != nil {
			return e
		}
	} else {
		if src, local, e = localRoot(flags.Arg(0)); e != nil {
			return e
		}
		id = local.Repo
		if cmd == "build" {
			lockPath = filepath.Join(src, ".lumiqo/apc.lock")
		}
	}
	var target string
	if host {
		target, e = filepath.Abs(filepath.Join(dest, id))
		if e != nil {
			return e
		}
		if src != "" && (inside(src, target) || inside(target, src)) {
			return fmt.Errorf("installation overlaps source")
		}
	}
	var old lock
	if lockPath != "" {
		if b, err := os.ReadFile(lockPath); err == nil && !update {
			if e = json.Unmarshal(b, &old); e != nil {
				return fmt.Errorf("invalid lock (use --update): %w", e)
			}
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	var root *node
	switch cmd {
	case "build":
		root = &node{pin: pin{Repo: id, Ref: "WORKTREE"}, dir: filepath.Join(tmp, "root")}
		if e = snapshot(src, root.dir); e != nil {
			return e
		}
		// A local root is mutable. Recording HEAD here would dirty the lock
		// every time the lock itself is committed.
		if e = root.read(); e != nil {
			return e
		}
	case "setup":
		root = local
		root.Ref, root.live, root.real = "WORKTREE", src, src
	default:
		if len(old.Order) > 0 && old.Order[0].Repo == id && old.Order[0].Ref == version {
			r.locked[id] = old.Order[0]
		}
		if root, e = r.load(requirement{id, version}); e != nil {
			return e
		}
		if root.live == "" && !update && r.locked[id].Commit != root.Commit {
			old = lock{}
			if b, err := os.ReadFile(filepath.Join(root.dir, ".lumiqo/apc.lock")); err == nil {
				if e = json.Unmarshal(b, &old); e != nil {
					return fmt.Errorf("invalid source lock: %w", e)
				}
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	input, _ := json.Marshal(root.manifest)
	l := lock{Version: 1, Input: fmt.Sprintf("%x", sha256.Sum256(input))}
	if old.Input == l.Input && old.Version == 1 {
		for _, p := range old.Order {
			r.locked[p.Repo] = p
		}
	}
	order, e := r.resolve(root)
	if e != nil {
		return e
	}
	payload := filepath.Join(tmp, "plugin")
	for _, n := range order {
		l.Order = append(l.Order, n.pin)
		dst := filepath.Join(payload, "repos", n.Repo)
		if e = os.MkdirAll(filepath.Dir(dst), 0755); e != nil {
			return e
		}
		source := n.Commit
		if n.live != "" {
			e = os.Symlink(n.live, dst)
			source = "LINK " + n.real
		} else {
			e = os.Rename(n.dir, dst)
		}
		if e != nil {
			return e
		}
		n.dir = dst
		fmt.Fprintf(os.Stderr, "%s %s %s\n", n.Repo, n.Ref, source)
	}
	switch {
	case root.live != "":
		src = root.real
	case cmd == "install":
		src = root.dir
	}
	if opt.base != "" {
		// Reject before any setup runs on the host.
		own, e := root.ownsImage(src)
		if e != nil {
			return e
		}
		if own {
			return fmt.Errorf("--base: %s declares its own image", id)
		}
	}
	if e = compose(payload, order, l); e != nil {
		return e
	}
	if host {
		sum, e := digest(payload)
		if e != nil {
			return e
		}
		if versioned {
			target += "@" + sum[:16]
		}
		if e = install(payload, target, order, sum, machine, cmd == "setup"); e != nil {
			return e
		}
	}
	image := ""
	if !noImage {
		img := filepath.Join(tmp, "image")
		if e = materialize(payload, img, order); e != nil {
			return e
		}
		isum, e := digest(img)
		if e != nil {
			return e
		}
		prefix := "apc/"
		if cmd == "build" {
			prefix = "apc-local/"
		}
		meta, e := metadata(payload, order, id, root.Commit, requestedRef(cmd, root))
		if e != nil {
			return e
		}
		if image, e = dockerBuild(tmp, src, img, order, opt, prefix, isum, meta, machine); e != nil {
			return e
		}
		if !machine {
			fmt.Println(image)
		}
	}
	if lockPath != "" && (update || old.Version != l.Version || old.Input != l.Input || !slices.Equal(old.Order, l.Order)) {
		if e = writeJSON(lockPath, l); e != nil {
			return e
		}
	}
	if machine {
		out, e := describe(payload, order, requestedRef(cmd, root))
		if e != nil {
			return e
		}
		out["identity"] = id
		if root.Commit != "" {
			out["commit"] = root.Commit
		}
		if host {
			out["root"] = target
		}
		if image != "" {
			out["image"] = image
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	return nil
}

// describe lists what the plugin exposes, for clients that cannot read an
// installation inside an image.
func describe(payload string, order []*node, ref string) (map[string]any, error) {
	mcp, e := document(filepath.Join(payload, "mcp.json"))
	if e != nil {
		return nil, e
	}
	skills := []string{}
	entries, e := os.ReadDir(filepath.Join(payload, "skills"))
	if e != nil && !os.IsNotExist(e) {
		return nil, e
	}
	for _, entry := range entries {
		skills = append(skills, entry.Name())
	}
	out := map[string]any{"skills": skills, "mcpServers": mcp["mcpServers"], "mounts": mounts(order)}
	for k, v := range rootInfo(payload) {
		out[k] = v
	}
	if ref != "" {
		out["ref"] = ref
	}
	return out, nil
}

// rootInfo reads name, description, version and harnesses of the composed root
// from payload (an installation or the composed tree). Absent values are omitted.
func rootInfo(payload string) map[string]any {
	out := map[string]any{}
	if plugin, e := document(filepath.Join(payload, "plugin.json")); e == nil {
		for _, k := range []string{"name", "description", "version"} {
			if s, ok := plugin[k].(string); ok && s != "" {
				out[k] = s
			}
		}
	}
	if b, e := os.ReadFile(filepath.Join(payload, ".lumiqo/apc.yaml")); e == nil {
		var m struct{ Harnesses []string }
		if yaml.Unmarshal(b, &m) == nil && len(m.Harnesses) > 0 {
			out["harnesses"] = m.Harnesses
		}
	}
	return out
}

// requestedRef is the ref recorded for a remote root; local and linked roots have none.
func requestedRef(cmd string, root *node) string {
	if cmd != "install" || root.live != "" {
		return ""
	}
	return root.Ref
}

// metadataLabel holds the description of an image, so that clients can use
// the image without Composer.
const metadataLabel = "org.lumiqot.agent-plugin.metadata"

func metadata(payload string, order []*node, id, commit, ref string) (string, error) {
	out, e := describe(payload, order, ref)
	if e != nil {
		return "", e
	}
	out["identity"] = id
	if commit != "" {
		out["commit"] = commit
	}
	b, e := json.Marshal(out)
	return string(b), e
}

// materialize copies the payload for an image. Images cannot follow links to
// the host, so linked repositories become snapshots of their current files.
func materialize(payload, img string, order []*node) error {
	if e := os.Mkdir(img, 0755); e != nil {
		return e
	}
	if e := exec.Command("cp", "-a", payload+"/.", img).Run(); e != nil {
		return e
	}
	for _, n := range order {
		if n.live == "" {
			continue
		}
		dst := filepath.Join(img, "repos", n.Repo)
		if e := os.Remove(dst); e != nil {
			return e
		}
		if e := snapshot(n.real, dst); e != nil {
			return fmt.Errorf("%s: %w", n.Repo, e)
		}
	}
	return checkLinks(img)
}

const installMarker = ".lumiqo/installed"

// install copies the payload to target and runs setup. Linked repositories
// keep their own setup (apc link or apc setup); in setup mode the root's setup
// runs in its directory.
func install(payload, target string, order []*node, sum string, machine, force bool) (err error) {
	marker := filepath.Join(target, installMarker)
	if b, e := os.ReadFile(marker); e == nil && bytes.Equal(b, []byte(sum)) && !force {
		if !machine {
			fmt.Println("unchanged", target)
		}
		return nil
	}
	parent := filepath.Dir(target)
	if e := os.MkdirAll(parent, 0755); e != nil {
		return e
	}
	if _, e := os.Lstat(target); e == nil {
		if _, e = os.Stat(marker); e != nil {
			return fmt.Errorf("refusing to replace unmanaged %s", target)
		}
		backup, e := os.MkdirTemp(parent, ".previous-")
		if e != nil {
			return e
		}
		prev := filepath.Join(backup, "plugin")
		if e = os.Rename(target, prev); e != nil {
			os.Remove(backup)
			return e
		}
		defer func() {
			if err != nil {
				if e := os.Rename(prev, target); e != nil {
					err = errors.Join(err, e)
					return
				}
			}
			os.RemoveAll(backup)
		}()
	}
	if e := os.Mkdir(target, 0755); e != nil {
		return e
	}
	defer func() {
		if err != nil {
			os.RemoveAll(target)
		}
	}()
	if e := exec.Command("cp", "-a", payload+"/.", target).Run(); e != nil {
		return e
	}
	if e := setupSteps(order, func(n *node, line string) error {
		cmd := exec.Command("/bin/sh", "-ec", line)
		cmd.Dir = target
		cmd.Env = append(os.Environ(), "APC_PLUGIN_ROOT="+target)
		if n != nil {
			if n.live != "" && !(force && n == order[0]) {
				return nil
			}
			cmd.Dir = filepath.Join(target, "repos", n.Repo)
			if n.live != "" {
				cmd.Dir = n.real
			}
			cmd.Env = append(cmd.Env, "PATH="+filepath.Join(target, "bin")+":"+os.Getenv("PATH"))
		}
		cmd.Stdout = os.Stdout
		if machine {
			cmd.Stdout = os.Stderr
		}
		cmd.Stderr = os.Stderr
		if e := cmd.Run(); e != nil {
			if n == nil {
				return fmt.Errorf("refresh bin: %w", e)
			}
			return fmt.Errorf("%s setup: %w", n.Repo, e)
		}
		return nil
	}); e != nil {
		return e
	}
	if !machine {
		fmt.Println(target)
	}
	return os.WriteFile(marker, []byte(sum), 0644)
}

// readLinks maps identities to their entries under links. Each entry is a
// symlink to the linked directory, so installations that point at the entry
// follow later link and unlink commands.
func readLinks(dir string) (map[string]string, error) {
	out := map[string]string{}
	if _, e := os.Stat(dir); os.IsNotExist(e) {
		return out, nil
	}
	e := filepath.WalkDir(dir, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&fs.ModeSymlink == 0 {
			return nil
		}
		rel, e := filepath.Rel(dir, path)
		if e != nil {
			return e
		}
		if id, e := canonical(filepath.ToSlash(rel)); e == nil && id == filepath.ToSlash(rel) {
			out[id] = path
		}
		return nil
	})
	return out, e
}

func link(args []string) error {
	flags := flag.NewFlagSet("link", flag.ContinueOnError)
	if e := flags.Parse(args); e != nil {
		return e
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("expected one directory")
	}
	src, n, e := localRoot(flags.Arg(0))
	if e != nil {
		return e
	}
	if n.Identity == "" {
		return fmt.Errorf("set repo in %s/.lumiqo/apc.yaml to link it", src)
	}
	if e = assemble("setup", []string{src}); e != nil {
		return e
	}
	data, e := dataHome()
	if e != nil {
		return e
	}
	cache, e := cacheHome()
	if e != nil {
		return e
	}
	guard, e := lockCache(cache)
	if e != nil {
		return e
	}
	defer guard.Close()
	entry := filepath.Join(data, "links", n.Repo)
	if info, e := os.Lstat(entry); e == nil && info.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("refusing to replace %s", entry)
	}
	if e = os.MkdirAll(filepath.Dir(entry), 0755); e != nil {
		return e
	}
	// A leading dot keeps an interrupted replacement out of readLinks.
	next := filepath.Join(filepath.Dir(entry), ".apc-new-"+filepath.Base(entry))
	os.Remove(next)
	if e = os.Symlink(src, next); e != nil {
		return e
	}
	if e = os.Rename(next, entry); e != nil {
		os.Remove(next)
		return e
	}
	fmt.Fprintf(os.Stderr, "linked %s -> %s\n", n.Repo, src)
	return nil
}

func unlink(args []string) error {
	flags := flag.NewFlagSet("unlink", flag.ContinueOnError)
	if e := flags.Parse(args); e != nil {
		return e
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("expected one identity")
	}
	var id string
	var e error
	if flags.NArg() == 1 {
		id, e = canonical(flags.Arg(0))
	} else {
		var n *node
		_, n, e = localRoot(".")
		if n != nil {
			id = n.Repo
		}
	}
	if e != nil {
		return e
	}
	data, e := dataHome()
	if e != nil {
		return e
	}
	cache, e := cacheHome()
	if e != nil {
		return e
	}
	guard, e := lockCache(cache)
	if e != nil {
		return e
	}
	defer guard.Close()
	entry := filepath.Join(data, "links", id)
	if info, e := os.Lstat(entry); e != nil || info.Mode()&fs.ModeSymlink == 0 {
		return fmt.Errorf("%s is not linked", id)
	}
	if e = os.Remove(entry); e != nil {
		return e
	}
	fmt.Fprintf(os.Stderr, "unlinked %s\n", id)
	return nil
}

func listLinks() error {
	data, e := dataHome()
	if e != nil {
		return e
	}
	links, e := readLinks(filepath.Join(data, "links"))
	if e != nil {
		return e
	}
	ids := make([]string, 0, len(links))
	for id := range links {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		target, _ := os.Readlink(links[id])
		state := ""
		if _, e := os.Stat(links[id]); e != nil {
			state = " (missing)"
		}
		fmt.Printf("%s -> %s%s\n", id, target, state)
	}
	return nil
}
