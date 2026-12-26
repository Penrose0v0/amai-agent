package execution

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxVisibleLine bounds each line of an action's description on screen.
const maxVisibleLine = 2000

// invisible characters take no space or change how others appear.
var invisible = []*unicode.RangeTable{unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector}

// emojiStyle only asks for an emoji in colour, and is common.
const emojiStyle = '\ufe0f'

// Visible makes characters show up that could disguise an action on screen, or
// carry something in it that nobody sees.
func Visible(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t' || r == emojiStyle || !(unicode.IsControl(r) || unicode.In(r, invisible...) || r == utf8.RuneError):
			b.WriteRune(r)
		case r <= 0xffff:
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			fmt.Fprintf(&b, "\\U%08x", r)
		}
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
