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
)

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
	if e = os.MkdirAll(filepath.Dir(path), 0755); e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".apc-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	_, e = f.Write(append(b, '\n'))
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

func checkLinks(dir string) error {
	return filepath.WalkDir(dir, func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, e := os.Readlink(path)
			if e != nil {
				return e
			}
			resolved, e := filepath.EvalSymlinks(path)
			if e != nil || filepath.IsAbs(target) || !inside(dir, resolved) {
				return fmt.Errorf("invalid or external link %s", path)
			}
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

func snapshot(src, dst string) error {
	files, e := git(src, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if e != nil {
		return e
	}
	if e = os.MkdirAll(dst, 0755); e != nil {
		return e
	}
	for _, name := range strings.Split(files, "\x00") {
		if name == "" || name == ".lumiqo/apc.lock" {
			continue
		}
		skip := false
		for _, s := range strings.Split(name, "/") {
			if environment(s) {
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

func run(args []string) error {
	if len(args) == 0 || (args[0] != "build" && args[0] != "install" && args[0] != "path") {
		return fmt.Errorf("usage: apc install|build [flags] [directory or domain/owner/repo]\n       apc path [--dest directory] domain/owner/repo")
	}
	build := args[0] == "build"
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	var dest string
	var machine, update bool
	var version string
	if !build {
		flags.StringVar(&dest, "dest", "", "plugins directory (default $XDG_DATA_HOME/apc/plugins)")
	}
	if args[0] == "install" {
		flags.BoolVar(&machine, "json", false, "print installed identity and root as JSON")
	}
	if args[0] != "path" {
		flags.BoolVar(&update, "update", false, "refresh Git refs")
		flags.StringVar(&version, "version", "HEAD", "remote root ref")
	}
	var tag string
	if build {
		flags.StringVar(&tag, "tag", "", "image tag")
	}
	if e := flags.Parse(args[1:]); e != nil {
		return e
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("expected one root")
	}
	if !build && dest == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			home, e := os.UserHomeDir()
			if e != nil {
				return e
			}
			data = filepath.Join(home, ".local/share")
		}
		dest = filepath.Join(data, "apc/plugins")
	}
	if args[0] == "path" {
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
	cache, e := os.UserCacheDir()
	if e != nil {
		return e
	}
	cache = filepath.Join(cache, "apc")
	if e = os.MkdirAll(cache, 0755); e != nil {
		return e
	}
	guard, e := os.Open(cache)
	if e != nil {
		return e
	}
	defer guard.Close()
	if e = syscall.Flock(int(guard.Fd()), syscall.LOCK_EX); e != nil {
		return e
	}
	tmp, e := os.MkdirTemp("", "apc-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(tmp)
	r := resolver{cache: filepath.Join(cache, "git"), tmp: tmp, locked: map[string]pin{}, loaded: map[requirement]*node{}}
	arg := flags.Arg(0)
	if arg == "" {
		arg = "."
	}
	info, err := os.Stat(arg)
	local := err == nil && info.IsDir()
	src, e := filepath.Abs(arg)
	if e != nil {
		return e
	}
	name := arg
	if local {
		src, e = filepath.EvalSymlinks(src)
		if e != nil {
			return e
		}
		if prefix, e := git(src, "rev-parse", "--show-prefix"); e != nil || prefix != "" {
			return fmt.Errorf("expected a Git working tree root")
		}
		name, e = git(src, "config", "--get", "remote.origin.url")
		if e != nil {
			name = "local/workspace/" + filepath.Base(src)
		}
	}
	id, e := canonical(name)
	if e != nil {
		return e
	}
	target, e := filepath.Abs(filepath.Join(dest, id))
	if e != nil {
		return e
	}
	lockPath := filepath.Join(cache, "locks", id, "apc.lock")
	if local {
		if !build && (inside(src, target) || inside(target, src)) {
			return fmt.Errorf("installation overlaps source")
		}
		if meta, e := os.Lstat(filepath.Join(src, ".lumiqo")); e == nil && !meta.IsDir() {
			return fmt.Errorf(".lumiqo must be a directory")
		}
		lockPath = filepath.Join(src, ".lumiqo/apc.lock")
	}
	var old lock
	if b, err := os.ReadFile(lockPath); err == nil && !update {
		if e = json.Unmarshal(b, &old); e != nil {
			return fmt.Errorf("invalid lock (use --update): %w", e)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	var root *node
	if local {
		root = &node{pin: pin{Repo: id, Ref: "WORKTREE"}, dir: filepath.Join(tmp, "root")}
		if e = snapshot(src, root.dir); e != nil {
			return e
		}
		// A local root is mutable. Recording HEAD here would dirty the lock
		// every time the lock itself is committed.
		if e = root.read(); e != nil {
			return e
		}
	} else {
		if !refName.MatchString(version) || strings.Contains(version, "..") {
			return fmt.Errorf("invalid root version")
		}
		if len(old.Order) > 0 && old.Order[0].Repo == id && old.Order[0].Ref == version {
			r.locked[id] = old.Order[0]
		}
		root, e = r.load(requirement{id, version})
		if e != nil {
			return e
		}
		if !update && r.locked[id].Commit != root.Commit {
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
		if e = os.Rename(n.dir, dst); e != nil {
			return e
		}
		n.dir = dst
		fmt.Fprintf(os.Stderr, "%s %s %s\n", n.Repo, n.Ref, n.Commit)
	}
	if !local {
		src = root.dir
	}
	if e = compose(payload, order, l); e != nil {
		return e
	}
	sum, e := digest(payload)
	if e != nil {
		return e
	}
	if build {
		e = dockerBuild(tmp, src, payload, order, tag, sum)
	} else {
		e = install(payload, target, order, sum, machine)
	}
	if e != nil {
		return e
	}
	if update || old.Version != l.Version || old.Input != l.Input || !slices.Equal(old.Order, l.Order) {
		if e = writeJSON(lockPath, l); e != nil {
			return e
		}
	}
	if machine {
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"identity": id, "root": target})
	}
	return nil
}

const installMarker = ".lumiqo/installed"

func install(payload, target string, order []*node, sum string, machine bool) (err error) {
	marker := filepath.Join(target, installMarker)
	if b, e := os.ReadFile(marker); e == nil && bytes.Equal(b, []byte(sum)) {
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
	if e := setupSteps(order, func(repo, line string) error {
		cmd := exec.Command("/bin/sh", "-ec", line)
		cmd.Dir = target
		if repo != "" {
			cmd.Dir = filepath.Join(target, "repos", repo)
			cmd.Env = append(os.Environ(), "PATH="+filepath.Join(target, "bin")+":"+os.Getenv("PATH"))
		}
		cmd.Stdout = os.Stdout
		if machine {
			cmd.Stdout = os.Stderr
		}
		cmd.Stderr = os.Stderr
		if e := cmd.Run(); e != nil {
			if repo == "" {
				return fmt.Errorf("refresh bin: %w", e)
			}
			return fmt.Errorf("%s setup: %w", repo, e)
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
