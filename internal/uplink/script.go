package uplink

import (
	"regexp"
	"strconv"
	"strings"
)

// Script renders p as a shell script that does what Apply does: set -e,
// one command per line with shell-quoted args, any Stdin as a quoted
// heredoc, and "|| true" after BestEffort commands.
func Script(p Plan) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	for _, c := range append([]Cmd{forwardCmd}, p.Commands()...) {
		quoted := make([]string, len(c.Args))
		for i, a := range c.Args {
			quoted[i] = shellQuote(a)
		}
		b.WriteString(strings.Join(quoted, " "))
		delim := ""
		if c.Stdin != "" {
			delim = heredocDelim(c.Stdin)
			b.WriteString(" <<'" + delim + "'")
		}
		if c.BestEffort {
			b.WriteString(" || true")
		}
		b.WriteString("\n")
		if c.Stdin != "" {
			b.WriteString(c.Stdin)
			if !strings.HasSuffix(c.Stdin, "\n") {
				b.WriteString("\n")
			}
			b.WriteString(delim + "\n")
		}
	}
	return b.String()
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

// shellQuote leaves plainly safe words alone and single-quotes the rest.
func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// heredocDelim picks EOF, or EOF_1, EOF_2, ... so that no line of content
// equals the delimiter.
func heredocDelim(content string) string {
	lines := map[string]bool{}
	for _, l := range strings.Split(content, "\n") {
		lines[l] = true
	}
	d := "EOF"
	for i := 1; lines[d]; i++ {
		d = "EOF_" + strconv.Itoa(i)
	}
	return d
}
