package skill

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"amai-agent/internal/app/home"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func names(c Catalog) (out []string) {
	for _, s := range c.Skills {
		out = append(out, s.Name+"="+s.Description)
	}
	return out
}

func TestFind(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	h := home.Home{Root: filepath.Join(base, "agent")}
	repo := filepath.Join(base, "code", "repo")
	workspace := filepath.Join(repo, "sub")
	about := func(text string) string { return "---\nname: x\ndescription: " + text + "\n---\nbody\n" }
	write(t, filepath.Join(repo, ".git", "HEAD"), "")
	write(t, filepath.Join(workspace, ".claude/skills/both/SKILL.md"), about("closest"))
	write(t, filepath.Join(repo, ".agents/skills/both/SKILL.md"), about("project"))
	write(t, filepath.Join(repo, ".agents/skills/pair/SKILL.md"), about("agents"))
	write(t, filepath.Join(repo, ".claude/skills/pair/SKILL.md"), about("claude"))
	write(t, filepath.Join(repo, ".claude/skills/colon/SKILL.md"), about("Use it when: asked"))
	write(t, filepath.Join(base, ".agents/skills/personal/SKILL.md"), about("never seen"))
	write(t, filepath.Join(base, "code/.agents/skills/above/SKILL.md"), about("outside of the project"))
	write(t, filepath.Join(h.SkillsDir(), "both/SKILL.md"), about("own"))
	write(t, filepath.Join(h.SkillsDir(), "mine/SKILL.md"), "\ufeff---\r\ndescription: >\r\n  two\r\n  lines\r\n---\r\n")
	write(t, filepath.Join(h.SkillsDir(), "silent/SKILL.md"), "no front matter")
	write(t, filepath.Join(h.SkillsDir(), "manual/SKILL.md"), "---\ndescription: x\ndisable-model-invocation: true\n---\n")
	write(t, filepath.Join(h.SkillsDir(), ".hidden/SKILL.md"), about("hidden"))
	if err := os.Symlink(filepath.Join(base, ".agents/skills/personal"), filepath.Join(repo, ".agents/skills/link")); err != nil {
		t.Fatal(err)
	}

	own := []string{"both=own", "mine=two lines"}
	project := []string{"both=closest", "pair=agents", "colon=Use it when: asked", "mine=two lines"}
	for _, c := range []struct {
		trusted   []string
		want      []string
		untrusted int
	}{
		{nil, own, 3},
		{[]string{"~/code/repo"}, project, 0},
		{[]string{"~/code"}, project, 0},
		{[]string{"~/code/rep", "~/other"}, own, 3},
		{[]string{"~/code/repo/sub"}, []string{"both=closest", "mine=two lines"}, 2},
	} {
		got := Find(h, home.Config{TrustedProjects: c.trusted}, workspace)
		if !slices.Equal(names(got), c.want) || len(got.Untrusted) != c.untrusted {
			t.Errorf("trusting %q: %q, untrusted %q", c.trusted, names(got), got.Untrusted)
		}
	}
	var why []string
	for _, l := range Find(h, home.Config{TrustedProjects: []string{"~/code/repo"}}, workspace).LeftOut {
		why = append(why, filepath.Base(filepath.Dir(l.Path))+": "+l.Err.Error())
	}
	if len(why) != 3 || !strings.Contains(why[0], "link: it is a link") || !strings.Contains(why[1], "manual: ") || !strings.Contains(why[2], "silent: it has no front matter") {
		t.Errorf("left out: %q", why)
	}
}

func TestLongListsAreShortened(t *testing.T) {
	var c Catalog
	for i := range 40 {
		c.Skills = append(c.Skills, Skill{Name: fmt.Sprint("s", i), Description: strings.Repeat("词", 1000), Path: "/p"})
	}
	if n := len([]rune(c.Text())); n > maxList+40*20 || strings.Count(c.Text(), "\n") != 40 {
		t.Errorf("%d characters", n)
	}
	c.Skills = c.Skills[:2]
	if !strings.Contains(c.Text(), strings.Repeat("词", 1000)+" (/p)") {
		t.Error("shortened without need")
	}
}
