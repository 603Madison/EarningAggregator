package reconcile

import "testing"

func TestRedact(t *testing.T) {
	tests := []struct {
		text    string
		secrets []string
		want    string
	}{
		{"bad -pass hunter22pw here", []string{"hunter22pw"}, "bad -pass *** here"},
		{"hunter22pw twice hunter22pw", []string{"hunter22pw"}, "*** twice ***"},
		{"short ab stays", []string{"ab", ""}, "short ab stays"},
		{"abc is redacted", []string{"abc"}, "*** is redacted"},
		// The longer secret is replaced first so a shorter one inside it
		// cannot leave a tail behind.
		{"x secretsecret x", []string{"secret", "secretsecret"}, "x *** x"},
		{"nothing here", nil, "nothing here"},
	}
	for _, tt := range tests {
		if got := redact(tt.text, tt.secrets); got != tt.want {
			t.Errorf("redact(%q, %q) = %q; want %q", tt.text, tt.secrets, got, tt.want)
		}
	}
}
