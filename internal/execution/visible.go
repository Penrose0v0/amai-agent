package execution

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxVisibleLine bounds each line of an action's description on screen.
const maxVisibleLine = 2000

// Visible makes characters show up that could disguise an action on screen.
func Visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == utf8.RuneError) {
			fmt.Fprintf(&b, "\\u%04x", r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// VisibleLines does the same for text of several lines, and says so where it
// leaves something out.
func VisibleLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if n := utf8.RuneCountInString(line); n > maxVisibleLine {
			line = fmt.Sprintf("%s [… %d more characters NOT shown]", string([]rune(line)[:maxVisibleLine]), n-maxVisibleLine)
		}
		lines[i] = Visible(line)
	}
	return strings.Join(lines, "\n")
}
