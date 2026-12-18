package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/moby/buildkit/frontend/dockerfile/parser"
)

const imagePath = "/opt/plugin"

func dockerBuild(tmp, src, payload string, order []*node, tag, sum string) error {
	root := order[0]
	base := root.Docker.Base
	original := filepath.Join(src, "Dockerfile")
	b, e := os.ReadFile(original)
	file := filepath.Join(tmp, "Dockerfile")
	switch {
	case os.IsNotExist(e):
		if base == "" {
			return fmt.Errorf("local-only plugin: build needs Dockerfile or docker.base")
		}
		if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/@-]*$`).MatchString(base) {
			return fmt.Errorf("invalid docker.base")
		}
		b = []byte("FROM " + base)
	case e != nil:
		return e
	case base != "":
		return fmt.Errorf("ambiguous Dockerfile and docker.base")
	default:
		ignore, e := os.ReadFile(original + ".dockerignore")
		if e == nil {
			if e = os.WriteFile(file+".dockerignore", ignore, 0644); e != nil {
				return e
			}
		} else if !os.IsNotExist(e) {
			return e
		}
	}
	var body strings.Builder
	body.Write(b)
	body.WriteString("\n\n")
	// Keep USER and WORKDIR intact. Give a declared final-stage user ownership.
	parsed, e := parser.Parse(bytes.NewReader(b))
	if e != nil {
		return e
	}
	users := map[string]string{}
	stage, user := "", ""
	for _, instruction := range parsed.AST.Children {
		switch strings.ToUpper(instruction.Value) {
		case "FROM":
			if instruction.Next == nil {
				return fmt.Errorf("missing FROM image")
			}
			if stage != "" {
				users[stage] = user
			}
			user = users[strings.ToLower(instruction.Next.Value)]
			stage = ""
			if as := instruction.Next.Next; as != nil && as.Next != nil {
				stage = strings.ToLower(as.Next.Value)
				if stage == "apc_payload" {
					return fmt.Errorf("reserved build context name apc_payload")
				}
			}
		case "USER":
			if instruction.Next == nil {
				return fmt.Errorf("missing USER value")
			}
			user = instruction.Next.Value
		}
	}
	owner := ""
	if user != "" {
		owner = "--chown=" + user + " "
	}
	fmt.Fprintf(&body, "COPY --from=apc_payload %s/ %s/\n", owner, imagePath)
	if e = setupSteps(order, func(repo, line string) error {
		prefix := "cd " + imagePath + "\n"
		if repo != "" {
			prefix = "cd " + imagePath + "/repos/" + repo + "\nexport PATH=" + imagePath + "/bin:$PATH\n"
		}
		argv, err := json.Marshal([]string{"/bin/sh", "-ec", prefix + line})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(&body, "RUN %s\n", argv)
		return err
	}); e != nil {
		return e
	}
	fmt.Fprintf(&body, "LABEL org.lumiqot.agent-plugin.root=%s\n", imagePath)
	if e = os.WriteFile(file, []byte(body.String()), 0644); e != nil {
		return e
	}
	if tag == "" {
		tag = "apc/" + strings.ToLower(root.Repo) + ":" + sum[:16]
	}
	cmd := exec.Command("docker", "buildx", "build", "--load", "--build-context", "apc_payload="+payload, "-f", file, "-t", tag, src)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if e = cmd.Run(); e != nil {
		return e
	}
	fmt.Println(tag)
	return nil
}
