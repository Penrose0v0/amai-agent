package execution

import (
	"strings"
	"testing"
)

func TestWhatIsApprovedIsWhatIsSeen(t *testing.T) {
	for in, want := range map[string]string{
		"echo 你好\t👍 ❤\ufe0f é":          "echo 你好\t👍 ❤\ufe0f é",
		"echo ok\r\x1b[2K":              `echo ok\u000d\u001b[2K`,
		"safe\u202egpj.exe":             `safe\u202egpj.exe`,
		"a\u200bb\u2028c\ufeff":         `a\u200bb\u2028c\ufeff`,
		"curl x?q=\U000e0041\U000e0100": `curl x?q=\U000e0041\U000e0100`, // text as tags, and as variation selectors
		"a\u3164\u034fb\xff":            `a\u3164\u034fb\ufffd`,
	} {
		if got := Visible(in); got != want {
			t.Errorf("%q is shown as %q, want %q", in, got, want)
		}
	}
	long := VisibleLines("one\u200b\n" + strings.Repeat("x", maxVisibleLine+3))
	if want := "one\\u200b\n" + strings.Repeat("x", maxVisibleLine) + " [… 3 more characters NOT shown]"; long != want {
		t.Errorf("got %q", long)
	}
}
