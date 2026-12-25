package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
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

// setupHome is HOME during setup with --user. The runtime may replace the home
// directory, so tools that setup installs there must stay with the plugin.
const setupHome = imagePath + "/.home"

type imageOptions struct{ tag, base, user string }

var (
	imageRef  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$`)
	imageUser = regexp.MustCompile(`^[0-9]+:[0-9]+$`)
)

func (o imageOptions) validate() error {
	if o.base != "" && !imageRef.MatchString(o.base) {
		return fmt.Errorf("invalid --base")
	}
	if o.user != "" && !imageUser.MatchString(o.user) {
		return fmt.Errorf("--user must be a numeric UID:GID")
	}
	return nil
}

// ownsImage reports whether the plugin declares the image it needs. dir is the
// source directory of the root.
func (n *node) ownsImage(dir string) (bool, error) {
	if n.Docker.Base != "" {
		return true, nil
	}
	_, e := os.Stat(filepath.Join(dir, "Dockerfile"))
	if os.IsNotExist(e) {
		return false, nil
	}
	return e == nil, e
}

// imageID resolves a base image, pulling it when it is not available locally.
func imageID(ref string) (string, error) {
	inspect := func() (string, error) {
		out, e := exec.Command("docker", "image", "inspect", "--format", "{{.Id}}", ref).Output()
		return strings.TrimSpace(string(out)), e
	}
	if id, e := inspect(); e == nil {
		return id, nil
	}
	pull := exec.Command("docker", "pull", "--quiet", ref)
	pull.Stdout, pull.Stderr = os.Stderr, os.Stderr
	if e := pull.Run(); e != nil {
		return "", fmt.Errorf("base image %s: %w", ref, e)
	}
	id, e := inspect()
	if e != nil {
		return "", fmt.Errorf("base image %s: %w", ref, e)
	}
	return id, nil
}

func dockerBuild(tmp, src, payload string, order []*node, opt imageOptions, prefix, sum, meta string, machine bool) (string, error) {
	root := order[0]
	tag := opt.tag
	base := root.Docker.Base
	if base == "" {
		base = opt.base
	}
	original := filepath.Join(src, "Dockerfile")
	b, e := os.ReadFile(original)
	switch {
	case os.IsNotExist(e):
		if base == "" {
			base = "ubuntu:24.04"
		}
		if !imageRef.MatchString(base) {
			return "", fmt.Errorf("invalid docker.base")
		}
	case e != nil:
		return "", e
	case base != "":
		return "", fmt.Errorf("ambiguous Dockerfile and docker.base")
	}
	if tag == "" {
		// The tag names every input Composer knows, so an existing image is
		// reused. Base images of a Dockerfile are not tracked.
		id := ""
		if base != "" {
			if id, e = imageID(base); e != nil {
				return "", e
			}
		}
		inputs := sha256.Sum256(fmt.Appendf(nil, "apc-image-v3\x00%s\x00%s\x00%s\x00%s", sum, id, opt.user, meta))
		tag = fmt.Sprintf("%s%s:%x", prefix, strings.ToLower(root.Repo), inputs[:8])
		if exec.Command("docker", "image", "inspect", tag).Run() == nil {
			fmt.Fprintln(os.Stderr, "unchanged", tag)
			return tag, nil
		}
	}
	file := filepath.Join(tmp, "Dockerfile")
	if base != "" {
		b = []byte("FROM " + base)
	} else {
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
	build := func(data []byte, name string, labels ...string) error {
		if err := os.WriteFile(file, data, 0644); err != nil {
			return err
		}
		args := []string{"buildx", "build", "--load", "--build-context", "apc_payload=" + payload, "--build-context", "apc_installer=" + dir, "-f", file, "-t", name}
		for _, label := range labels {
			// A command-line label needs no Dockerfile quoting.
			args = append(args, "--label", label)
		}
		cmd := exec.Command("docker", append(args, src)...)
		cmd.Stdout = os.Stdout
		if machine {
			cmd.Stdout = os.Stderr
		}
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	user := opt.user
	if user == "" {
		if user, e = finalUser(func(data []byte, name string) error { return build(data, name) }, b, "apc-probe:"+rand.Text()); e != nil {
			return "", fmt.Errorf("resolve final Docker user: %w", e)
		}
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
	} else if opt.user != "" {
		fmt.Fprintf(&body, "USER %s\n", user)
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
			if opt.user != "" {
				prefix += "export HOME=" + setupHome + "\nmkdir -p \"$HOME\"\n"
			}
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
	fmt.Fprintf(&body, "ENV PATH=%s/bin:$PATH\n", imagePath)
	fmt.Fprintf(&body, "LABEL org.lumiqot.agent-plugin.root=%s\n", imagePath)
	if e = build([]byte(body.String()), tag, metadataLabel+"="+meta); e != nil {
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
