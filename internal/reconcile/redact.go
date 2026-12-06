package reconcile

import (
	"sort"
	"strings"
)

// minSecret is the shortest secret value that is redacted; shorter ones
// would blank out ordinary words.
const minSecret = 3

// redact replaces every secret of at least minSecret bytes in text with
// "***". Every error text passes through it before it reaches an event, the
// log, a Reason or the Snapshot: engine errors can quote the container's
// arguments, which hold the provider password.
func redact(text string, secrets []string) string {
	s := make([]string, 0, len(secrets))
	for _, v := range secrets {
		if len(v) >= minSecret {
			s = append(s, v)
		}
	}
	// Longest first, so a secret that contains another is replaced whole.
	sort.Slice(s, func(i, j int) bool { return len(s[i]) > len(s[j]) })
	for _, v := range s {
		text = strings.ReplaceAll(text, v, "***")
	}
	return text
}
