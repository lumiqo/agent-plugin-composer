package main

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed schemas/*.json
var schemas embed.FS

const schemaBase = "https://agent-plugins.org/schemas/1.1.0/"

type object = map[string]any

func document(file string) (object, error) {
	b, e := os.ReadFile(file)
	if e != nil {
		return nil, e
	}
	var obj object
	if e = json.Unmarshal(b, &obj); e != nil {
		return nil, fmt.Errorf("%s: %w", file, e)
	}
	if obj == nil {
		return nil, fmt.Errorf("expected object in %s", file)
	}
	return obj, nil
}

func emit(dir, kind string, obj object) error {
	file := kind + ".schema.json"
	url := schemaBase + file
	obj["$schema"] = url
	raw, e := schemas.ReadFile("schemas/" + file)
	if e != nil {
		return e
	}
	schema, e := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if e != nil {
		return e
	}
	c := jsonschema.NewCompiler()
	if e = c.AddResource(url, schema); e != nil {
		return e
	}
	validator, e := c.Compile(url)
	if e != nil {
		return e
	}
	if e = validator.Validate(obj); e != nil {
		return fmt.Errorf("%s.json: %w", kind, e)
	}
	return writeJSON(filepath.Join(dir, kind+".json"), obj)
}

func compose(dir string, order []*node, l lock) error {
	root := order[0]
	meta := filepath.Join(dir, ".lumiqo")
	if e := os.MkdirAll(meta, 0755); e != nil {
		return e
	}
	original := filepath.Join(root.dir, ".lumiqo")
	if _, e := os.Stat(original); e == nil {
		if e = os.CopyFS(meta, os.DirFS(original)); e != nil {
			return e
		}
	}
	if e := writeJSON(filepath.Join(meta, "apc.lock"), l); e != nil {
		return e
	}
	plugin, e := document(filepath.Join(root.dir, "plugin.json"))
	if os.IsNotExist(e) {
		plugin = object{}
	} else if e != nil {
		return e
	}
	if root.Name != "" {
		plugin["name"] = root.Name
	}
	if _, ok := plugin["name"]; !ok {
		name := regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(strings.ToLower(filepath.Base(root.Repo)), "-")
		plugin["name"] = strings.Trim(name, "-")
	}
	if e = emit(dir, "plugin", plugin); e != nil {
		return e
	}
	servers := object{}
	kinds := []string{"skills", "bin"}
	if hasSetup(order) {
		// COPY --chown must include bin even when all commands are generated.
		if e = os.Mkdir(filepath.Join(dir, "bin"), 0755); e != nil {
			return e
		}
		kinds = []string{"skills"}
	}
	for _, n := range order {
		for _, kind := range kinds {
			if e = expose(dir, n, kind); e != nil {
				return e
			}
		}
		for _, file := range []string{"mcp.json", ".lumiqo/mcp.json"} {
			if e = mergeMCP(n, file, servers); e != nil {
				return fmt.Errorf("%s/%s: %w", n.Repo, file, e)
			}
		}
	}
	if e = emit(dir, "mcp", object{"mcpServers": servers}); e != nil {
		return e
	}
	var live []string
	for _, n := range order {
		if n.live != "" {
			live = append(live, n.dir)
		}
	}
	return checkLinks(dir, live...)
}

func expose(dir string, n *node, kind string) error {
	entries, e := os.ReadDir(filepath.Join(n.dir, kind))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	dst := filepath.Join(dir, kind)
	if e = os.MkdirAll(dst, 0755); e != nil {
		return e
	}
	for _, entry := range entries {
		name := entry.Name()
		src := filepath.Join(n.dir, kind, name)
		info, e := os.Stat(src)
		if e != nil {
			return e
		}
		if kind == "skills" && !info.IsDir() {
			continue
		}
		if kind == "bin" && (!info.Mode().IsRegular() || info.Mode()&0111 == 0) {
			continue
		}
		rel, e := filepath.Rel(dst, src)
		if e != nil {
			return e
		}
		if e = os.Symlink(rel, filepath.Join(dst, name)); os.IsExist(e) {
			continue
		} else if e != nil {
			return e
		}
		fmt.Fprintf(os.Stderr, "%s/%s <- %s\n", kind, name, n.Repo)
	}
	return nil
}

func mergeMCP(n *node, file string, out object) error {
	doc, e := document(filepath.Join(n.dir, file))
	if os.IsNotExist(e) {
		return nil
	}
	if e != nil {
		return e
	}
	legacy := file != "mcp.json" && doc["$schema"] == nil
	servers, ok := doc["mcpServers"].(object)
	if !ok {
		return fmt.Errorf("expected mcpServers object")
	}
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		raw := servers[name]
		if _, exists := out[name]; exists {
			continue
		}
		s, ok := raw.(object)
		if !ok {
			return fmt.Errorf("invalid server %s", name)
		}
		if legacy && s["type"] == nil {
			if _, ok := s["command"]; ok {
				s["type"] = "stdio"
			} else {
				s["type"] = "streamable-http"
			}
		}
		if s["type"] == "stdio" {
			if e = rebase(n.Repo, s, legacy); e != nil {
				return fmt.Errorf("%s: %w", name, e)
			}
		}
		out[name] = s
		fmt.Fprintf(os.Stderr, "mcp/%s <- %s\n", name, n.Repo)
	}
	return nil
}

const pluginRoot = "${PLUGIN_ROOT}"

// pluginData is left to the client: Composer does not scope it.
const pluginData = "${PLUGIN_DATA}"

func rebase(repo string, s object, legacy bool) error {
	base := "repos/" + repo
	expand := strings.NewReplacer(pluginRoot, pluginRoot+"/"+base).Replace
	cwd, ok := s["cwd"].(string)
	if _, present := s["cwd"]; present && !ok {
		return fmt.Errorf("invalid cwd")
	}
	data := cwd == pluginData || strings.HasPrefix(cwd, pluginData+"/")
	var sub string
	switch {
	case data:
		sub = strings.TrimPrefix(strings.TrimPrefix(cwd, pluginData), "/")
		if sub == "" {
			sub = "."
		}
		s["cwd"] = expand(cwd)
	case cwd == pluginRoot || cwd == "" || cwd == ".":
		sub = "."
	case strings.HasPrefix(cwd, pluginRoot+"/"):
		sub = strings.TrimPrefix(cwd, pluginRoot+"/")
	case strings.HasPrefix(cwd, "./") || legacy:
		sub = cwd
	default:
		return fmt.Errorf("unsupported cwd %q", cwd)
	}
	if sub == "" {
		sub = "."
	}
	if !filepath.IsLocal(sub) || strings.Contains(sub, "${PLUGIN_") {
		return fmt.Errorf("invalid cwd %q", cwd)
	}
	if !data {
		s["cwd"] = "./" + filepath.Join(base, sub)
	}
	command, _ := s["command"].(string)
	if strings.Contains(command, pluginData) {
		return fmt.Errorf("command cannot expand %s", pluginData)
	}
	if legacy && strings.HasPrefix(command, pluginRoot+"/") {
		command = "./" + strings.TrimPrefix(command, pluginRoot+"/")
		legacy = false
	}
	if strings.HasPrefix(command, "./") || (legacy && strings.Contains(command, "/")) {
		if filepath.IsAbs(command) {
			return fmt.Errorf("absolute command")
		}
		if legacy {
			if data {
				return fmt.Errorf("cannot resolve a data-relative command")
			}
			command = filepath.Join(sub, command)
		}
		if !filepath.IsLocal(command) {
			return fmt.Errorf("command escapes repo")
		}
		s["command"] = "./" + filepath.Join(base, command)
	} else if strings.ContainsAny(command, "/\\") || strings.Contains(command, "${") || strings.ContainsAny(command, " \t\n") {
		return fmt.Errorf("expected a bare executable or ./path")
	}
	if args, ok := s["args"].([]any); ok {
		for i, a := range args {
			if v, ok := a.(string); ok {
				args[i] = expand(v)
			}
		}
	}
	if env, ok := s["env"].(object); ok {
		for k, a := range env {
			if v, ok := a.(string); ok {
				env[k] = expand(v)
			}
		}
	}
	return nil
}

func hasSetup(order []*node) bool {
	return slices.ContainsFunc(order, func(n *node) bool { return len(n.Setup) > 0 })
}

// Run the same shell steps on the host and in the final image. Only initialized
// repositories participate in PATH, so pending parents cannot shadow dependencies.
func setupSteps(order []*node, run func(*node, string) error) error {
	if !hasSetup(order) {
		return nil
	}
	refresh := func(initialized []*node) error {
		var repos []string
		for _, n := range initialized {
			repos = append(repos, n.Repo)
		}
		return run(nil, `cd ./bin
for link in ./* ./.[!.]* ./..?*; do
    if [ -L "$link" ]; then rm "$link"; fi
done
for repo in `+strings.Join(repos, " ")+`; do
    dir="../repos/$repo/bin"
    for file in "$dir"/* "$dir"/.[!.]* "$dir"/..?*; do
        [ -f "$file" ] && [ -x "$file" ] || continue
        link="./${file##*/}"
        [ -L "$link" ] || ln -s "$file" "$link"
    done
done`)
	}
	for i := len(order) - 1; i >= 0; i-- {
		n := order[i]
		if len(n.Setup) == 0 {
			continue
		}
		if i+1 < len(order) {
			if err := refresh(order[i+1:]); err != nil {
				return err
			}
		}
		for _, line := range n.Setup {
			if err := run(n, line); err != nil {
				return err
			}
		}
	}
	return refresh(order)
}
