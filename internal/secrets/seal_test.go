package secrets

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func newBox(t *testing.T) *Box {
	t.Helper()
	box, err := OpenBox(filepath.Join(t.TempDir(), "key"))
	if err != nil {
		t.Fatalf("OpenBox: %v", err)
	}
	return box
}

func TestSealOpen_RoundTrip(t *testing.T) {
	box := newBox(t)
	for _, plain := range [][]byte{
		[]byte("correct horse battery staple"),
		[]byte(`pa ss"w'ord -x`),
		{},
		bytes.Repeat([]byte{0x00, 0xff}, 4096),
	} {
		sealed, err := box.Seal(plain)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if len(plain) > 0 && bytes.Contains(sealed, plain) {
			t.Fatalf("sealed bytes contain the plaintext")
		}
		got, err := box.Open(sealed)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("round trip = %q, want %q", got, plain)
		}
	}
}

func TestSeal_FreshNonceEachTime(t *testing.T) {
	box := newBox(t)
	a, _ := box.Seal([]byte("same"))
	b, _ := box.Seal([]byte("same"))
	if bytes.Equal(a, b) {
		t.Fatal("two seals of the same plaintext are identical; the nonce is being reused")
	}
}

func TestOpen_FlippedByteFails(t *testing.T) {
	box := newBox(t)
	sealed, err := box.Seal([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	for i := range sealed {
		tampered := bytes.Clone(sealed)
		tampered[i] ^= 0x01
		if _, err := box.Open(tampered); err == nil {
			t.Fatalf("flipping byte %d did not fail Open", i)
		}
	}
}

func TestOpen_TooShortFails(t *testing.T) {
	box := newBox(t)
	for _, in := range [][]byte{nil, {}, {1, 2, 3}} {
		if _, err := box.Open(in); err == nil {
			t.Fatalf("Open(%v) succeeded, want error", in)
		}
	}
}

func TestOpen_OtherKeyFails(t *testing.T) {
	sealed, err := newBox(t).Seal([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newBox(t).Open(sealed); err == nil {
		t.Fatal("a box with a different key opened the sealed bytes")
	}
}

func TestOpenBox_CreatesKeyFile0600AndReusesIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	first, err := OpenBox(path)
	if err != nil {
		t.Fatalf("OpenBox: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("key file not created: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %v, want 0600", info.Mode().Perm())
	}
	if info.Size() != 32 {
		t.Fatalf("key file size = %d, want 32", info.Size())
	}
	before, _ := os.ReadFile(path)

	sealed, err := first.Seal([]byte("kept"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := OpenBox(path)
	if err != nil {
		t.Fatalf("second OpenBox: %v", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Fatal("the key file was rewritten on reuse")
	}
	got, err := second.Open(sealed)
	if err != nil || string(got) != "kept" {
		t.Fatalf("reopened box could not open earlier data: %q, %v", got, err)
	}
}

func TestOpenBox_RejectsMalformedKeyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte("too short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenBox(path); err == nil {
		t.Fatal("OpenBox accepted a key file that is not 32 bytes")
	}
	// The bad file must be left alone, never silently replaced with a new key.
	if b, _ := os.ReadFile(path); string(b) != "too short" {
		t.Fatalf("the malformed key file was overwritten: %q", b)
	}
}
