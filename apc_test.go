package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func must(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func put(t *testing.T, dir, file, body string) {
	t.Helper()
	path := filepath.Join(dir, file)
	must(t, os.MkdirAll(filepath.Dir(path), 0755))
	mode := os.FileMode(0644)
	if strings.HasPrefix(file, "bin/") {
		mode = 0755
	}
	must(t, os.WriteFile(path, []byte(body), mode))
}
func read(t *testing.T, path string) string {
	t.Helper()
	b, e := os.ReadFile(path)
	must(t, e)
	return string(b)
}
func g(t *testing.T, dir string, args ...string) { t.Helper(); _, e := git(dir, args...); must(t, e) }
func fixture(t *testing.T) string {
	d := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", d+"/cache")
	t.Setenv("XDG_STATE_HOME", d+"/state")
	t.Setenv("XDG_DATA_HOME", d+"/data")
	t.Setenv("GIT_CONFIG_GLOBAL", d+"/config")
	put(t, d, "config", fmt.Sprintf("[user]\n name = test\n email = test@example.org\n[url \"file://%s/\"]\n insteadOf = https://example.org/org/\n", d))
	return d
}
func repo(t *testing.T, d, name, manifest string) string {
	dir := d + "/" + name + ".git"
	must(t, os.MkdirAll(dir, 0755))
	g(t, dir, "init")
	// The origin is never read: identities come from apc.yaml.
	g(t, dir, "remote", "add", "origin", dir)
	put(t, dir, ".lumiqo/apc.yaml", "version: 1\nrepo: example.org/org/"+name+"\n"+manifest)
	return dir
}
func commit(t *testing.T, dir string) { g(t, dir, "add", "."); g(t, dir, "commit", "-m", "test") }

const rootID = "example.org/org/root"

func TestInstallLockMigration(t *testing.T) {
	d := fixture(t)
	t.Setenv("HOME", d)
	t.Setenv("XDG_STATE_HOME", "")
	root := repo(t, d, "root", "")
	put(t, root, "skills/x/SKILL.md", "original")
	commit(t, root)
	args := []string{"install", "--host", "--no-image", rootID}
	must(t, run(args))
	rel := "apc/locks/" + rootID + "/apc.lock"
	state := d + "/.local/state/" + rel
	legacy := d + "/cache/" + rel
	original := read(t, state)
	put(t, d+"/cache", rel, original)
	must(t, os.Remove(state))
	put(t, root, "skills/x/SKILL.md", "updated")
	commit(t, root)

	must(t, run(args))
	if _, e := os.Stat(legacy); !os.IsNotExist(e) {
		t.Fatalf("expected legacy lock to be removed, got %v", e)
	}
	put(t, d+"/cache", rel, "invalid stale lock")
	must(t, os.RemoveAll(d+"/cache/apc/git"))
	must(t, run(args))
	if read(t, state) != original || read(t, d+"/data/apc/plugins/"+rootID+"/skills/x/SKILL.md") != "original" {
		t.Fatal("install did not preserve the migrated pin")
	}
}

func TestInstall(t *testing.T) {
	d := fixture(t)
	c := repo(t, d, "c", "setup: [touch ready]\n")
	put(t, c, "skills/x/old", "old")
	commit(t, c)
	g(t, c, "tag", "v1.0.0")
	put(t, c, "new", "new")
	commit(t, c)
	g(t, c, "tag", "v1.2.0")
	for _, name := range []string{"a", "b"} {
		v := "v1.0.0"
		if name == "b" {
			v = "v1.2.0"
		}
		dir := repo(t, d, name, "dependencies: [{repo: example.org/org/c, version: "+v+"}]\nsetup: ['test -f ../c/ready', 'touch ready']\n")
		put(t, dir, "skills/x/SKILL.md", name)
		put(t, dir, "bin/testcmd", name)
		put(t, dir, "mcp.json", `{"mcpServers":{"x":{"type":"stdio","command":"./bin/testcmd","cwd":"./skills","args":["${PLUGIN_ROOT}","${PLUGIN_DATA}"]},"web":{"type":"sse","url":"https://example.org"}}}`)
		commit(t, dir)
	}
	spec := "dependencies: [{repo: example.org/org/a}, {repo: example.org/org/b}]\nsetup: ['test -f ../a/ready && test -f ../b/ready', 'echo run >> log']\n"
	root := repo(t, d, "root", spec)
	put(t, root, "bin/testcmd", "root")
	put(t, root, ".lumiqo/mcp.json", `{"mcpServers":{"legacy":{"command":"./testcmd","cwd":"bin"}}}`)
	commit(t, root)
	target := d + "/data/apc/builds/" + rootID
	must(t, run([]string{"build", "--host", "--no-image", root}))
	var l lock
	must(t, json.Unmarshal([]byte(read(t, root+"/.lumiqo/apc.lock")), &l))
	if len(l.Order) != 4 || l.Order[3].Ref != "v1.2.0" {
		t.Fatal(l)
	}
	a := d + "/a.git"
	put(t, a, "skills/x/SKILL.md", "updated")
	commit(t, a)
	put(t, target, "keep", "yes")
	must(t, run([]string{"build", "--host", "--no-image", root}))
	if read(t, target+"/keep") != "yes" || read(t, target+"/skills/x/SKILL.md") != "a" {
		t.Fatal("lock or reuse")
	}
	must(t, run([]string{"build", "--host", "--no-image", "--update", root}))
	if read(t, target+"/skills/x/SKILL.md") != "updated" {
		t.Fatal("update")
	}
	put(t, root, ".lumiqo/apc.yaml", "version: 1\nrepo: "+rootID+"\nsetup: ['exit 42']\n")
	if run([]string{"build", "--host", "--no-image", root}) == nil {
		t.Fatal("expected failure")
	}
	moved := d + "/moved"
	must(t, os.Rename(target, moved))
	if read(t, moved+"/bin/testcmd") != "root" || read(t, moved+"/skills/x/SKILL.md") != "updated" {
		t.Fatal("override")
	}
	if _, e := os.Stat(moved + "/skills/x/old"); !os.IsNotExist(e) {
		t.Fatal("merged skill")
	}
	doc, e := document(moved + "/mcp.json")
	must(t, e)
	servers := doc["mcpServers"].(object)
	x := servers["x"].(object)
	if x["command"] != "./repos/example.org/org/a/bin/testcmd" || x["cwd"] != "./repos/example.org/org/a/skills" || x["args"].([]any)[0] != pluginRoot+"/repos/example.org/org/a" || servers["web"].(object)["url"] != "https://example.org" || servers["legacy"].(object)["command"] != "./repos/"+rootID+"/bin/testcmd" {
		t.Fatal(doc)
	}
	put(t, root, ".lumiqo/apc.yaml", "version: 1\nrepo: "+rootID+"\n")
	must(t, run([]string{"build", "--host", "--no-image", root}))
	if strings.Contains(read(t, root+"/.lumiqo/apc.lock"), "org/a") {
		t.Fatal("stale dependencies")
	}
}
func TestConflicts(t *testing.T) {
	for _, v := range []string{"v2.0.0", "main", "HEAD"} {
		if _, e := selectRef("v1.0.0", v); e == nil {
			t.Fatal(v)
		}
	}
	d := fixture(t)
	a := repo(t, d, "a", "dependencies: [{repo: example.org/org/b}]")
	commit(t, a)
	b := repo(t, d, "b", "dependencies: [{repo: example.org/org/a}]")
	commit(t, b)
	root := repo(t, d, "root", "dependencies: [{repo: example.org/org/a}]")
	if e := run([]string{"build", "--host", "--no-image", root}); e == nil || !strings.Contains(e.Error(), "cycle") {
		t.Fatal(e)
	}
}
func TestDocker(t *testing.T) {
	if os.Getenv("APC_DOCKER_TEST") == "" {
		t.Skip("set APC_DOCKER_TEST=1 for live builds")
	}
	for _, useFile := range []bool{true, false} {
		t.Run(fmt.Sprint(useFile), func(t *testing.T) {
			d := fixture(t)
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			a := repo(t, d, "a", "docker: {base: ignored}\nsetup: ['mkdir -p bin && cp /bin/true bin/generated && cp /bin/true bin/stale && cp /bin/false bin/shared && touch ready']\n")
			put(t, a, "Dockerfile", "INVALID")
			put(t, a, "skills/x/SKILL.md", "skill")
			commit(t, a)
			spec := "dependencies: [{repo: example.org/org/a}]\nsetup: ['generated && rm ../a/bin/stale && mkdir -p bin && cp /bin/true bin/shared', 'test -f ../a/ready && test -f .lumiqo/apc.yaml && test ! -e .venv && touch ready']\n"
			root := repo(t, d, "root", spec)
			put(t, root, ".venv/host", "host")
			put(t, root, ".dockerignore", ".*\nvisible\n")
			if useFile {
				put(t, root, "visible", "ok")
				put(t, root, "Dockerfile.dockerignore", ".*\nsecret\n")
				put(t, root, "secret", "hidden")
				put(t, root, "Dockerfile", "FROM ubuntu:24.04 AS earlier\nUSER 1000:1000\nFROM earlier\nCOPY . /context\nRUN test -f /context/visible && test ! -e /context/secret && test ! -e /context/.lumiqo\nWORKDIR /work")
			}
			tag := fmt.Sprintf("apc-test-%d-%t", os.Getpid(), useFile)
			defer exec.Command("docker", "image", "rm", tag).Run()
			must(t, run([]string{"build", "--tag", tag, root}))
			checkListed(t, tag+":latest", rootID)
			label, e := exec.Command("docker", "image", "inspect", "--format", `{{index .Config.Labels "org.lumiqot.agent-plugin.root"}}`, tag).Output()
			must(t, e)
			if string(label) != "/opt/plugin\n" {
				t.Fatalf("unexpected plugin root %q", label)
			}
			raw, e := exec.Command("docker", "image", "inspect", "--format", `{{index .Config.Labels "`+metadataLabel+`"}}`, tag).Output()
			must(t, e)
			var meta map[string]any
			must(t, json.Unmarshal(raw, &meta))
			if meta["identity"] != rootID || meta["skills"].([]any)[0] != "x" || meta["mounts"] == nil {
				t.Fatalf("unexpected metadata %s", raw)
			}
			files, e := os.ReadDir(tmp)
			must(t, e)
			if len(files) > 0 {
				t.Fatal(files)
			}
			check := "test ! -L /opt/plugin/bin/stale && test $(readlink /opt/plugin/bin/shared) = ../repos/" + rootID + "/bin/shared && /opt/plugin/bin/generated && /opt/plugin/bin/shared && test -f /opt/plugin/repos/" + rootID + "/ready && test -f /opt/plugin/skills/x/SKILL.md && test -f /opt/plugin/.lumiqo/apc.lock"
			if useFile {
				check += " && test $(id -u) = 1000 && test $PWD = /work"
			}
			out, e := exec.Command("docker", "run", "--rm", tag, "sh", "-ec", check).CombinedOutput()
			if e != nil {
				t.Fatal(e, string(out))
			}
			if !useFile {
				lockPath := root + "/.lumiqo/apc.lock"
				before := read(t, lockPath)
				put(t, root, ".lumiqo/apc.yaml", "version: 1\nrepo: "+rootID+"\ndocker: {base: ubuntu:24.04}\nsetup: ['exit 23']\n")
				if e = run([]string{"build", "--tag", tag, root}); e == nil {
					t.Fatal("expected setup failure")
				}
				if read(t, lockPath) != before {
					t.Fatal("failed build changed lock")
				}
				files, e = os.ReadDir(tmp)
				must(t, e)
				if len(files) > 0 {
					t.Fatal(files)
				}
			}

		})
	}
}

func TestOfflineUpgrade(t *testing.T) {
	d := fixture(t)
	c := repo(t, d, "c", "")
	commit(t, c)
	g(t, c, "tag", "v1.0.0")
	put(t, c, "selected", "higher")
	commit(t, c)
	g(t, c, "tag", "v1.1.0")
	b := repo(t, d, "b", "dependencies: [{repo: example.org/org/c, version: v1.1.0}]")
	commit(t, b)
	root := repo(t, d, "root", "dependencies: [{repo: example.org/org/c, version: v1.0.0}, {repo: example.org/org/b}]")
	commit(t, root)
	must(t, run([]string{"build", "--host", "--no-image", root}))
	commit(t, root)
	// A clean remote install must use the published lock and skip the lower tag.
	g(t, c, "tag", "-d", "v1.0.0")
	t.Setenv("XDG_CACHE_HOME", d+"/empty")
	must(t, run([]string{"install", "--host", "--no-image", "--dest", d + "/remote", rootID}))
	for _, name := range []string{"root", "b", "c"} {
		must(t, os.Rename(d+"/"+name+".git", d+"/"+name+".offline"))
	}
	must(t, run([]string{"install", "--host", "--no-image", "--dest", d + "/offline", rootID}))
	if read(t, d+"/offline/"+rootID+"/repos/example.org/org/c/selected") != "higher" {
		t.Fatal("missing upgrade")
	}
}

func TestInvalidInputs(t *testing.T) {
	d := fixture(t)
	root := repo(t, d, "root", "")
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	check := func(expected string, args ...string) {
		t.Helper()
		e := run(append(args, root))
		if e == nil || !strings.Contains(e.Error(), expected) {
			t.Fatalf("expected %q, got %v", expected, e)
		}
		files, e := os.ReadDir(tmp)
		must(t, e)
		if len(files) != 0 {
			t.Fatal(files)
		}
	}
	check("expected domain/owner/repo", "install")
	check("nothing to do", "build", "--no-image", "--no-host")
	check("--no-image requires --host", "build", "--no-image")
	check("--versioned requires --host", "build", "--versioned")
	check("--host and --no-host", "build", "--host", "--no-host")
	put(t, root, ".lumiqo/apc.yaml", "version: 1\nrepo: not-an-identity\n")
	check("repo", "build", "--host", "--no-image")
	put(t, root, ".lumiqo/apc.yaml", "version: 1\ndocker: {harnesses: [unknown]}\n")
	check("unsupported docker.harnesses", "build")
	put(t, root, "Dockerfile", "FROM scratch")
	put(t, root, ".lumiqo/apc.yaml", "version: 1\ndocker: {base: scratch}\n")
	check("ambiguous", "build")
	put(t, root, "plugin.json", `{"name":"bad name"}`)
	check("plugin.json", "build", "--host", "--no-image")
	put(t, root, "plugin.json", `{"name":"valid"}`)
	put(t, root, "mcp.json", `{"mcpServers":{"x":{"type":"stdio","command":"./../../escape"}}}`)
	check("escapes", "build", "--host", "--no-image")
	must(t, os.Symlink("../outside", root+"/link"))
	check("external link", "build", "--host", "--no-image")
}

func TestRebase(t *testing.T) {
	s := object{"command": "python", "args": []any{"server.py"}, "env": object{"DIR": pluginRoot + "/app"}, "cwd": pluginRoot + "/app"}
	must(t, rebase(rootID, s, false))
	if s["command"] != "python" || s["cwd"] != "./repos/"+rootID+"/app" || s["env"].(object)["DIR"] != pluginRoot+"/repos/"+rootID+"/app" {
		t.Fatal(s)
	}
	s = object{"command": "tool", "cwd": pluginData + "/logs"}
	must(t, rebase(rootID, s, false))
	if s["cwd"] != pluginData+"/logs" {
		t.Fatal(s)
	}
}

func TestDiscovery(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "apc")
	if out, e := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	d := fixture(t)
	src := repo(t, d, "root", "setup: ['echo setup && echo ran >> runs']\n")
	for _, custom := range []bool{false, true} {
		target := d + "/data/apc/builds/" + rootID
		installArgs := []string{"build", "--json", "--host", "--no-image"}
		pathArgs := []string{"path", "--build"}
		if custom {
			target = d + "/custom plugins/" + rootID
			installArgs = append(installArgs, "--dest", "custom plugins")
			pathArgs = append(pathArgs, "--dest", "custom plugins")
		}
		pathArgs = append(pathArgs, "https://EXAMPLE.org/org/root.git")
		lookup := func() (string, error) {
			cmd := exec.Command(bin, pathArgs...)
			cmd.Dir = d
			cmd.Env = append(os.Environ(), "PATH=/nonexistent", "XDG_CACHE_HOME=relative")
			out, e := cmd.Output()
			return string(out), e
		}
		if out, e := lookup(); e == nil || out != "" {
			t.Fatalf("missing installation returned %q, %v", out, e)
		}
		for range 2 {
			cmd := exec.Command(bin, append(installArgs, src)...)
			cmd.Dir = d
			out, e := cmd.Output()
			must(t, e)
			var result struct{ Identity, Root string }
			must(t, json.Unmarshal(out, &result))
			if result.Identity != rootID || result.Root != target {
				t.Fatalf("unexpected install output %s", out)
			}
		}
		out, e := lookup()
		must(t, e)
		if out != target+"\n" || read(t, target+"/repos/"+rootID+"/runs") != "ran\n" {
			t.Fatalf("unexpected lookup output or repeated setup for %q", out)
		}
		must(t, os.Remove(filepath.Join(target, installMarker)))
		if out, e := lookup(); e == nil || out != "" {
			t.Fatalf("unmanaged directory returned %q, %v", out, e)
		}
	}
}

func TestSetupCommands(t *testing.T) {
	cache, err := exec.Command("go", "env", "GOCACHE").Output()
	must(t, err)
	t.Setenv("GOCACHE", strings.TrimSpace(string(cache)))
	d := fixture(t)
	dep := repo(t, d, "dep", `setup:
  - go build -o bin/generated main.go
  - cp bin/generated bin/shared
`)
	put(t, dep, "main.go", "package main\nfunc main(){ println(\"generated\") }")
	commit(t, dep)
	mid := repo(t, d, "mid", `dependencies: [{repo: example.org/org/dep}]
setup:
  - generated 2> ready
  - cp bin/tool bin/shared
`)
	put(t, mid, "bin/tool", "#!/bin/sh\necho mid\n")
	commit(t, mid)
	root := repo(t, d, "root", `dependencies: [{repo: example.org/org/mid}]
setup:
  - test "$(cat ../mid/ready)" = generated && test "$(shared)" = mid
  - rm bin/shared bin/stale ../mid/bin/tool
  - chmod -x bin/disabled
  - cp ../mid/bin/shared bin/new
`)
	for _, name := range []string{"shared", "stale", "disabled"} {
		put(t, root, "bin/"+name, "#!/bin/sh\nexit 1\n")
	}
	target := d + "/data/apc/builds/" + rootID
	for i := 0; i < 2; i++ {
		must(t, run([]string{"build", "--host", "--no-image", root}))
		for name, repo := range map[string]string{"generated": "dep", "shared": "mid", "new": "root"} {
			link, err := os.Readlink(target + "/bin/" + name)
			must(t, err)
			if link != "../repos/example.org/org/"+repo+"/bin/"+name {
				t.Fatal(link)
			}
		}
		for _, name := range []string{"stale", "disabled", "tool"} {
			if _, err := os.Lstat(target + "/bin/" + name); !os.IsNotExist(err) {
				t.Fatalf("stale %s: %v", name, err)
			}
		}
		if i == 0 {
			put(t, target, "keep", "yes")
		}
	}
	if read(t, target+"/keep") != "yes" {
		t.Fatal("cache miss")
	}
}

// Composer leaves ${PLUGIN_DATA} to the client.
func TestPluginData(t *testing.T) {
	servers := object{}
	n := &node{dir: t.TempDir()}
	n.Repo = rootID
	put(t, n.dir, "mcp.json", `{"mcpServers":{"s":{
		"type":"stdio","command":"./run","cwd":"${PLUGIN_DATA}/work",
		"args":["${PLUGIN_DATA}","--home=${HOME}/.cache/x"],
		"env":{"PATHS":"${PLUGIN_ROOT}:${PLUGIN_DATA}"}
	}}}`)
	put(t, n.dir, ".lumiqo/mcp.json", `{"mcpServers":{"legacy":{"command":"node","cwd":"${PLUGIN_DATA}"}}}`)
	for _, file := range []string{"mcp.json", ".lumiqo/mcp.json"} {
		must(t, mergeMCP(n, file, servers))
	}
	s := servers["s"].(object)
	args := s["args"].([]any)
	if args[0] != pluginData || args[1] != "--home=${HOME}/.cache/x" ||
		s["env"].(object)["PATHS"] != pluginRoot+"/repos/"+rootID+":"+pluginData ||
		s["cwd"] != pluginData+"/work" || servers["legacy"].(object)["cwd"] != pluginData ||
		s["command"] != "./repos/"+rootID+"/run" {
		t.Fatal(servers)
	}
	must(t, emit(t.TempDir(), "mcp", object{"mcpServers": servers}))
	for _, s := range []object{
		{"command": "node", "cwd": pluginData + "/../other"},
		{"command": pluginData + "/run"},
		{"command": "./run", "cwd": pluginData},
	} {
		if rebase(rootID, s, true) == nil {
			t.Fatalf("accepted unsupported legacy server %v", s)
		}
	}
}

func TestMounts(t *testing.T) {
	for _, m := range []string{".cache/x", ".local/share/tool", "data"} {
		if !validMount(m) {
			t.Errorf("rejected %q", m)
		}
	}
	for _, m := range []string{"", ".", "..", "../x", "/abs", "~/x", "a/../b", "a/", "./a", "a=b", "a,b", "a\nb"} {
		if validMount(m) {
			t.Errorf("accepted %q", m)
		}
	}
	a, b := &node{}, &node{}
	a.Mounts, b.Mounts = []string{"b", "a"}, []string{"a", "c"}
	if got := mounts([]*node{a, b}); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatal(got)
	}
	d := fixture(t)
	dep := repo(t, d, "c", "mounts: [.cache/dep]\n")
	commit(t, dep)
	root := repo(t, d, "root", "dependencies: [{repo: example.org/org/c}]\nmounts: [.local/share/root]\n")
	commit(t, root)
	out := output(t, "build", "--json", "--host", "--no-image", root)
	if got := out["mounts"].([]any); len(got) != 2 || got[0] != ".cache/dep" || got[1] != ".local/share/root" {
		t.Fatal(out)
	}
	put(t, root, ".lumiqo/apc.yaml", "version: 1\nrepo: "+rootID+"\nmounts: [../escape]\n")
	if run([]string{"build", "--host", "--no-image", root}) == nil {
		t.Fatal("accepted an escaping mount")
	}
}

func TestDockerInheritedUser(t *testing.T) {
	if os.Getenv("APC_DOCKER_TEST") == "" {
		t.Skip("set APC_DOCKER_TEST=1 for live builds")
	}
	for _, tc := range []struct{ name, user, ids, file string }{
		{"no-setup", "ubuntu", "1000:1000", ""},
		{"numeric", "12345:23456", "12345:23456", ""},
		{"named", "ubuntu", "1000:1000", "FROM %s\nWORKDIR /custom"},
		{"stages", "ubuntu:ubuntu", "1000:1000", "ARG BASE=%s\nFROM --platform=$BUILDPLATFORM ${BASE} AS source\nFROM source AS middle\nFROM middle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := fixture(t)
			tag := fmt.Sprintf("apc-test-%d-%s", os.Getpid(), tc.name)
			base := tag + ":base"
			cmd := exec.Command("docker", "buildx", "build", "--load", "-t", base, "-")
			cmd.Stdin = strings.NewReader("FROM ubuntu:24.04\nWORKDIR /inherited\nUSER " + tc.user)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
			defer exec.Command("docker", "image", "rm", base).Run()
			check := "test $(id -u):$(id -g) = " + tc.ids
			spec := "setup: ['" + check + " && touch ready && mkdir bin && cp /bin/true bin/generated']\n"
			if tc.name == "no-setup" {
				spec = ""
			}
			if tc.file == "" {
				spec += "docker: {base: " + base + "}\n"
			}
			root := repo(t, d, "root", spec)
			if tc.name == "no-setup" {
				put(t, root, "bin/existing", "#!/bin/sh\nexit 0\n")
			}
			work := "/inherited"
			if tc.file != "" {
				put(t, root, "Dockerfile", fmt.Sprintf(tc.file, base))
				if strings.Contains(tc.file, "WORKDIR") {
					work = "/custom"
				}
			}
			defer exec.Command("docker", "image", "rm", tag).Run()
			must(t, run([]string{"build", "--no-host", "--tag", tag, root}))
			config, err := exec.Command("docker", "image", "inspect", "--format", "{{.Config.User}} {{.Config.WorkingDir}}", tag).Output()
			must(t, err)
			if string(config) != tc.user+" "+work+"\n" {
				t.Fatalf("unexpected image config %q", config)
			}
			check += " && test $PWD = " + work + " && cd /opt/plugin"
			if tc.name != "no-setup" {
				check += " && bin/generated && test -f repos/" + rootID + "/ready"
			}
			check += " && touch new bin/new .lumiqo/apc.lock repos/" + rootID + "/.lumiqo/apc.yaml"
			if out, err := exec.Command("docker", "run", "--rm", tag, "sh", "-ec", check).CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
		})
	}
}

func TestConfigUser(t *testing.T) {
	for _, user := range []string{"", "123", "123:456", "app-user:staff", "app_2:45"} {
		got, err := configUser([]byte(`{"User":"` + user + `"}`))
		if err != nil || got != user {
			t.Fatalf("USER %q returned %q, %v", user, got, err)
		}
	}
	for _, config := range []string{`{"User":"app\nRUN false"}`, `{"User":"app --chmod=777"}`, `{"User":"$USER"}`, `{"User":"a:b:c"}`, "invalid"} {
		if _, err := configUser([]byte(config)); err == nil {
			t.Fatalf("accepted %s", config)
		}
	}
}

func TestDefaultInstaller(t *testing.T) {
	d := t.TempDir()
	for _, name := range []string{"pi", "claude", "codex"} {
		put(t, d, "bin/"+name, "#!/bin/sh\nexit 1\n")
	}
	t.Setenv("PATH", d+"/bin")
	must(t, exec.Command("./install-harness", "pi", "claude", "codex").Run())
	if exec.Command("./install-harness", "pi", "unknown").Run() == nil {
		t.Fatal("accepted unknown harness")
	}
}

func TestDockerInstaller(t *testing.T) {
	if os.Getenv("APC_DOCKER_TEST") == "" {
		t.Skip("set APC_DOCKER_TEST=1 for live builds")
	}
	d := fixture(t)
	tag := fmt.Sprintf("apc-installer-%d", os.Getpid())
	base := tag + ":base"
	cmd := exec.Command("docker", "buildx", "build", "--load", "-t", base, "-")
	cmd.Stdin = strings.NewReader(`FROM ubuntu:24.04
ENV HOME=/runtime
RUN ln -s /bin/true /usr/local/bin/pi
COPY --chmod=755 <<'SCRIPT' /usr/local/bin/install-harness
#!/bin/sh
set -e
test "$(id -u)" = 0
test "$HOME" != /runtime
test "$*" = "pi claude codex" || exit 23
ln -s /bin/true /usr/local/bin/claude
ln -s /bin/true /usr/local/bin/codex
SCRIPT
USER ubuntu
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	defer exec.Command("docker", "image", "rm", base).Run()
	defer exec.Command("docker", "image", "rm", tag).Run()
	spec := "docker: {base: " + base + ", harnesses: [pi, claude, codex]}\n"
	root := repo(t, d, "root", spec+"setup: ['pi && claude && codex']\n")
	must(t, run([]string{"build", "--no-host", "--tag", tag, root}))
	check := `test "$(id -u)" = 1000 && test "$HOME" = /runtime && pi && claude && codex && /opt/apc/bin/install-harness pi claude codex`
	if out, err := exec.Command("docker", "run", "--rm", tag, "sh", "-ec", check).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	put(t, root, ".lumiqo/apc.yaml", "version: 1\n"+strings.ReplaceAll(spec, "pi, claude, codex", "pi"))
	if run([]string{"build", "--no-host", "--tag", tag, root}) == nil {
		t.Fatal("ignored installer failure")
	}
}

func TestDockerFreshHarnesses(t *testing.T) {
	if os.Getenv("APC_HARNESS_TEST") == "" {
		t.Skip("set APC_HARNESS_TEST=1 to download and test all three CLIs")
	}
	root := repo(t, fixture(t), "root", "docker: {harnesses: [pi, claude, codex]}\n")
	tag := fmt.Sprintf("apc-fresh-%d", os.Getpid())
	defer exec.Command("docker", "image", "rm", tag).Run()
	must(t, run([]string{"build", "--no-host", "--tag", tag, root}))
	check := `test "$HOME" = /home/ubuntu && pi --version && claude --version && codex --version`
	if out, err := exec.Command("docker", "run", "--rm", "--user", "ubuntu", tag, "sh", "-ec", check).CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
}

// linkFixture publishes c v1.0.0 and a root that needs it, plus a working copy
// of c outside Git with an uncommitted skill and a declared tag.
func linkFixture(t *testing.T) (d, root, work string) {
	d = fixture(t)
	c := repo(t, d, "c", "setup: ['echo ran >> runs']\n")
	put(t, c, "skills/x/SKILL.md", "remote")
	commit(t, c)
	g(t, c, "tag", "v1.0.0")
	root = repo(t, d, "root", "dependencies: [{repo: example.org/org/c, version: v1.0.0}]\nsetup: ['test -f ../c/runs']\n")
	commit(t, root)
	work = d + "/work copy"
	put(t, work, ".lumiqo/apc.yaml", "version: 1\nrepo: example.org/org/c\ntag: v1.1.0\nsetup: ['echo ran >> runs', 'test -d \"$APC_PLUGIN_ROOT/repos\"']\n")
	put(t, work, "skills/x/SKILL.md", "local")
	put(t, work, ".venv/host", "host")
	return
}

const cID = "example.org/org/c"

func TestLink(t *testing.T) {
	d, root, work := linkFixture(t)
	must(t, run([]string{"link", work}))
	if read(t, work+"/runs") != "ran\n" {
		t.Fatal("link did not run setup in place")
	}
	links, e := readLinks(d + "/data/apc/links")
	must(t, e)
	if dst, _ := os.Readlink(links[cID]); len(links) != 1 || dst != work {
		t.Fatal(links)
	}
	target := d + "/data/apc/plugins/" + rootID
	must(t, run([]string{"install", "--host", "--no-image", rootID}))
	if read(t, target+"/skills/x/SKILL.md") != "local" {
		t.Fatal("link not used")
	}
	put(t, work, "skills/x/SKILL.md", "edited")
	if read(t, target+"/skills/x/SKILL.md") != "edited" || read(t, work+"/runs") != "ran\n" {
		t.Fatal("expected live files without another setup")
	}
	var l lock
	must(t, json.Unmarshal([]byte(read(t, d+"/state/apc/locks/"+rootID+"/apc.lock")), &l))
	if l.Order[1] != (pin{Repo: cID, Ref: "v1.1.0"}) {
		t.Fatal(l.Order)
	}
	must(t, run([]string{"link", work}))
	if read(t, work+"/runs") != "ran\nran\n" {
		t.Fatal("link again must rerun setup")
	}
	must(t, run([]string{"build", "--host", "--no-image", root}))
	if !strings.Contains(read(t, root+"/.lumiqo/apc.lock"), `"ref": "v1.1.0"`) {
		t.Fatal(read(t, root+"/.lumiqo/apc.lock"))
	}
	must(t, run([]string{"unlink", cID}))
	if links, _ = readLinks(d + "/data/apc/links"); len(links) != 0 {
		t.Fatal(links)
	}
	if _, e = os.Stat(target + "/skills/x/SKILL.md"); e == nil {
		t.Fatal("unlinked repository still resolves")
	}
	must(t, run([]string{"install", "--host", "--no-image", rootID}))
	if read(t, target+"/skills/x/SKILL.md") != "remote" {
		t.Fatal("remote not restored")
	}
	if run([]string{"unlink", cID}) == nil {
		t.Fatal("unlinked twice")
	}
}

func TestPlainDirectory(t *testing.T) {
	d := fixture(t)
	src := d + "/plain"
	put(t, src, ".lumiqo/apc.yaml", "version: 1\n")
	put(t, src, "skills/x/SKILL.md", "plain")
	put(t, src, ".venv/host", "host")
	must(t, run([]string{"build", "--host", "--no-image", src}))
	target := d + "/data/apc/builds/local/workspace/plain"
	if read(t, target+"/skills/x/SKILL.md") != "plain" {
		t.Fatal("plain build")
	}
	if _, e := os.Stat(target + "/repos/local/workspace/plain/.venv"); !os.IsNotExist(e) {
		t.Fatal("environment copied")
	}
	if e := run([]string{"link", src}); e == nil || !strings.Contains(e.Error(), "set repo") {
		t.Fatal(e)
	}
}

func TestDockerLink(t *testing.T) {
	if os.Getenv("APC_DOCKER_TEST") == "" {
		t.Skip("set APC_DOCKER_TEST=1 for live builds")
	}
	_, _, work := linkFixture(t)
	repoName := "apc/" + rootID
	images := func() []string {
		out, e := exec.Command("docker", "image", "ls", "--format", "{{.Repository}}:{{.Tag}}", repoName).Output()
		must(t, e)
		return strings.Fields(string(out))
	}
	defer func() {
		for _, image := range images() {
			exec.Command("docker", "image", "rm", image).Run()
		}
	}()
	put(t, work, ".lumiqo/apc.yaml", "version: 1\nrepo: example.org/org/c\ntag: v1.1.0\ndocker: {base: ubuntu:24.04}\nsetup: ['echo ran >> runs', 'test -d \"$APC_PLUGIN_ROOT/repos\"']\n")
	must(t, run([]string{"link", work}))
	must(t, run([]string{"install", rootID}))
	must(t, run([]string{"install", rootID}))
	first := images()
	if len(first) != 1 {
		t.Fatal("expected one reused image", first)
	}
	check := "test \"$(cat /opt/plugin/skills/x/SKILL.md)\" = local && c=/opt/plugin/repos/" + cID + " && test ! -L $c && test -f $c/runs && test ! -e $c/.venv"
	if out, e := exec.Command("docker", "run", "--rm", first[0], "sh", "-ec", check).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	put(t, work, "skills/x/SKILL.md", "edited")
	must(t, run([]string{"install", rootID}))
	if len(images()) != 2 {
		t.Fatal("edit did not produce a new image")
	}
}

func TestRootInfo(t *testing.T) {
	d := fixture(t)
	root := repo(t, d, "root", "harnesses: [codex]\n")
	put(t, root, "plugin.json", `{"name":"demo","description":"A demo","version":"2.0.0"}`)
	commit(t, root)
	g(t, root, "tag", "v2.0.0")
	check := func(out map[string]any, ref string) {
		t.Helper()
		if out["name"] != "demo" || out["description"] != "A demo" || out["version"] != "2.0.0" || out["harnesses"].([]any)[0] != "codex" || out["ref"] != ref && (ref != "" || out["ref"] != nil) {
			t.Fatal(out)
		}
	}
	check(output(t, "build", "--json", "--host", "--no-image", root), "")
	check(output(t, "install", "--json", "--host", "--no-image", "--version", "v2.0.0", rootID), "v2.0.0")
	meta, e := metadata(d+"/data/apc/plugins/"+rootID, []*node{{}}, rootID, "", "v2.0.0")
	must(t, e)
	if !strings.Contains(meta, `"ref":"v2.0.0"`) || !strings.Contains(meta, `"name":"demo"`) {
		t.Fatal(meta)
	}
}
