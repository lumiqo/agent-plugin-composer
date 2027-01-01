package main

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func listOutput(t *testing.T, args ...string) string {
	t.Helper()
	f, e := os.CreateTemp(t.TempDir(), "stdout")
	must(t, e)
	old := os.Stdout
	os.Stdout = f
	e = run(append([]string{"list"}, args...))
	os.Stdout = old
	must(t, f.Close())
	must(t, e)
	return read(t, f.Name())
}

func checkListed(t *testing.T, tag, id string) {
	t.Helper()
	var rows []listing
	must(t, json.Unmarshal([]byte(listOutput(t, "--json")), &rows))
	for _, r := range rows {
		if r.Image == tag && r.Identity == id && r.ID != "" {
			return
		}
	}
	t.Fatalf("missing %s for %s", tag, id)
}

func TestListImages(t *testing.T) {
	d := fixture(t)
	t.Setenv("PATH", d+"/bin")
	put(t, d, "bin/docker", `#!/bin/sh
case "$*" in
 "image ls --no-trunc --format {{.ID}} {{.Repository}}:{{.Tag}}") /bin/cat "`+d+`/ls" ;;
 "image inspect "*) echo "$*" >> "`+d+`/inspect.log"; /bin/cat <<'END'
[
 {"Id":"sha256:1234567890abcdef","RepoTags":["other:tag","custom:two"],"Created":"2026-01-02T00:00:00Z","Size":12345,"Config":{"Labels":{"org.lumiqot.agent-plugin.metadata":"{\"identity\":\"example.org/org/x\",\"commit\":\"abcdefghijklmnop\",\"skills\":[\"review\"],\"mounts\":[\".cache/x\"],\"mcpServers\":{\"x\":{}}}"}}},
 {"Id":"b","RepoTags":["apc/old:v1","ignored:latest","apc-local/old:v1"]},
 {"Id":"c","RepoTags":["older:tag"],"Created":"2026-01-01T00:00:00Z","Config":{"Labels":{"org.lumiqot.agent-plugin.metadata":"{\"identity\":\"example.org/org/x\"}"}}}
]
END
 ;;
 *) exit 1 ;;
esac
`)
	const first = `b apc/old:v1
sha256:1234567890abcdef other:tag
c older:tag
b ignored:latest
sha256:1234567890abcdef custom:two
b apc-local/old:v1
`
	put(t, d, "ls", first)
	var rows []listing
	must(t, json.Unmarshal([]byte(listOutput(t, "--json")), &rows))
	if len(rows) != 5 || !rows[0].Missing || !rows[1].Missing || rows[2].Image != "custom:two" || rows[3].Image != "other:tag" || rows[4].Image != "older:tag" {
		t.Fatal(rows)
	}
	r := rows[2]
	if r.ID != "sha256:1234567890abcdef" || *r.Size != 12345 || r.Commit != "abcdefghijklmnop" || string(r.Skills) != `["review"]` || string(r.MCPServers) != `{"x":{}}` {
		t.Fatal(r)
	}
	put(t, d, "data/apc/plugins/"+rootID+"/"+installMarker, "hash")
	must(t, json.Unmarshal([]byte(listOutput(t, "--host", "--json")), &rows))
	if len(rows) != 6 || rows[2].Root != d+"/data/apc/plugins/"+rootID || rows[3].Image != "custom:two" {
		t.Fatal(rows)
	}
	table := listOutput(t)
	for _, want := range []string{"(no metadata)", "1234567890ab", "abcdefghijkl", ".cache/x", "2026-01-02", "12345"} {
		if !strings.Contains(table, want) {
			t.Fatal(table)
		}
	}
	if strings.Contains(table, "abcdefghijklmnop") || strings.Contains(table, "ignored:latest") {
		t.Fatal(table)
	}
	const inspected = "image inspect b c sha256:1234567890abcdef\n"
	if got := read(t, d+"/inspect.log"); got != inspected {
		t.Fatal("known images were inspected again:", got)
	}
	// Removed images and moved tags show at once, still without inspecting.
	put(t, d, "ls", "sha256:1234567890abcdef moved:tag\nc older:<none>\n")
	must(t, json.Unmarshal([]byte(listOutput(t, "--json")), &rows))
	if len(rows) != 2 || rows[0].Image != "moved:tag" || rows[1].Image != "<none>" || read(t, d+"/inspect.log") != inspected {
		t.Fatal(rows)
	}
	// An unusable cache is rebuilt.
	put(t, d, "ls", first)
	put(t, d, "cache/apc/images-v1.json", "{broken")
	must(t, json.Unmarshal([]byte(listOutput(t, "--json")), &rows))
	if len(rows) != 5 || read(t, d+"/inspect.log") != inspected+inspected {
		t.Fatal(rows)
	}
}

func TestListHost(t *testing.T) {
	d := fixture(t)
	t.Setenv("PATH", d+"/bin")
	put(t, d, "bin/docker", "#!/bin/sh\nexit 0\n")
	if got := listOutput(t, "--json"); got != "[]\n" {
		t.Fatal(got)
	}
	put(t, d, "bin/docker", "#!/bin/sh\nexit 1\n")
	if e := run([]string{"list"}); e == nil || !strings.Contains(e.Error(), "docker") {
		t.Fatal(e)
	}
	for _, dir := range []string{"data/apc/builds", "data/apc/plugins", "data/apc/dev", "extra"} {
		put(t, d, dir+"/"+rootID+"@0123456789abcdef/"+installMarker, "hash")
	}
	put(t, d, "extra/example.org/org/unmanaged/file", "")
	put(t, d, "extra/example.org/org/a/"+installMarker, "hash")
	var rows []listing
	must(t, json.Unmarshal([]byte(listOutput(t, "--host", "--dest", d+"/extra", "--json")), &rows))
	if len(rows) != 5 || rows[0].Root != d+"/extra/example.org/org/a" {
		t.Fatal(rows)
	}
	for _, r := range rows[1:] {
		if r.Identity != rootID || !strings.HasSuffix(r.Root, "@0123456789abcdef") {
			t.Fatal(r)
		}
	}
}

func TestListHostRootInfo(t *testing.T) {
	d := fixture(t)
	t.Setenv("PATH", d+"/bin")
	put(t, d, "bin/docker", "#!/bin/sh\nexit 0\n")
	base := "data/apc/plugins/" + rootID
	put(t, d, base+"/"+installMarker, "hash")
	put(t, d, base+"/plugin.json", `{"name":"demo","description":"A demo","version":"1.2.3"}`)
	put(t, d, base+"/.lumiqo/apc.yaml", "version: 1\nharnesses: [codex, claude]\n")
	put(t, d, base+"/.lumiqo/apc.lock", `{"version":1,"input":"x","order":[{"repo":"`+rootID+`","ref":"v1.0.0"}]}`)
	put(t, d, base+"/repos/"+rootID+"/f", "")
	var rows []listing
	must(t, json.Unmarshal([]byte(listOutput(t, "--host", "--json")), &rows))
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	r := rows[0]
	if r.Name != "demo" || r.Description != "A demo" || r.Version != "1.2.3" || r.Ref != "v1.0.0" || !slices.Equal(r.Harnesses, []string{"codex", "claude"}) {
		t.Fatal(r)
	}
}
