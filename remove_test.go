package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func removeOutput(t *testing.T, args ...string) (string, error) {
	t.Helper()
	f, e := os.CreateTemp(t.TempDir(), "stdout")
	must(t, e)
	old := os.Stdout
	os.Stdout = f
	e = run(append([]string{"remove"}, args...))
	os.Stdout = old
	must(t, f.Close())
	return read(t, f.Name()), e
}

func fakeDocker(t *testing.T) string {
	d := fixture(t)
	t.Setenv("PATH", d+"/bin:/usr/bin:/bin")
	put(t, d, "bin/docker", `#!/bin/sh
case "$*" in
 "image ls --no-trunc --format {{.ID}} {{.Repository}}:{{.Tag}}") /bin/cat <<'END'
sha256:aaaa1111 apc/example.org/org/x:new
sha256:bbbb2222 apc/example.org/org/x:old
sha256:bbbb2222 mine:tag
sha256:cccc3333 other:tag
sha256:dddd4444 <none>:<none>
END
 ;;
 "image inspect "*) /bin/cat <<'END'
[
 {"Id":"sha256:aaaa1111","RepoTags":["apc/example.org/org/x:new"],"Created":"2026-01-03T00:00:00Z","Size":1,"Config":{"Labels":{"org.lumiqot.agent-plugin.metadata":"{\"identity\":\"example.org/org/x\"}"}}},
 {"Id":"sha256:bbbb2222","RepoTags":["apc/example.org/org/x:old","mine:tag"],"Created":"2026-01-01T00:00:00Z","Size":1,"Config":{"Labels":{"org.lumiqot.agent-plugin.metadata":"{\"identity\":\"example.org/org/x\"}"}}},
 {"Id":"sha256:cccc3333","RepoTags":["other:tag"],"Created":"2026-01-01T00:00:00Z","Size":1},
 {"Id":"sha256:dddd4444","RepoTags":[],"Created":"2026-01-02T00:00:00Z","Size":1,"Config":{"Labels":{"org.lumiqot.agent-plugin.metadata":"{\"identity\":\"example.org/org/x\"}"}}}
]
END
 ;;
 "image rm busy:tag") echo "conflict: in use" >&2; exit 1 ;;
 "image rm "*) echo "$*" >> "`+d+`/rm.log" ;;
 *) exit 1 ;;
esac
`)
	return d
}

func TestRemoveImages(t *testing.T) {
	d := fakeDocker(t)
	out, e := removeOutput(t, "--dry-run", "--json", "--keep-latest", "example.org/org/x")
	must(t, e)
	var rows []map[string]string
	must(t, json.Unmarshal([]byte(out), &rows))
	if len(rows) != 3 || rows[0]["id"] != "sha256:dddd4444" || rows[1]["image"] != "apc/example.org/org/x:old" || rows[2]["image"] != "mine:tag" {
		t.Fatal(rows)
	}
	if _, e := os.Stat(d + "/rm.log"); e == nil {
		t.Fatal("dry run removed")
	}
	_, e = removeOutput(t, "--keep-latest", "example.org/org/x")
	must(t, e)
	if got := read(t, d+"/rm.log"); got != "image rm sha256:dddd4444\nimage rm apc/example.org/org/x:old\nimage rm mine:tag\n" {
		t.Fatal(got)
	}
	os.Remove(d + "/rm.log")
	out, e = removeOutput(t, "apc/example.org/org/x:old")
	must(t, e)
	if out != "removed apc/example.org/org/x:old\n" || read(t, d+"/rm.log") != "image rm apc/example.org/org/x:old\n" {
		t.Fatal(out)
	}
	for _, bad := range []string{"other:tag", "cccc", "nothing:here", "example.org/org/none"} {
		if _, e := removeOutput(t, bad); e == nil {
			t.Fatal("expected error for", bad)
		}
	}
	if _, e := removeOutput(t, "--keep-latest", "aaaa"); e == nil {
		t.Fatal("keep-latest needs identity")
	}
	if _, e := removeOutput(t, "--build", "aaaa"); e == nil {
		t.Fatal("--build needs --host")
	}
}

func TestRemoveImageInUse(t *testing.T) {
	d := fakeDocker(t)
	put(t, d, "bin/docker", strings.Replace(read(t, d+"/bin/docker"), "sha256:aaaa1111 apc/example.org/org/x:new", "sha256:aaaa1111 busy:tag", 1))
	// busy:tag is not apc-managed by name but carries the label, so it is removable.
	_, e := removeOutput(t, "busy:tag")
	if e == nil || !strings.Contains(e.Error(), "docker image rm busy:tag") {
		t.Fatal(e)
	}
}

func TestRemoveHost(t *testing.T) {
	d := fixture(t)
	data := d + "/data/apc"
	for _, p := range []string{"plugins/example.org/org/x", "plugins/example.org/org/x@0123456789abcdef", "plugins/example.org/org/x@fedcba9876543210", "plugins/example.org/org/y", "builds/example.org/org/x"} {
		put(t, data, p+"/.lumiqo/installed", "sum")
		put(t, data, p+"/file", "x")
	}
	put(t, data, "plugins/example.org/org/z/file", "unmanaged")
	put(t, data, "links/example.org/org/x/.lumiqo/installed", "link")
	must(t, os.Chtimes(data+"/plugins/example.org/org/x/.lumiqo/installed", timeAt(0), timeAt(0)))
	must(t, os.Chtimes(data+"/plugins/example.org/org/x@0123456789abcdef/.lumiqo/installed", timeAt(2), timeAt(2)))
	must(t, os.Chtimes(data+"/plugins/example.org/org/x@fedcba9876543210/.lumiqo/installed", timeAt(1), timeAt(1)))

	out, e := removeOutput(t, "--host", "--dry-run", "--json", "example.org/org/x")
	must(t, e)
	var rows []map[string]string
	must(t, json.Unmarshal([]byte(out), &rows))
	if len(rows) != 3 || rows[0]["root"] != data+"/plugins/example.org/org/x" {
		t.Fatal(rows)
	}
	if _, e := os.Stat(data + "/plugins/example.org/org/x/file"); e != nil {
		t.Fatal("dry run removed")
	}
	_, e = removeOutput(t, "--host", "--keep-latest", "example.org/org/x")
	must(t, e)
	for p, want := range map[string]bool{
		"plugins/example.org/org/x":                  false,
		"plugins/example.org/org/x@0123456789abcdef": true,
		"plugins/example.org/org/x@fedcba9876543210": false,
		"plugins/example.org/org/y":                  true,
		"builds/example.org/org/x":                   true,
		"links/example.org/org/x/.lumiqo/installed":  true,
		"plugins/example.org/org/z/file":             true,
	} {
		if _, e := os.Stat(filepath.Join(data, p)); (e == nil) != want {
			t.Fatal(p, e)
		}
	}
	_, e = removeOutput(t, "--host", "example.org/org/x@0123456789abcdef")
	must(t, e)
	if _, e := os.Stat(data + "/plugins/example.org/org/x@0123456789abcdef"); e == nil {
		t.Fatal("versioned root stayed")
	}
	_, e = removeOutput(t, "--host", "--build", "example.org/org/x")
	must(t, e)
	if _, e := os.Stat(data + "/builds"); e != nil {
		t.Fatal("base removed")
	}
	if _, e := os.Stat(data + "/builds/example.org"); e == nil {
		t.Fatal("empty parents stayed")
	}
	for _, bad := range []string{"example.org/org/z", "example.org/org/x", "example.org/org/x@0123456789abcdef"} {
		if _, e := removeOutput(t, "--host", bad); e == nil {
			t.Fatal("expected error for", bad)
		}
	}
	_, e = removeOutput(t, "--host", "--dest", d+"/elsewhere", "example.org/org/y")
	if e == nil {
		t.Fatal("dest has no installation")
	}
}

func timeAt(n int) time.Time { return time.Unix(1700000000+int64(n)*1000, 0) }

func TestRemoveDocker(t *testing.T) {
	if os.Getenv("APC_DOCKER_TEST") == "" {
		t.Skip("set APC_DOCKER_TEST=1 for live builds")
	}
	d := fixture(t)
	put(t, d, "ctx/Dockerfile", "FROM scratch\nLABEL "+metadataLabel+"='{\"identity\":\"example.org/org/rm\"}'\nCOPY f /f\n")
	put(t, d, "ctx/f", t.Name()+d)
	tag := "apc-local/example.org/org/rm:test"
	out, e := exec.Command("docker", "build", "-q", "-t", tag, d+"/ctx").CombinedOutput()
	if e != nil {
		t.Fatal(string(out), e)
	}
	t.Cleanup(func() { exec.Command("docker", "image", "rm", "-f", tag).Run() })
	if _, e := removeOutput(t, "--dry-run", tag); e != nil {
		t.Fatal(e)
	}
	if exec.Command("docker", "image", "inspect", tag).Run() != nil {
		t.Fatal("dry run removed the image")
	}
	_, e = removeOutput(t, "example.org/org/rm")
	must(t, e)
	if exec.Command("docker", "image", "inspect", tag).Run() == nil {
		t.Fatal("image stayed")
	}
	if _, e := removeOutput(t, tag); e == nil {
		t.Fatal("expected missing target error")
	}
	// An image without the label is refused.
	other := "apc-local/example.org/org/plain:test"
	put(t, d, "ctx2/Dockerfile", "FROM scratch\nCOPY f /f\n")
	put(t, d, "ctx2/f", d)
	if out, e := exec.Command("docker", "build", "-q", "-t", other, d+"/ctx2").CombinedOutput(); e != nil {
		t.Fatal(string(out), e)
	}
	t.Cleanup(func() { exec.Command("docker", "image", "rm", "-f", other).Run() })
	if _, e := removeOutput(t, other); e == nil {
		t.Fatal("unlabeled image removed")
	}
}
