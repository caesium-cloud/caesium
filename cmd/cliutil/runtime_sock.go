package cliutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ConfigureContainerRuntimeEnv aligns the native CLI binary's Docker/Podman
// socket lookup with scripts/caesium-cli-wrapper.sh so local commands
// (`caesium dev`, `caesium test`, `caesium reproduce`, and
// `caesium job lint --check-images`) reach Docker Desktop, Colima, OrbStack,
// Podman, or a CAESIUM_SOCK override even when DOCKER_HOST is unset and
// /var/run/docker.sock does not exist.
func ConfigureContainerRuntimeEnv() {
	dockerHost, podmanURI := resolveContainerRuntimeEnv(os.Getenv, isUnixSocket, os.Getuid())
	if dockerHost != "" && strings.TrimSpace(os.Getenv("DOCKER_HOST")) == "" {
		_ = os.Setenv("DOCKER_HOST", dockerHost)
	}
	if podmanURI != "" && strings.TrimSpace(os.Getenv("CAESIUM_PODMAN_URI")) == "" {
		_ = os.Setenv("CAESIUM_PODMAN_URI", podmanURI)
	}
}

func resolveContainerRuntimeEnv(
	getenv func(string) string,
	isSocket func(string) bool,
	uid int,
) (dockerHost, podmanURI string) {
	existingDockerHost := strings.TrimSpace(getenv("DOCKER_HOST"))
	existingPodmanURI := strings.TrimSpace(getenv("CAESIUM_PODMAN_URI"))
	usePodman := strings.EqualFold(strings.TrimSpace(getenv("CAESIUM_PODMAN")), "true")

	if existingDockerHost != "" {
		if usePodman && existingPodmanURI == "" && strings.HasPrefix(existingDockerHost, "unix://") {
			return "", existingDockerHost
		}
		return "", ""
	}

	if sock := strings.TrimSpace(getenv("CAESIUM_SOCK")); sock != "" {
		uri := socketURI(sock)
		if usePodman && existingPodmanURI == "" {
			return uri, uri
		}
		return uri, ""
	}

	if usePodman {
		candidates := make([]string, 0, 2)
		if xdg := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); xdg != "" {
			candidates = append(candidates, filepath.Join(xdg, "podman", "podman.sock"))
		}
		if uid >= 0 {
			candidates = append(candidates, fmt.Sprintf("/run/user/%d/podman/podman.sock", uid))
		}
		for _, candidate := range candidates {
			if isSocket(candidate) {
				uri := "unix://" + candidate
				if existingPodmanURI == "" {
					return uri, uri
				}
				return uri, ""
			}
		}
		return "", ""
	}

	if home := strings.TrimSpace(getenv("HOME")); home != "" {
		candidates := []string{
			filepath.Join(home, ".docker", "run", "docker.sock"),
			filepath.Join(home, ".docker", "desktop", "docker.sock"),
			filepath.Join(home, ".colima", "default", "docker.sock"),
			filepath.Join(home, ".orbstack", "run", "docker.sock"),
		}
		for _, candidate := range candidates {
			if isSocket(candidate) {
				return "unix://" + candidate, ""
			}
		}
	}

	return "", ""
}

func socketURI(sock string) string {
	if strings.Contains(sock, "://") {
		return sock
	}
	return "unix://" + sock
}

func isUnixSocket(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}
