package cli

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"amai-agent/internal/app/home"
)

func TestServiceDefinition(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("launchd")
	}
	h := home.Home{Root: filepath.Join(t.TempDir(), "a & b")}
	s, err := newLaunchAgent(h)
	if err != nil || s.label == "com.amai.agent" {
		t.Fatalf("%+v, %v: another data root needs its own label", s, err)
	}
	cmd := exec.Command("plutil", "-extract", "ProgramArguments.2", "raw", "-")
	cmd.Stdin = strings.NewReader(string(s.definition("/bin/x", "/usr/bin")))
	if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != h.Root {
		t.Errorf("%s, %v", out, err)
	}
}
