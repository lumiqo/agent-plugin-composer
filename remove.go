package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var hexID = regexp.MustCompile(`^(sha256:)?[0-9a-f]{4,64}$`)

// removal is one item to delete. Image rows carry Image and ID, hosts carry Root.
type removal struct {
	listing
	ref string // argument for docker image rm
}

// selectImages resolves target to managed image rows. Unlabeled images are
// never selected.
func selectImages(target string, keepLatest bool) ([]removal, error) {
	rows, e := listImages(false)
	if e != nil {
		return nil, e
	}
	var managed []listing
	for _, r := range rows {
		if !r.Missing {
			managed = append(managed, r)
		}
	}
	var picked []listing
	switch {
	case slices.ContainsFunc(managed, func(r listing) bool { return r.Image == target }):
		picked = slices.DeleteFunc(slices.Clone(managed), func(r listing) bool { return r.Image != target })
	case hexID.MatchString(target) && slices.ContainsFunc(managed, func(r listing) bool {
		return strings.HasPrefix(strings.TrimPrefix(r.ID, "sha256:"), strings.TrimPrefix(target, "sha256:"))
	}):
		want := strings.TrimPrefix(target, "sha256:")
		picked = slices.DeleteFunc(slices.Clone(managed), func(r listing) bool { return !strings.HasPrefix(strings.TrimPrefix(r.ID, "sha256:"), want) })
		ids := map[string]bool{}
		for _, r := range picked {
			ids[r.ID] = true
		}
		if len(ids) > 1 {
			return nil, fmt.Errorf("image ID %q is ambiguous", target)
		}
	case identity.MatchString(target):
		picked = slices.DeleteFunc(slices.Clone(managed), func(r listing) bool { return r.Identity != target })
		if len(picked) == 0 {
			return nil, fmt.Errorf("no apc image for identity %s", target)
		}
		if keepLatest {
			slices.SortFunc(picked, func(a, b listing) int { return cmp.Or(b.date.Compare(a.date), cmp.Compare(a.ID, b.ID)) })
			newest := picked[0].ID
			picked = slices.DeleteFunc(picked, func(r listing) bool { return r.ID == newest })
		}
	default:
		for _, r := range rows {
			if r.Image == target || (hexID.MatchString(target) && strings.HasPrefix(strings.TrimPrefix(r.ID, "sha256:"), strings.TrimPrefix(target, "sha256:"))) {
				return nil, fmt.Errorf("%s was not created by apc (no %s label)", target, metadataLabel)
			}
		}
		return nil, fmt.Errorf("no apc image %q", target)
	}
	var out []removal
	seen := map[string]bool{}
	for _, r := range picked {
		ref := r.Image
		if ref == "<none>" {
			ref = r.ID
		}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		out = append(out, removal{r, ref})
	}
	slices.SortFunc(out, func(a, b removal) int {
		return cmp.Or(cmp.Compare(a.Identity, b.Identity), b.date.Compare(a.date), cmp.Compare(a.Image, b.Image))
	})
	return out, nil
}

// selectHosts resolves target (identity or identity@hash) below the plugins or
// builds directory.
func selectHosts(target, dest string, build, keepLatest bool) (string, []removal, error) {
	if dest == "" {
		cmd := "install"
		if build {
			cmd = "build"
		}
		var e error
		if dest, e = defaultDest(cmd); e != nil {
			return "", nil, e
		}
	}
	base, e := filepath.Abs(dest)
	if e != nil {
		return "", nil, e
	}
	id := versionSuffix.ReplaceAllString(target, "")
	if !identity.MatchString(id) {
		return "", nil, fmt.Errorf("invalid host target %q: expected domain/owner/repo or domain/owner/repo@hash", target)
	}
	if canon, e := canonical(id); e == nil {
		target = canon + strings.TrimPrefix(target, id)
		id = canon
	}
	found, e := scanHosts(base)
	if e != nil {
		return "", nil, e
	}
	var out []removal
	for _, r := range found {
		if r.Identity == id && (id == target || r.Root == filepath.Join(base, target)) {
			out = append(out, removal{listing: r})
		}
	}
	if len(out) == 0 {
		return "", nil, fmt.Errorf("no apc installation for %s in %s", target, base)
	}
	if keepLatest {
		slices.SortFunc(out, func(a, b removal) int { return cmp.Or(b.date.Compare(a.date), cmp.Compare(a.Root, b.Root)) })
		out = out[1:]
	}
	slices.SortFunc(out, func(a, b removal) int { return cmp.Compare(a.Root, b.Root) })
	return base, out, nil
}

func removeImage(ref string) error {
	cmd := exec.Command("docker", "image", "rm", ref)
	cmd.Stderr = os.Stderr
	if e := cmd.Run(); e != nil {
		return fmt.Errorf("docker image rm %s: %w", ref, e)
	}
	return nil
}

func removeHost(base, root string) error {
	rel, e := filepath.Rel(base, root)
	if e != nil || !filepath.IsLocal(rel) {
		return fmt.Errorf("refusing to remove %s outside %s", root, base)
	}
	if info, e := os.Lstat(filepath.Join(root, installMarker)); e != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("refusing to remove %s: not an apc installation", root)
	}
	if e := os.RemoveAll(root); e != nil {
		return e
	}
	// Prune empty owner and domain directories, never base itself.
	for dir := filepath.Dir(root); dir != base && strings.HasPrefix(dir, base+"/"); dir = filepath.Dir(dir) {
		if os.Remove(dir) != nil {
			break
		}
	}
	return nil
}

func remove(args []string) error {
	flags := flag.NewFlagSet("remove", flag.ContinueOnError)
	machine := flags.Bool("json", false, "print a JSON array of removed items")
	dry := flags.Bool("dry-run", false, "print what would be removed")
	keep := flags.Bool("keep-latest", false, "with an identity, keep the newest image or installation")
	host := flags.Bool("host", false, "remove host installations")
	build := flags.Bool("build", false, "with --host, use builds instead of plugins")
	dest := flags.String("dest", "", "with --host, directory replacing the plugins or builds directory")
	// Allow flags after the target.
	var rest []string
	for {
		if e := flags.Parse(args); e != nil {
			return e
		}
		if flags.NArg() == 0 {
			break
		}
		rest = append(rest, flags.Arg(0))
		args = flags.Args()[1:]
	}
	if len(rest) != 1 {
		return fmt.Errorf("remove takes exactly one target")
	}
	target := rest[0]
	if !*host && (*build || *dest != "") {
		return fmt.Errorf("--build and --dest require --host")
	}
	var items []removal
	var base string
	var e error
	if *host {
		base, items, e = selectHosts(target, *dest, *build, *keep)
	} else {
		items, e = selectImages(target, *keep)
		if e == nil && *keep && !identity.MatchString(target) {
			e = fmt.Errorf("--keep-latest requires an identity")
		}
	}
	if e != nil {
		return e
	}
	done := []listing{}
	var failure error
	for _, it := range items {
		if !*dry {
			if *host {
				failure = removeHost(base, it.Root)
			} else {
				failure = removeImage(it.ref)
			}
			if failure != nil {
				break
			}
		}
		done = append(done, it.listing)
	}
	if *machine {
		out := make([]map[string]string, 0, len(done))
		for _, r := range done {
			m := map[string]string{"identity": r.Identity}
			if r.Root != "" {
				m["root"] = r.Root
			} else {
				m["image"], m["id"] = r.Image, r.ID
			}
			out = append(out, m)
		}
		if e := json.NewEncoder(os.Stdout).Encode(out); e != nil {
			return e
		}
	} else {
		verb := "removed"
		if *dry {
			verb = "would remove"
		}
		for _, r := range done {
			fmt.Println(verb, cmp.Or(r.Root, r.Image))
		}
	}
	return failure
}
