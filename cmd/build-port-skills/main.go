package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

type target struct {
	goos     string
	goarch   string
	filename string
}

func main() {
	repoRoot, err := os.Getwd()
	must(err)

	scriptDir := filepath.Join(repoRoot, "scripts", "port-skills")
	matrixBinDir := filepath.Join(scriptDir, "bin")
	cursorBinDir := filepath.Join(repoRoot, ".cursor", "bin")
	claudeBinDir := filepath.Join(repoRoot, ".claude", "bin")

	hostTarget := targetFor(runtime.GOOS, runtime.GOARCH)
	targets := uniqueTargets([]target{
		targetFor("darwin", "arm64"),
		targetFor("darwin", "amd64"),
		targetFor("linux", "amd64"),
		targetFor("windows", "amd64"),
		hostTarget,
	})

	must(os.MkdirAll(matrixBinDir, 0o755))
	must(os.MkdirAll(cursorBinDir, 0o755))
	must(os.MkdirAll(claudeBinDir, 0o755))

	must(removeGeneratedArtifacts(matrixBinDir))
	must(removeGeneratedArtifacts(cursorBinDir))
	must(removeGeneratedArtifacts(claudeBinDir))

	run(scriptDir, "go", "test", ".")

	for _, current := range targets {
		output := filepath.Join(matrixBinDir, current.filename)
		fmt.Printf("Building Port skills executable for %s/%s\n", current.goos, current.goarch)
		build(scriptDir, current, output)

		if current.goos == hostTarget.goos && current.goarch == hostTarget.goarch {
			copyHostAliases(output, cursorBinDir, claudeBinDir, hostTarget)
		}
	}
}

func targetFor(goos, goarch string) target {
	if goos == "windows" {
		return target{
			goos:     goos,
			goarch:   goarch,
			filename: fmt.Sprintf("port-skills-hook-win32-%s.exe", goarch),
		}
	}

	return target{
		goos:     goos,
		goarch:   goarch,
		filename: fmt.Sprintf("port-skills-hook-%s-%s", goos, goarch),
	}
}

func uniqueTargets(values []target) []target {
	seen := map[string]struct{}{}
	result := make([]target, 0, len(values))
	for _, value := range values {
		key := value.goos + "/" + value.goarch
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, value)
	}
	return result
}

func removeGeneratedArtifacts(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "port-skills-hook") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}

	return nil
}

func build(scriptDir string, current target, output string) {
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", output, ".")
	cmd.Dir = scriptDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS="+current.goos,
		"GOARCH="+current.goarch,
	)
	must(cmd.Run())
}

func copyHostAliases(output, cursorBinDir, claudeBinDir string, host target) {
	aliasNames := []string{"port-skills-hook"}
	if host.goos == "windows" {
		aliasNames = append(aliasNames, "port-skills-hook.exe")
	}

	for _, dir := range []string{cursorBinDir, claudeBinDir} {
		for _, aliasName := range aliasNames {
			destination := filepath.Join(dir, aliasName)
			copyFile(output, destination)
			if host.goos != "windows" {
				must(os.Chmod(destination, fs.FileMode(0o755)))
			}
		}
	}
}

func copyFile(source, destination string) {
	input, err := os.ReadFile(source)
	must(err)
	mode := fs.FileMode(0o755)
	if strings.HasSuffix(destination, ".exe") {
		mode = 0o644
	}
	must(os.WriteFile(destination, input, mode))
}

func run(dir string, name string, args ...string) {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	must(cmd.Run())
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
