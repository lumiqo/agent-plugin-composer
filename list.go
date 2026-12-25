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
	Identity   string          `json:"identity,omitempty"`
	Commit     string          `json:"commit,omitempty"`
	Skills     json.RawMessage `json:"skills,omitempty"`
	MCPServers json.RawMessage `json:"mcpServers,omitempty"`
	Mounts     []string        `json:"mounts,omitzero"`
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

func listImages(host bool) ([]listing, error) {
	rows := []listing{}
	b, e := dockerImages("ls", "--quiet", "--no-trunc")
	if e != nil {
		if !host {
			return nil, e
		}
		fmt.Fprintln(os.Stderr, "warning: showing host installations only:", e)
		return rows, nil
	}
	ids := strings.Fields(string(b))
	slices.Sort(ids)
	for batch := range slices.Chunk(slices.Compact(ids), 64) {
		b, e := dockerImages(append([]string{"inspect"}, batch...)...)
		if e != nil {
			return nil, e
		}
		var images []struct {
			ID, Created string
			Size        int64
			RepoTags    []string
			Config      struct{ Labels map[string]string }
		}
		if e = json.Unmarshal(b, &images); e != nil {
			return nil, fmt.Errorf("docker image inspect: %w", e)
		}
		for _, img := range images {
			label, ok := img.Config.Labels[metadataLabel]
			var row listing
			if ok {
				if e = json.Unmarshal([]byte(label), &row.imageMetadata); e != nil || row.Identity == "" {
					return nil, fmt.Errorf("invalid %s label on %s", metadataLabel, img.ID)
				}
			}
			row.Missing = !ok
			row.ID, row.Created, row.Size = img.ID, img.Created, &img.Size
			row.date, _ = time.Parse(time.RFC3339, img.Created)
			if ok && len(img.RepoTags) == 0 {
				img.RepoTags = []string{"<none>"}
			}
			for _, tag := range img.RepoTags {
				if !ok && !strings.HasPrefix(tag, "apc/") && !strings.HasPrefix(tag, "apc-local/") {
					continue
				}
				row.Image = tag
				rows = append(rows, row)
			}
		}
	}
	return rows, nil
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
		if os.IsNotExist(e) {
			return filepath.SkipDir
		}
		if e != nil {
			return e
		}
		if info.Mode().IsRegular() {
			rows = append(rows, listing{imageMetadata: imageMetadata{Identity: id}, Root: path, date: info.ModTime()})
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
