package main

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// output runs apc and decodes the JSON object it prints.
func output(t *testing.T, args ...string) map[string]any {
	t.Helper()
	r, w, e := os.Pipe()
	must(t, e)
	old := os.Stdout
	os.Stdout = w
	e = run(args)
	os.Stdout = old
	w.Close()
	b, re := io.ReadAll(r)
	must(t, re)
	must(t, e)
	out := map[string]any{}
	must(t, json.Unmarshal(b, &out))
	return out
}

func TestInspectAndVersioned(t *testing.T) {
	d := fixture(t)
	root := repo(t, d, "root", "setup: ['echo ran >> \""+d+"/runs\"']\n")
	put(t, root, "skills/x/SKILL.md", "one")
	put(t, root, "mcp.json", `{"$schema":"`+schemaBase+`mcp.schema.json","mcpServers":{"s":{"type":"stdio","command":"./bin/s"}}}`)
	commit(t, root)
	first := output(t, "inspect", rootID)
	if first["docker"] != false || first["identity"] != rootID || !sha.MatchString(first["commit"].(string)) {
		t.Fatal(first)
	}
	if _, e := os.Stat(d + "/runs"); e == nil {
		t.Fatal("inspect ran setup")
	}
	install := func(version string) map[string]any {
		return output(t, "install", "--json", "--host", "--no-image", "--versioned", "--version", version, rootID)
	}
	a := install(first["commit"].(string))
	if a["commit"] != first["commit"] || a["skills"].([]any)[0] != "x" || a["mcpServers"].(map[string]any)["s"] == nil || !strings.Contains(a["root"].(string), rootID+"@") {
		t.Fatal(a)
	}
	put(t, root, "skills/x/SKILL.md", "two")
	commit(t, root)
	b := install(output(t, "inspect", rootID)["commit"].(string))
	if a["root"] == b["root"] || read(t, a["root"].(string)+"/skills/x/SKILL.md") != "one" || read(t, b["root"].(string)+"/skills/x/SKILL.md") != "two" {
		t.Fatal("versions must not replace each other", a, b)
	}
	if again := install(first["commit"].(string)); again["root"] != a["root"] || read(t, d+"/runs") != "ran\nran\n" {
		t.Fatal("unchanged version ran setup again")
	}

	for _, declare := range []func(){
		func() { put(t, root, "Dockerfile", "FROM scratch") },
		func() {
			must(t, os.Remove(root+"/Dockerfile"))
			put(t, root, ".lumiqo/apc.yaml", "version: 1\ndocker: {base: ubuntu:24.04}\nsetup: ['echo ran >> \""+d+"/runs\"']\n")
		},
	} {
		declare()
		commit(t, root)
		if out := output(t, "inspect", rootID); out["docker"] != true {
			t.Fatal(out)
		}
		e := run([]string{"install", "--update", "--base", "ubuntu:24.04", rootID})
		if e == nil || !strings.Contains(e.Error(), "declares its own image") || read(t, d+"/runs") != "ran\nran\n" {
			t.Fatal("--base must be rejected before setup", e)
		}
	}
}

func TestNoLinks(t *testing.T) {
	d, _, work := linkFixture(t)
	must(t, run([]string{"link", work}))
	out := output(t, "install", "--json", "--host", "--no-image", "--no-links", rootID)
	if out["root"] != d+"/data/apc/plugins/"+rootID || read(t, out["root"].(string)+"/skills/x/SKILL.md") != "remote" {
		t.Fatal("link used", out)
	}
	if _, ok := output(t, "inspect", cID)["commit"]; ok {
		t.Fatal("a link has no commit")
	}
	if _, ok := output(t, "inspect", "--no-links", cID)["commit"]; !ok {
		t.Fatal("expected the remote commit")
	}
}

func TestImageOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--user", "agent"}, {"--user", "1000"}, {"--base", "-v"}, {"--base", "a b"},
		{"--host", "--no-image", "--base", "x"}, {"--host", "--no-image", "--user", "1:1"}, {"--no-host", "--versioned"},
	} {
		if run(append(append([]string{"install"}, args...), rootID)) == nil {
			t.Fatal("accepted", args)
		}
	}
}

func TestDockerBaseAndUser(t *testing.T) {
	if os.Getenv("APC_DOCKER_TEST") == "" {
		t.Skip("set APC_DOCKER_TEST=1 for live builds")
	}
	d := fixture(t)
	root := repo(t, d, "root", "setup: ['mkdir -p \"$HOME/tool\" && cp /bin/true \"$HOME/tool/run\" && ln -s \"$HOME/tool/run\" linked']\n")
	put(t, root, "bin/hello", "#!/bin/sh\necho hello\n")
	bases := []string{"apc-test-base:one", "apc-test-base:two"}
	for _, base := range bases {
		put(t, d, "base/Dockerfile", "FROM ubuntu:24.04\nLABEL v="+base+"\n")
		if out, e := exec.Command("docker", "build", "-q", "-t", base, d+"/base").CombinedOutput(); e != nil {
			t.Fatal(e, string(out))
		}
		defer exec.Command("docker", "image", "rm", base).Run()
	}
	build := func(args ...string) string {
		out := output(t, append(append([]string{"build", "--json", "--no-host"}, args...), root)...)
		image := out["image"].(string)
		t.Cleanup(func() { exec.Command("docker", "image", "rm", image).Run() })
		return image
	}
	image := build("--base", bases[0], "--user", "1234:1234")
	// The runtime replaces HOME and does not know the image's user.
	check := `test "$(hello)" = hello && /opt/plugin/repos/` + rootID + `/linked && touch /opt/plugin/w && test "$(id -u)" = 1234`
	if out, e := exec.Command("docker", "run", "--rm", "--env", "HOME=/tmp", image, "sh", "-ec", check).CombinedOutput(); e != nil {
		t.Fatal(e, string(out))
	}
	if image != build("--base", bases[0], "--user", "1234:1234") {
		t.Fatal("unchanged image rebuilt")
	}
	if image == build("--base", bases[1], "--user", "1234:1234") || image == build("--base", bases[0]) {
		t.Fatal("base and user must change the tag")
	}
}

func TestHostOptIn(t *testing.T) {
	for _, cmd := range []string{"build", "install"} {
		t.Run(cmd, func(t *testing.T) {
			d := fixture(t)
			root := repo(t, d, "root", "setup: ['echo ran >> \"$MARKER\"']\n")
			commit(t, root)
			if cmd == "install" {
				root = rootID
			}
			put(t, d, "bin/docker", "#!/bin/sh\ntest \"$1 $2\" = 'buildx build' && echo built >> \"$BUILDS\"\n")
			t.Setenv("PATH", d+"/bin:"+os.Getenv("PATH"))
			t.Setenv("MARKER", d+"/marker")
			t.Setenv("BUILDS", d+"/images")
			for i, flag := range []string{"", "--no-host", "--host"} {
				args := []string{cmd, "--json", "--user", "1000:1000", "--tag", "test:dev", "--dest", d + "/dest"}
				if flag != "" {
					args = append(args, flag)
				}
				out := output(t, append(args, root)...)
				if out["image"] != "test:dev" || read(t, d+"/images") != strings.Repeat("built\n", i+1) {
					t.Fatal(out)
				}
				path, ok := out["root"]
				if flag == "--host" {
					if path != d+"/dest/"+rootID || read(t, d+"/marker") != "ran\n" {
						t.Fatal(out)
					}
				} else {
					if ok {
						t.Fatal(out)
					}
					for _, file := range []string{d + "/dest", d + "/marker"} {
						if _, err := os.Stat(file); !os.IsNotExist(err) {
							t.Fatalf("unexpected host write %s: %v", file, err)
						}
					}
				}
			}
		})
	}
}
