package main

import (
	"cmp"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"
)

type imageMetadata struct {
	Identity    string          `json:"identity,omitempty"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Version     string          `json:"version,omitempty"`
	Ref         string          `json:"ref,omitempty"`
	Harnesses   []string        `json:"harnesses,omitempty"`
	Commit      string          `json:"commit,omitempty"`
	Skills      json.RawMessage `json:"skills,omitempty"`
	MCPServers  json.RawMessage `json:"mcpServers,omitempty"`
	Mounts      []string        `json:"mounts,omitzero"`
}

type listing struct {
	imageMetadata
	Root    string `json:"root,omitempty"`
	Image   string `json:"image,omitempty"`
	ID      string `json:"id,omitempty"`
	Created string `json:"created,omitempty"`
	Size    *int64 `json:"size,omitempty"`
	Missing bool   `json:"missingMetadata,omitempty"`
	date    time.Time
}

func dockerImages(args ...string) ([]byte, error) {
	cmd := exec.Command("docker", append([]string{"image"}, args...)...)
	cmd.Stderr = os.Stderr
	b, e := cmd.Output()
	if e != nil {
		return nil, fmt.Errorf("docker image %s: %w", args[0], e)
	}
	return b, nil
}

// imageInfo is what list needs from docker image inspect. An image ID names its
// content, so a cached entry never goes stale. Tags do change and are not cached.
type imageInfo struct {
	Created  string  `json:"created"`
	Size     int64   `json:"size"`
	Metadata *string `json:"metadata,omitempty"` // the raw label; nil without one
}

// inspectImages returns the details of ids, asking Docker only for those the
// cache does not hold. The cache is optional: failing to use it is not an error.
func inspectImages(ids []string) (map[string]imageInfo, error) {
	file := ""
	cached := map[string]imageInfo{}
	if dir, e := cacheHome(); e == nil {
		file = filepath.Join(dir, "images-v1.json")
		if b, e := os.ReadFile(file); e != nil || json.Unmarshal(b, &cached) != nil {
			cached = map[string]imageInfo{}
		}
	}
	// Keep only images that still exist, so the file does not grow forever.
	found := map[string]imageInfo{}
	var missing []string
	for _, id := range ids {
		if info, ok := cached[id]; ok {
			found[id] = info
		} else {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return found, nil
	}
	for batch := range slices.Chunk(missing, 64) {
		b, e := dockerImages(append([]string{"inspect"}, batch...)...)
		if e != nil {
			return nil, e
		}
		var images []struct {
			ID, Created string
			Size        int64
			Config      struct{ Labels map[string]string }
		}
		if e = json.Unmarshal(b, &images); e != nil {
			return nil, fmt.Errorf("docker image inspect: %w", e)
		}
		for _, img := range images {
			info := imageInfo{Created: img.Created, Size: img.Size}
			if label, ok := img.Config.Labels[metadataLabel]; ok {
				info.Metadata = &label
			}
			found[img.ID] = info
		}
	}
	if file != "" {
		saveImageCache(file, found)
	}
	return found, nil
}

// saveImageCache replaces the file atomically; concurrent runs may overwrite
// each other, which only costs another inspection.
func saveImageCache(file string, images map[string]imageInfo) {
	b, e := json.Marshal(images)
	if e != nil {
		return
	}
	tmp, e := os.CreateTemp(filepath.Dir(file), ".images-*")
	if e != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, e = tmp.Write(b)
	if cmp.Or(e, tmp.Close()) == nil {
		_ = os.Rename(tmp.Name(), file)
	}
}

func listImages(host bool) ([]listing, error) {
	rows := []listing{}
	b, e := dockerImages("ls", "--no-trunc", "--format", "{{.ID}} {{.Repository}}:{{.Tag}}")
	if e != nil {
		if !host {
			return nil, e
		}
		fmt.Fprintln(os.Stderr, "warning: showing host installations only:", e)
		return rows, nil
	}
	tags := map[string][]string{}
	var ids []string
	for line := range strings.Lines(string(b)) {
		id, tag, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		if _, seen := tags[id]; !seen {
			ids = append(ids, id)
			tags[id] = nil
		}
		// Untagged and digest-only images have no usable tag.
		if !strings.HasSuffix(tag, ":<none>") && !slices.Contains(tags[id], tag) {
			tags[id] = append(tags[id], tag)
		}
	}
	slices.Sort(ids)
	images, e := inspectImages(ids)
	if e != nil {
		return nil, e
	}
	for _, id := range ids {
		info, ok := images[id]
		if !ok {
			return nil, fmt.Errorf("docker image inspect: no details for %s", id)
		}
		var row listing
		row.Missing = info.Metadata == nil
		if !row.Missing {
			if e = json.Unmarshal([]byte(*info.Metadata), &row.imageMetadata); e != nil || row.Identity == "" {
				return nil, fmt.Errorf("invalid %s label on %s", metadataLabel, id)
			}
			if len(tags[id]) == 0 {
				tags[id] = []string{"<none>"}
			}
		}
		row.ID, row.Created, row.Size = id, info.Created, &info.Size
		row.date, _ = time.Parse(time.RFC3339, info.Created)
		for _, tag := range tags[id] {
			if row.Missing && !strings.HasPrefix(tag, "apc/") && !strings.HasPrefix(tag, "apc-local/") {
				continue
			}
			row.Image = tag
			rows = append(rows, row)
		}
	}
	return rows, nil
}

// hostRef returns the requested root ref recorded in the installed lock,
// omitted for local builds and linked roots.
func hostRef(root, id string) string {
	if fi, e := os.Lstat(filepath.Join(root, "repos", id)); e != nil || fi.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	b, e := os.ReadFile(filepath.Join(root, ".lumiqo/apc.lock"))
	if e != nil {
		return ""
	}
	var l lock
	if json.Unmarshal(b, &l) != nil || len(l.Order) == 0 || l.Order[0].Repo != id || l.Order[0].Ref == "WORKTREE" {
		return ""
	}
	return l.Order[0].Ref
}

var versionSuffix = regexp.MustCompile(`@[0-9a-f]{16}$`)

// scanHosts finds installations below base.
func scanHosts(base string) ([]listing, error) {
	var rows []listing
	e := filepath.WalkDir(base, func(path string, d fs.DirEntry, e error) error {
		if os.IsNotExist(e) {
			return nil
		}
		if e != nil {
			return e
		}
		if !d.IsDir() || path == base {
			return nil
		}
		rel, e := filepath.Rel(base, path)
		if e != nil {
			return e
		}
		if strings.Count(rel, "/") < 2 {
			return nil
		}
		// Stop at domain/owner/repo, before entering any payload.
		id := versionSuffix.ReplaceAllString(rel, "")
		if !identity.MatchString(id) {
			return filepath.SkipDir
		}
		info, e := os.Lstat(filepath.Join(path, installMarker))
		var mtime time.Time
		if os.IsNotExist(e) {
			return filepath.SkipDir
		}
		if e != nil {
			return e
		}
		if info.Mode().IsRegular() {
			mtime = info.ModTime()
			meta := imageMetadata{Identity: id}
			details := rootInfo(path)
			meta.Name, _ = details["name"].(string)
			meta.Description, _ = details["description"].(string)
			meta.Version, _ = details["version"].(string)
			meta.Harnesses, _ = details["harnesses"].([]string)
			meta.Ref = hostRef(path, id)
			rows = append(rows, listing{imageMetadata: meta, Root: path, date: mtime})
		}
		return filepath.SkipDir
	})
	return rows, e
}

func listHosts(dest string) ([]listing, error) {
	dirs := []string{}
	for _, cmd := range []string{"install", "build", "setup"} {
		dir, e := defaultDest(cmd)
		if e != nil {
			return nil, e
		}
		dirs = append(dirs, dir)
	}
	if dest != "" {
		dirs = append(dirs, dest)
	}
	seen := map[string]bool{}
	var rows []listing
	for _, dir := range dirs {
		base, e := filepath.Abs(dir)
		if e != nil {
			return nil, e
		}
		if seen[base] {
			continue
		}
		seen[base] = true
		found, e := scanHosts(base)
		if e != nil {
			return nil, e
		}
		rows = append(rows, found...)
	}
	return rows, nil
}

func list(args []string) error {
	flags := flag.NewFlagSet("list", flag.ContinueOnError)
	machine := flags.Bool("json", false, "print a JSON array")
	host := flags.Bool("host", false, "include host installations")
	dest := flags.String("dest", "", "additional host directory")
	links := flags.Bool("links", false, "show links only")
	if e := flags.Parse(args); e != nil {
		return e
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("list takes no positional arguments")
	}
	if *links {
		if flags.NFlag() != 1 {
			return fmt.Errorf("--links must be used alone")
		}
		return listLinks()
	}
	if *dest != "" && !*host {
		return fmt.Errorf("--dest requires --host")
	}
	rows, e := listImages(*host)
	if e != nil {
		return e
	}
	if *host {
		hosts, e := listHosts(*dest)
		if e != nil {
			return e
		}
		rows = append(rows, hosts...)
	}
	slices.SortFunc(rows, func(a, b listing) int {
		return cmp.Or(cmp.Compare(a.Identity, b.Identity), b.date.Compare(a.date), cmp.Compare(a.Image, b.Image), cmp.Compare(a.Root, b.Root))
	})
	if *machine {
		return json.NewEncoder(os.Stdout).Encode(rows)
	}
	if len(rows) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "IDENTITY\tIMAGE / ROOT\tIMAGE ID\tCOMMIT\tCREATED\tSIZE (B)\tMOUNTS")
	for _, r := range rows {
		if r.Root != "" {
			fmt.Fprintf(w, "%s\t%s\t-\t-\t-\t-\t-\n", r.Identity, r.Root)
			continue
		}
		if r.Missing {
			r.Identity = "(no metadata)"
		}
		id := strings.TrimPrefix(r.ID, "sha256:")
		fmt.Fprintf(w, "%s\t%s\t%.12s\t%.12s\t%s\t%d\t%s\n", r.Identity, r.Image, id, cmp.Or(r.Commit, "-"), r.Created, *r.Size, strings.Join(r.Mounts, ","))
	}
	return w.Flush()
}
