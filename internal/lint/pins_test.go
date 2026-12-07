package lint

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestToolchainPinsMatch(t *testing.T) {
	root := moduleRoot(t)
	goMod := mustRead(t, filepath.Join(root, "go.mod"))
	dockerfile := mustRead(t, filepath.Join(root, "Dockerfile"))
	pins := map[string]string{
		"ci":         mustRead(t, filepath.Join(root, ".github/workflows/ci.yml")),
		"release":    mustRead(t, filepath.Join(root, ".github/workflows/release.yml")),
		"dockerfile": mustRead(t, filepath.Join(root, "capture/Dockerfile")),
		"setup":      mustRead(t, filepath.Join(root, ".agents/setup")),
	}
	if err := compareToolchainPins(goMod, dockerfile, pins); err != nil {
		t.Fatal(err)
	}
}

// A drifted Go image or a single stale Node pin is the miss c195239 and the
// Go toolchain bumps had to avoid by editing every copy together.
func TestToolchainPinMismatchIsReported(t *testing.T) {
	err := compareToolchainPins(
		"go 1.27.4\n",
		"FROM golang:1.27.3-trixie AS build\n",
		map[string]string{
			"ci":         "node-version: 24.22.3\n",
			"release":    "node-version: 24.22.1\n",
			"dockerfile": "ARG NODE_IMAGE=node:24.22.3-trixie-slim\n",
			"setup":      "node_version=\"24.22.3\"\n",
		},
	)
	if err == nil {
		t.Fatal("drifted Go image and Node pin were accepted")
	}
	text := err.Error()
	if !strings.Contains(text, "golang:1.27.4") || !strings.Contains(text, "24.22.1") {
		t.Fatalf("error should name the Go image and the stale Node pin: %v", err)
	}
}

func compareToolchainPins(goMod, dockerfile string, nodeSources map[string]string) error {
	var problems []string
	goVersion := goVersion(goMod)
	if goVersion == "" {
		problems = append(problems, "go.mod has no go version line. Set it, then use that version in the Dockerfile image tag.")
	} else if wantImage := "golang:" + goVersion; !strings.Contains(dockerfile, wantImage) {
		problems = append(problems, "Dockerfile must use "+wantImage+" so the container matches go.mod. Update the image tag with the go line.")
	}
	found := map[string]string{}
	for _, name := range []string{"ci", "release", "dockerfile", "setup"} {
		version, err := nodePin(name, nodeSources[name])
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		found[name] = version
	}
	if canonical, ok := found["ci"]; ok {
		var drifted []string
		for _, name := range []string{"release", "dockerfile", "setup"} {
			if version, ok := found[name]; ok && version != canonical {
				drifted = append(drifted, name+"="+version)
			}
		}
		if len(drifted) > 0 {
			problems = append(problems, "Node pin mismatch: CI has "+canonical+", "+strings.Join(drifted, ", ")+". Update CI, the release workflow, capture/Dockerfile, and .agents/setup together.")
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return pinError(strings.Join(problems, "\n"))
}

func goVersion(goMod string) string {
	for _, line := range strings.Split(goMod, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "go" {
			return fields[1]
		}
	}
	return ""
}

var nodePatterns = map[string]*regexp.Regexp{
	"ci":         regexp.MustCompile(`(?m)node-version:\s*["']?(\d+\.\d+\.\d+)["']?`),
	"release":    regexp.MustCompile(`(?m)node-version:\s*["']?(\d+\.\d+\.\d+)["']?`),
	"dockerfile": regexp.MustCompile(`node:(\d+\.\d+\.\d+)`),
	"setup":      regexp.MustCompile(`node_version="(\d+\.\d+\.\d+)"`),
}

func nodePin(name, src string) (string, error) {
	pattern := nodePatterns[name]
	matches := pattern.FindAllStringSubmatch(src, -1)
	if len(matches) == 0 {
		return "", pinError(name + " has no Node pin. Set the same version in CI, the release workflow, capture/Dockerfile, and .agents/setup.")
	}
	version := matches[0][1]
	for _, match := range matches[1:] {
		if match[1] != version {
			return "", pinError(name + " pins both Node " + version + " and " + match[1] + ". Keep one version.")
		}
	}
	return version, nil
}

type pinError string

func (e pinError) Error() string { return string(e) }

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
