package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
	"golang.org/x/mod/semver"
)

type requirement struct {
	Repo    string
	Version string
}
type manifest struct {
	Version int
	// Identity and Tag describe a local checkout: build and link use the
	// identity, and a lock that uses the link records the tag as its ref.
	Identity     string `yaml:"repo" json:",omitempty"`
	Tag          string `json:",omitempty"`
	Name         string
	Dependencies []requirement
	Docker       struct {
		Base      string
		Harnesses []string `json:",omitempty"`
	}
	Harnesses []string
	Setup     []string
	// Mounts are directories relative to the home directory that the plugin
	// needs at runtime, for example to keep data across runs.
	Mounts []string `json:",omitempty"`
}
type pin struct {
	Repo   string `json:"repo"`
	Ref    string `json:"ref"`
	Commit string `json:"commit,omitempty"`
}
type lock struct {
	Version int    `json:"version"`
	Input   string `json:"input"`
	Order   []pin  `json:"order"`
}
type node struct {
	pin
	manifest
	dir string
	// live is the link target placed in the payload for a linked repository
	// and real its resolved directory. Both are empty for fetched sources.
	live, real string
}

var identity = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*/[a-zA-Z0-9_][a-zA-Z0-9_.-]*/[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
var refName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_./+-]*$`)
var sha = regexp.MustCompile(`^[a-f0-9]{40}([a-f0-9]{24})?$`)

func canonical(s string) (string, error) {
	s = strings.TrimSuffix(strings.TrimSuffix(s, "/"), ".git")
	s = strings.TrimPrefix(s, "https://")
	if strings.HasPrefix(s, "git@") {
		s = strings.Replace(strings.TrimPrefix(s, "git@"), ":", "/", 1)
	}
	if !identity.MatchString(s) {
		return "", fmt.Errorf("expected domain/owner/repo")
	}
	domain, path, _ := strings.Cut(s, "/")
	if strings.EqualFold(domain, "github.com") {
		path = strings.ToLower(path)
	}
	return strings.ToLower(domain) + "/" + path, nil
}

func (n *node) read() error {
	b, e := os.ReadFile(filepath.Join(n.dir, ".lumiqo/apc.yaml"))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if e = d.Decode(&n.manifest); e != nil {
		return e
	}
	if n.Version != 1 {
		return fmt.Errorf("%s: expected apc version 1", n.Repo)
	}
	if n.Identity != "" {
		if n.Identity, e = canonical(n.Identity); e != nil {
			return fmt.Errorf("%s: repo: %w", n.Repo, e)
		}
	}
	if n.Tag != "" && (!refName.MatchString(n.Tag) || strings.Contains(n.Tag, "..")) {
		return fmt.Errorf("%s: invalid tag %q", n.Repo, n.Tag)
	}
	for _, m := range n.Mounts {
		if !validMount(m) {
			return fmt.Errorf("%s: invalid mount %q: use a clean path relative to the home directory", n.Repo, m)
		}
	}
	for i := range n.Dependencies {
		r := &n.Dependencies[i]
		if r.Repo, e = canonical(r.Repo); e != nil {
			return e
		}
		if r.Version == "" {
			r.Version = "HEAD"
		}
		if !refName.MatchString(r.Version) || strings.Contains(r.Version, "..") {
			return fmt.Errorf("invalid version %q", r.Version)
		}
	}
	return nil
}

func validMount(m string) bool {
	return m != "." && filepath.IsLocal(m) && filepath.Clean(m) == m &&
		!strings.HasPrefix(m, "~") && !strings.ContainsAny(m, "=,\"\\\x00\r\n")
}

// mounts lists the mounts of every repository once, in a stable order.
func mounts(order []*node) []string {
	all := []string{}
	for _, n := range order {
		all = append(all, n.Mounts...)
	}
	slices.Sort(all)
	return slices.Compact(all)
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, e := cmd.Output()
	if e != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], e, stderr.String())
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

type resolver struct {
	cache, tmp string
	locked     map[string]pin
	loaded     map[requirement]*node
	links      map[string]string
	linked     map[string]*node
}

func warnIdentity(n *node) {
	if n.Identity != "" && n.Identity != n.Repo {
		fmt.Fprintf(os.Stderr, "warning: %s declares repo %s\n", n.Repo, n.Identity)
	}
}

// A link replaces every version of a repository. The lock records the tag the
// linked directory declares, or the requested version, without checking that
// the remote has it.
func (r *resolver) link(q requirement, entry string) (*node, error) {
	if n := r.linked[q.Repo]; n != nil {
		return n, nil
	}
	real, e := filepath.EvalSymlinks(entry)
	if e != nil {
		return nil, fmt.Errorf("linked %s: %w", q.Repo, e)
	}
	n := &node{pin: pin{Repo: q.Repo, Ref: q.Version}, dir: real, live: entry, real: real}
	if e = n.read(); e != nil {
		return nil, e
	}
	warnIdentity(n)
	if n.Tag != "" {
		n.Ref = n.Tag
	}
	r.linked[q.Repo] = n
	return n, nil
}

func (r *resolver) load(q requirement) (*node, error) {
	if entry, ok := r.links[q.Repo]; ok {
		return r.link(q, entry)
	}
	if n := r.loaded[q]; n != nil {
		return n, nil
	}
	db := filepath.Join(r.cache, q.Repo)
	if e := os.MkdirAll(db, 0755); e != nil {
		return nil, e
	}
	if _, e := os.Stat(filepath.Join(db, "HEAD")); os.IsNotExist(e) {
		if _, e = git(db, "init", "--bare"); e != nil {
			return nil, e
		}
	}
	ref := q.Version
	if p := r.locked[q.Repo]; p.Ref == ref && sha.MatchString(p.Commit) {
		ref = p.Commit
	}
	remote := "https://" + q.Repo + ".git"
	if !sha.MatchString(ref) {
		if _, e := git(db, "fetch", "--no-tags", remote, ref); e != nil {
			return nil, e
		}
		ref = "FETCH_HEAD"
	} else if _, e := git(db, "cat-file", "-e", ref+"^{commit}"); e != nil {
		if _, e = git(db, "fetch", "--no-tags", remote, ref); e != nil {
			return nil, e
		}
	}
	id, e := git(db, "rev-parse", "--verify", ref+"^{commit}")
	if e != nil {
		return nil, e
	}
	if _, e = git(db, "update-ref", "refs/apc/"+id, id); e != nil {
		return nil, e
	}
	dir, e := os.MkdirTemp(r.tmp, "source")
	if e != nil {
		return nil, e
	}
	if e = os.Chmod(dir, 0755); e != nil {
		return nil, e
	}
	if _, e = git(db, "clone", "--shared", "--no-checkout", db, dir); e != nil {
		return nil, e
	}
	if _, e = git(dir, "checkout", "--detach", id); e != nil {
		return nil, e
	}
	if e = os.RemoveAll(filepath.Join(dir, ".git")); e != nil {
		return nil, e
	}
	n := &node{pin: pin{q.Repo, q.Version, id}, dir: dir}
	if e = stripEnvironments(dir); e != nil {
		return nil, e
	}
	if e = checkLinks(dir); e != nil {
		return nil, e
	}
	if e = n.read(); e != nil {
		return nil, e
	}
	warnIdentity(n)
	r.loaded[q] = n
	return n, nil
}

func selectRef(a, b string) (string, error) {
	if a == "" || a == b {
		return b, nil
	}
	x, y := "v"+strings.TrimPrefix(a, "v"), "v"+strings.TrimPrefix(b, "v")
	if !semver.IsValid(x) || !semver.IsValid(y) || semver.Major(x) != semver.Major(y) {
		return "", fmt.Errorf("incompatible refs %s and %s", a, b)
	}
	if semver.Compare(x, y) < 0 {
		return b, nil
	}
	return a, nil
}

// Rebuild requirements after upgrades so removed edges cannot affect the final graph.
func (r *resolver) resolve(root *node) ([]*node, error) {
	graph := []*node{root}
	// Follow only reachable locked edges. A transitive upgrade can supersede a
	// direct tag that is no longer available, even in the local object cache.
	visited := map[string]bool{root.Repo: true}
	for i := 0; i < len(graph); i++ {
		for _, q := range graph[i].Dependencies {
			p, ok := r.locked[q.Repo]
			if !ok || visited[q.Repo] || !sha.MatchString(p.Commit) {
				continue
			}
			if best, e := selectRef(q.Version, p.Ref); e != nil || best != p.Ref {
				continue
			}
			n, e := r.load(requirement{q.Repo, p.Ref})
			if e != nil {
				return nil, fmt.Errorf("%s: %w", q.Repo, e)
			}
			graph = append(graph, n)
			visited[q.Repo] = true
		}
	}
	seen := map[string]bool{}
	for {
		refs := map[string]string{}
		var names []string
		var conflict error
		for _, n := range graph {
			for _, q := range n.Dependencies {
				if q.Repo == root.Repo {
					return nil, fmt.Errorf("cycle through %s", root.Repo)
				}
				if refs[q.Repo] == "" {
					names = append(names, q.Repo)
				}
				v, e := selectRef(refs[q.Repo], q.Version)
				if e != nil {
					conflict = fmt.Errorf("%s: %w", q.Repo, e)
					continue
				}
				refs[q.Repo] = v
			}
		}
		next := []*node{root}
		for _, name := range names {
			n, e := r.load(requirement{name, refs[name]})
			if e != nil {
				return nil, fmt.Errorf("%s: %w", name, e)
			}
			next = append(next, n)
		}
		if slices.Equal(graph, next) {
			if conflict != nil {
				return nil, conflict
			}
			return precedence(next)
		}
		key, _ := json.Marshal([]any{names, refs})
		if seen[string(key)] {
			return nil, fmt.Errorf("unstable dependency selection")
		}
		seen[string(key)] = true
		graph = next
	}
}

// Stable Kahn traversal. Discovery order breaks ties between ready nodes.
func precedence(graph []*node) ([]*node, error) {
	incoming := map[string]int{}
	for _, n := range graph {
		for _, d := range n.Dependencies {
			incoming[d.Repo]++
		}
	}
	var order []*node
	for len(order) < len(graph) {
		var ready *node
		for _, n := range graph {
			if incoming[n.Repo] == 0 {
				ready = n
				break
			}
		}
		if ready == nil {
			return nil, fmt.Errorf("dependency cycle")
		}
		incoming[ready.Repo] = -1
		order = append(order, ready)
		for _, d := range ready.Dependencies {
			incoming[d.Repo]--
		}
	}
	return order, nil
}
