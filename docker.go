package main

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

//go:embed install-harness
var installer []byte

const imagePath = "/opt/plugin"

func dockerBuild(tmp, src, payload string, order []*node, tag, prefix, sum string, machine bool) (string, error) {
	root := order[0]
	if tag == "" {
		// The tag names the payload, so an existing image is reused.
		tag = prefix + strings.ToLower(root.Repo) + ":" + sum[:16]
		if exec.Command("docker", "image", "inspect", tag).Run() == nil {
			fmt.Fprintln(os.Stderr, "unchanged", tag)
			return tag, nil
		}
	}
	base := root.Docker.Base
	original := filepath.Join(src, "Dockerfile")
	b, e := os.ReadFile(original)
	file := filepath.Join(tmp, "Dockerfile")
	switch {
	case os.IsNotExist(e):
		if base == "" {
			base = "ubuntu:24.04"
		}
		if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$`).MatchString(base) {
			return "", fmt.Errorf("invalid docker.base")
		}
		b = []byte("FROM " + base)
	case e != nil:
		return "", e
	case base != "":
		return "", fmt.Errorf("ambiguous Dockerfile and docker.base")
	default:
		ignore, e := os.ReadFile(original + ".dockerignore")
		if e == nil {
			if e = os.WriteFile(file+".dockerignore", ignore, 0644); e != nil {
				return "", e
			}
		} else if !os.IsNotExist(e) {
			return "", e
		}
	}
	var body strings.Builder
	body.Write(b)
	body.WriteString("\n\n")
	parsed, e := parser.Parse(bytes.NewReader(b))
	if e != nil {
		return "", e
	}
	for _, instruction := range parsed.AST.Children {
		if strings.EqualFold(instruction.Value, "FROM") && instruction.Next != nil {
			as := instruction.Next.Next
			if as != nil && as.Next != nil && (strings.EqualFold(as.Next.Value, "apc_payload") || strings.EqualFold(as.Next.Value, "apc_installer")) {
				return "", fmt.Errorf("reserved build context name %s", as.Next.Value)
			}
		}
	}

	harnesses := root.Docker.Harnesses
	for _, name := range harnesses {
		switch name {
		case "pi", "claude", "codex":
		default:
			return "", fmt.Errorf("unsupported docker.harnesses entry %q", name)
		}
	}
	dir := filepath.Join(tmp, "installer")
	if e = os.Mkdir(dir, 0755); e != nil {
		return "", e
	}
	if e = os.WriteFile(filepath.Join(dir, "install-harness"), installer, 0755); e != nil {
		return "", e
	}

	// Build both passes with the same builder, contexts and platform selection.
	build := func(data []byte, name string) error {
		if err := os.WriteFile(file, data, 0644); err != nil {
			return err
		}
		cmd := exec.Command("docker", "buildx", "build", "--load", "--build-context", "apc_payload="+payload, "--build-context", "apc_installer="+dir, "-f", file, "-t", name, src)
		cmd.Stdout = os.Stdout
		if machine {
			cmd.Stdout = os.Stderr
		}
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	user, e := finalUser(build, b, "apc-probe:"+rand.Text())
	if e != nil {
		return "", fmt.Errorf("resolve final Docker user: %w", e)
	}
	body.WriteString("COPY --from=apc_installer --chmod=0755 /install-harness /opt/apc/bin/install-harness\n")
	if len(harnesses) > 0 {
		if user != "" {
			body.WriteString("USER 0:0\n")
		}
		argv := append([]string{"/bin/sh", "-ec", `
HOME=$(mktemp -d)
export HOME
trap 'rm -rf "$HOME"' EXIT
PATH="$PATH:/opt/apc/bin" install-harness "$@"
for name do command -v "$name" >/dev/null; done`, "install-harness"}, harnesses...)
		line, err := json.Marshal(argv)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&body, "RUN %s\n", line)
		if user != "" {
			fmt.Fprintf(&body, "USER %s\n", user)
		}
	}
	owner := ""
	if user != "" {
		owner = "--chown=" + user + " "
	}
	fmt.Fprintf(&body, "COPY --from=apc_payload %s/ %s/\n", owner, imagePath)
	if e = setupSteps(order, func(n *node, line string) error {
		prefix := "cd " + imagePath + "\nexport APC_PLUGIN_ROOT=" + imagePath + "\n"
		if n != nil {
			prefix = "cd " + imagePath + "/repos/" + n.Repo + "\nexport APC_PLUGIN_ROOT=" + imagePath + " PATH=" + imagePath + "/bin:$PATH\n"
		}
		argv, err := json.Marshal([]string{"/bin/sh", "-ec", prefix + line})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(&body, "RUN %s\n", argv)
		return err
	}); e != nil {
		return "", e
	}
	fmt.Fprintf(&body, "LABEL org.lumiqot.agent-plugin.root=%s\n", imagePath)
	if e = build([]byte(body.String()), tag); e != nil {
		return "", e
	}
	return tag, nil
}

// Inspect the resolved stage, including inherited USER, ARG expansion and ONBUILD.
// Extend the original Dockerfile so a new FROM cannot trigger ONBUILD again.
func finalUser(build func([]byte, string) error, original []byte, probe string) (string, error) {
	if err := build(original, probe); err != nil {
		return "", err
	}
	defer func() {
		if err := exec.Command("docker", "image", "rm", "--no-prune", probe).Run(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: removing %s: %v\n", probe, err)
		}
	}()
	cmd := exec.Command("docker", "image", "inspect", "--format", "{{json .Config}}", probe)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return configUser(out)
}

func configUser(out []byte) (string, error) {
	var config struct{ User string }
	if err := json.Unmarshal(out, &config); err != nil {
		return "", err
	}
	// Never interpolate arbitrary image metadata into Dockerfile instructions.
	if config.User != "" && !regexp.MustCompile(`^[a-zA-Z0-9_.-]+(:[a-zA-Z0-9_.-]+)?$`).MatchString(config.User) {
		return "", fmt.Errorf("unsupported Docker USER %q", config.User)
	}
	return config.User, nil
}
