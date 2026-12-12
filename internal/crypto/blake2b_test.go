package crypto

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestBlake2bRFC7693Vectors(t *testing.T) {
	t.Parallel()

	// RFC 7693 Appendix A & official Blake2b vectors.
	empty := Blake2b512()
	wantEmpty := "786a02f742015903c6c6fd852552d272912f4740e15847618a86e217f71f5419d25e1031afee585313896444934eb04b903a685b1448b755d56f701afe9be2ce"
	if got := hex.EncodeToString(empty[:]); got != wantEmpty {
		t.Fatalf("Blake2b512(\"\") = %s, want %s", got, wantEmpty)
	}

	abc := Blake2b512([]byte("abc"))
	wantABC := "ba80a53f981c4d0d6a2797b69f12f6e94c212f14685ac4b74b12bb6fdbffa2d17d87c5392aab792dc252d5de4533cc9518d38aa8dbf1925ab92386edd4009923"
	if got := hex.EncodeToString(abc[:]); got != wantABC {
		t.Fatalf("Blake2b512(\"abc\") = %s, want %s", got, wantABC)
	}

	abc256, err := Blake2bSum(32, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}
	wantABC256 := "bddd813c634239723171ef3fee98579b94964e3bb1cb3e427262c8c068d52319"
	if got := hex.EncodeToString(abc256); got != wantABC256 {
		t.Fatalf("Blake2b-256(\"abc\") = %s, want %s", got, wantABC256)
	}

	// Exact block boundaries (127, 128, 129, 256, 257 bytes): single-shot vs 1-byte streaming.
	for _, n := range []int{127, 128, 129, 255, 256, 257} {
		msg := make([]byte, n)
		for i := range msg {
			msg[i] = byte(i*19 + 7)
		}
		want := Blake2b512(msg)

		d, err := NewBlake2b(64)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			_, _ = d.Write(msg[i : i+1])
		}
		got := d.SumBytes(nil)
		if !bytes.Equal(got, want[:]) {
			t.Fatalf("Blake2b512 streaming mismatch at len=%d", n)
		}
	}

	if _, err := NewBlake2b(0); err != ErrInvalidBlake2bSize {
		t.Fatalf("NewBlake2b(0) err = %v", err)
	}
	if _, err := NewBlake2b(65); err != ErrInvalidBlake2bSize {
		t.Fatalf("NewBlake2b(65) err = %v", err)
	}
}
