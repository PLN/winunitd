// Command build creates pinned, path-trimmed binaries and a public-safe manifest.
package main

import (
	"bytes"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/PLN/winunitd/internal/version"
	"github.com/PLN/winunitd/internal/winres"
)

type artifact struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

type manifest struct {
	Version   string     `json:"version"`
	Schema    int        `json:"schema"`
	Commit    string     `json:"commit"`
	Dirty     bool       `json:"dirty"`
	Go        string     `json:"go"`
	GOOS      string     `json:"goos"`
	GOARCH    string     `json:"goarch"`
	CGO       bool       `json:"cgo"`
	GoModHash string     `json:"go_mod_sha256"`
	GoSumHash string     `json:"go_sum_sha256"`
	Artifacts []artifact `json:"artifacts"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "build:", err)
		os.Exit(1)
	}
}

func run() error {
	out := flag.String("out", "dist", "output directory")
	goos := flag.String("goos", "windows", "target OS")
	arch := flag.String("goarch", "amd64", "target architecture")
	releaseVersion := flag.String("version", version.Version, "binary release version")
	flag.Parse()
	if !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?$`).MatchString(*releaseVersion) {
		return fmt.Errorf("invalid release version")
	}
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected arguments")
	}
	pin, err := os.ReadFile(".go-version")
	if err != nil {
		return fmt.Errorf("run from the repository root: %w", err)
	}
	want := "go" + strings.TrimSpace(string(pin))
	if runtime.Version() != want {
		return fmt.Errorf("requires %s, running %s; set GOTOOLCHAIN=%s", want, runtime.Version(), want)
	}
	goexe, err := pinnedGo(want, queryGoEnvironment)
	if err != nil {
		return err
	}
	commit, err := commandOutput("git", "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	status, err := commandOutput("git", "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return err
	}
	modHash, err := hashFile("go.mod")
	if err != nil {
		return err
	}
	sumHash, err := hashFile("go.sum")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return err
	}
	// Never leave a stale manifest looking like a successful new build.
	manifestPath := filepath.Join(*out, "build-manifest.json")
	if err := os.Remove(manifestPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	m := manifest{Schema: 2, Version: *releaseVersion, Commit: commit, Dirty: status != "", Go: want,
		GOOS: *goos, GOARCH: *arch, GoModHash: modHash, GoSumHash: sumHash}
	names := []string{"winunitd", "winunitd-helper", "winctl", "winunit-notify"}
	args := []string{"build", "-trimpath", "-buildvcs=true", "-ldflags", "-X github.com/PLN/winunitd/internal/version.Version=" + *releaseVersion, "-o", *out}
	for _, name := range names {
		args = append(args, "./cmd/"+name)
	}
	cmd := exec.Command(goexe, args...)
	cmd.Env = buildEnv(os.Environ(), *goos, *arch)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("executables: %w", err)
	}
	for _, name := range names {
		file := name
		if *goos == "windows" {
			file += ".exe"
		}
		path := filepath.Join(*out, file)
		if err := checkEmbeddedRevision(path, commit); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if *goos == "windows" {
			if err := winres.Stamp(path, executableInfo(name, *releaseVersion)); err != nil {
				return fmt.Errorf("%s version resource: %w", name, err)
			}
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		m.Artifacts = append(m.Artifacts, artifact{Name: file, SHA256: digest(data), Size: len(data)})
	}

	notice, err := notices(goexe, want)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(*out, "THIRD-PARTY-NOTICES.txt"), notice, 0o644); err != nil {
		return err
	}
	m.Artifacts = append(m.Artifacts, artifact{Name: "THIRD-PARTY-NOTICES.txt", SHA256: digest(notice), Size: len(notice)})
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(manifestPath, append(data, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("Built %d artifacts for %s/%s with %s (dirty=%t)\n", len(m.Artifacts), m.GOOS, m.GOARCH, m.Go, m.Dirty)
	return nil
}

// notices returns the licences of everything compiled into the programs, each
// headed by its name and version: Go with its standard library, and the modules.
func notices(goexe, goVersion string) ([]byte, error) {
	query := func(args ...string) ([]byte, error) {
		cmd := exec.Command(goexe, args...)
		cmd.Env = buildEnv(os.Environ(), runtime.GOOS, runtime.GOARCH)
		data, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("go %s: %w", strings.Join(args, " "), err)
		}
		return data, nil
	}
	var all bytes.Buffer
	add := func(title, dir string) error {
		licence, err := os.ReadFile(filepath.Join(dir, "LICENSE"))
		if err != nil {
			return err
		}
		if all.Len() > 0 {
			all.WriteString("\n" + strings.Repeat("-", 72) + "\n\n")
		}
		all.WriteString(title + "\n\n")
		all.Write(bytes.ReplaceAll(licence, []byte("\r\n"), []byte("\n")))
		return nil
	}
	root, err := query("env", "GOROOT")
	if err != nil {
		return nil, err
	}
	if err := add("Go "+strings.TrimPrefix(goVersion, "go"), strings.TrimSpace(string(root))); err != nil {
		return nil, err
	}
	for _, module := range []string{"github.com/Microsoft/go-winio", "golang.org/x/sys"} {
		// A build for another target may not have needed the module; this
		// fetches it then, and always reports its directory.
		found, err := query("mod", "download", "-json", module)
		if err != nil {
			return nil, err
		}
		var m struct{ Version, Dir string }
		if err := json.Unmarshal(found, &m); err != nil {
			return nil, err
		}
		if m.Dir == "" {
			return nil, fmt.Errorf("no source directory for %s", module)
		}
		if err := add(module+" "+m.Version, m.Dir); err != nil {
			return nil, err
		}
	}
	return all.Bytes(), nil
}

// checkEmbeddedRevision requires the VCS revision that the Go toolchain
// embedded in a binary to equal the manifest commit. The running daemon
// reports that revision through the capability query.
func checkEmbeddedRevision(path, commit string) error {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read build info: %w", err)
	}
	return matchRevision(bi, commit)
}

func matchRevision(bi *debug.BuildInfo, commit string) error {
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" {
			if s.Value != commit {
				return fmt.Errorf("embedded revision %q does not match commit %q", s.Value, commit)
			}
			return nil
		}
	}
	return fmt.Errorf("binary has no embedded VCS revision")
}

func executableInfo(name, release string) winres.Info {
	desc := map[string]string{
		"winunitd":        "WinUnit Manager",
		"winunitd-helper": "WinUnit Manager account helper",
		"winctl":          "WinUnit Manager control",
		"winunit-notify":  "WinUnit Manager notify helper",
	}
	return winres.Info{
		InternalName:     name,
		OriginalFilename: name + ".exe",
		FileDescription:  desc[name],
		Release:          release,
		Company:          version.Manufacturer,
		Product:          version.ProductName,
		Copyright:        version.Copyright,
		IncludeMessages:  name == "winunitd",
	}
}

func commandOutput(name string, args ...string) (string, error) {
	data, err := exec.Command(name, args...).Output()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(data)), nil
}

func hashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return digest(data), nil
}

func digest(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func buildEnv(env []string, goos, arch string) []string {
	var result []string
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		switch strings.ToUpper(key) {
		case "GOOS", "GOARCH", "CGO_ENABLED", "GOTOOLCHAIN", "GOROOT", "GOFLAGS", "GOEXPERIMENT", "GOAMD64", "GOARM64", "GOWORK":
			continue
		}
		result = append(result, e)
	}
	return append(result, "GOOS="+goos, "GOARCH="+arch, "CGO_ENABLED=0", "GOTOOLCHAIN=local", "GOFLAGS=", "GOEXPERIMENT=", "GOAMD64=v1", "GOARM64=v8.0", "GOWORK=off")
}
