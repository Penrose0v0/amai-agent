package acpx

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
)

// Exact dependency versions, installed with `npm ci`.
//
//go:embed npm
var lockfiles embed.FS

const (
	nodeVersion  = "v24.24.0" // downloaded only when no suitable Node.js exists
	minNodeMajor = 22
	minNodeMinor = 13
)

// located records tools found during setup. Background services do not get the
// user's shell PATH, so what setup finds must be remembered.
type located struct {
	Node   string `json:"node"`
	Claude string `json:"claude,omitempty"`
}

func locatedFile(h home.Home) string { return filepath.Join(h.RuntimeDir(), "located.json") }

func loadLocated(h home.Home) located {
	var l located
	if data, err := os.ReadFile(locatedFile(h)); err == nil {
		_ = json.Unmarshal(data, &l) // a damaged file means "nothing located"
	}
	return l
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return path != "" && err == nil && !info.IsDir()
}

func suitableNode(ctx context.Context, path string) bool {
	if !isFile(path) {
		return false
	}
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(string(out)), "v"), ".")
	if len(parts) != 3 {
		return false
	}
	major, _ := strconv.Atoi(parts[0])
	minor, _ := strconv.Atoi(parts[1])
	return major > minNodeMajor || major == minNodeMajor && minor >= minNodeMinor
}

func packageDir(h home.Home, component string) string {
	return filepath.Join(h.RuntimeDir(), component)
}

func modulePath(h home.Home, component string, parts ...string) string {
	return filepath.Join(append([]string{packageDir(h, component), "node_modules"}, parts...)...)
}

// Setup installs ACPX and the adapters of the given backends into the data
// root. It changes nothing outside it and needs no administrator rights.
func Setup(ctx context.Context, h home.Home, backends []string, log io.Writer) error {
	if err := h.Init(); err != nil {
		return err
	}
	loc := loadLocated(h)
	if !suitableNode(ctx, loc.Node) {
		node, err := findNode(ctx, h, log)
		if err != nil {
			return err
		}
		loc.Node = node
	}
	fmt.Fprintf(log, "node: %s\n", loc.Node)
	loc.Claude = findClaude(loc.Claude)
	data, err := json.MarshalIndent(loc, "", "  ")
	if err != nil {
		return err
	}
	if err := home.WriteFile(locatedFile(h), data, 0o600); err != nil {
		return err
	}
	for _, component := range append([]string{"acpx"}, backends...) {
		// The installed Claude Code is preferred over a second 300 MB copy.
		slim := component == "claude" && loc.Claude != ""
		if err := install(ctx, h, loc.Node, component, slim, log); err != nil {
			return fmt.Errorf("install %s: %w", component, err)
		}
	}
	return nil
}

// findClaude returns the Claude Code installed on this machine, or "". PATH alone
// does not tell: setup also runs in the background service and over ssh, where it
// is short. So the one found before counts as long as it is there, and then the
// place where Claude Code's own installer puts it.
func findClaude(before string) string {
	candidates := []string{"claude", before}
	if user, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(user, ".local", "bin", "claude"))
	}
	for _, name := range candidates {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return ""
}

func findNode(ctx context.Context, h home.Home, log io.Writer) (string, error) {
	private := filepath.Join(h.RuntimeDir(), "node", "bin", "node")
	if suitableNode(ctx, private) {
		return private, nil
	}
	if path, err := exec.LookPath("node"); err == nil && suitableNode(ctx, path) {
		return path, nil
	}
	fmt.Fprintf(log, "no Node.js >= %d.%d found, downloading %s\n", minNodeMajor, minNodeMinor, nodeVersion)
	return private, downloadNode(ctx, h)
}

func install(ctx context.Context, h home.Home, node, component string, slim bool, log io.Writer) error {
	lock, err := lockfiles.ReadFile("npm/" + component + "/package-lock.json")
	if err != nil {
		return fmt.Errorf("unknown component %q", component)
	}
	sum := sha256.Sum256(fmt.Appendf(lock, "slim=%v", slim))
	stamp := hex.EncodeToString(sum[:])
	dir := packageDir(h, component)
	marker := filepath.Join(dir, ".installed")
	if got, err := os.ReadFile(marker); err == nil && string(got) == stamp {
		fmt.Fprintf(log, "%s: up to date\n", component)
		return nil
	}
	fmt.Fprintf(log, "%s: installing\n", component)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range []string{"package.json", "package-lock.json"} {
		data, err := lockfiles.ReadFile("npm/" + component + "/" + name)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return err
		}
	}
	// npm would otherwise leave its cache in the user's home.
	cache, err := os.MkdirTemp(h.RuntimeDir(), ".npm-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(cache)
	npm := filepath.Join(filepath.Dir(node), "npm")
	args := []string{"ci", "--ignore-scripts", "--no-audit", "--no-fund", "--loglevel=error"}
	if slim {
		args = append(args, "--omit=optional")
	}
	cmd := exec.CommandContext(ctx, npm, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "npm_config_cache="+cache,
		"PATH="+filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("npm ci: %w\n%s", err, tail(out, 2000))
	}
	return os.WriteFile(marker, []byte(stamp), 0o600)
}

func downloadNode(ctx context.Context, h home.Home) error {
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH]
	if arch == "" || runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return fmt.Errorf("no automatic Node.js download for %s/%s; install Node.js >= %d.%d yourself", runtime.GOOS, runtime.GOARCH, minNodeMajor, minNodeMinor)
	}
	name := fmt.Sprintf("node-%s-%s-%s", nodeVersion, runtime.GOOS, arch)
	base := "https://nodejs.org/dist/" + nodeVersion + "/"
	sums, err := fetch(ctx, base+"SHASUMS256.txt", 1<<20)
	if err != nil {
		return err
	}
	want := ""
	for line := range strings.Lines(string(sums)) {
		if f := strings.Fields(line); len(f) == 2 && f[1] == name+".tar.gz" {
			want = f[0]
		}
	}
	if want == "" {
		return fmt.Errorf("no checksum published for %s", name)
	}
	archive, err := fetch(ctx, base+name+".tar.gz", 200<<20)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(archive); hex.EncodeToString(sum[:]) != want {
		return errors.New("the Node.js download does not match its published checksum")
	}
	staging, err := os.MkdirTemp(h.RuntimeDir(), ".node-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	if err := untar(archive, staging); err != nil {
		return err
	}
	target := filepath.Join(h.RuntimeDir(), "node")
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	return os.Rename(filepath.Join(staging, name), target)
}

func fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("GET %s: larger than expected", url)
	}
	return data, err
}

// untar unpacks a checksum-verified archive. os.Root keeps every write,
// including through symlinks, inside dir.
func untar(archive []byte, dir string) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for tr := tar.NewReader(bufio.NewReader(gz)); ; {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(hdr.Name)
		if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			err = root.MkdirAll(name, 0o755)
		case tar.TypeSymlink:
			err = root.Symlink(hdr.Linkname, name)
		case tar.TypeReg:
			var f *os.File
			if f, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, hdr.FileInfo().Mode().Perm()); err == nil {
				_, err = io.Copy(f, tr)
				err = errors.Join(err, f.Close())
			}
		}
		if err != nil {
			return err
		}
	}
}

func tail(b []byte, n int) []byte {
	b = bytes.TrimSpace(b)
	return b[max(0, len(b)-n):]
}

func notInstalled(what string) error {
	return fmt.Errorf("%w: %s is missing, run `amai-agent setup`", execution.ErrNotInstalled, what)
}
