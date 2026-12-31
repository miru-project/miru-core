package runtime

import (
	"bytes"
	"math/bits"
	"math/rand"
	"testing"
)

func TestKeyBytesMatchesPlainLoop(t *testing.T) {
	ops := map[string]func(d, k byte) byte{
		"xor":  func(d, k byte) byte { return d ^ k },
		"add":  func(d, k byte) byte { return d + k },
		"sub":  func(d, k byte) byte { return d - k },
		"mul":  func(d, k byte) byte { return d * k },
		"and":  func(d, k byte) byte { return d & k },
		"or":   func(d, k byte) byte { return d | k },
		"rotl": func(d, k byte) byte { return bits.RotateLeft8(d, int(k%8)) },
		"rotr": func(d, k byte) byte { return bits.RotateLeft8(d, -int(k%8)) },
	}
	if len(ops) != len(keyOps) {
		t.Fatalf("tested %d ops, have %d", len(ops), len(keyOps))
	}
	r := rand.New(rand.NewSource(1))
	for op, f := range ops {
		for _, n := range []int{0, 1, 15, 4096, 4097, 20011} {
			for _, kn := range []int{1, 7, 16, 4095, 4096, 5000, 30000} {
				data, key := make([]byte, n), make([]byte, kn)
				r.Read(data)
				r.Read(key)
				before, keyBefore := bytes.Clone(data), bytes.Clone(key)
				want := make([]byte, n)
				for i := range data {
					want[i] = f(data[i], key[i%kn])
				}
				got, err := KeyBytes(op, data, key)
				if err != nil || !bytes.Equal(got, want) {
					t.Fatalf("%s data=%d key=%d: wrong result, err=%v", op, n, kn, err)
				}
				if !bytes.Equal(data, before) || !bytes.Equal(key, keyBefore) {
					t.Fatalf("%s changed its input", op)
				}
			}
		}
	}
}

func TestKeyBytesRejectsBadInput(t *testing.T) {
	if _, err := KeyBytes("xor", []byte{1}, nil); err == nil {
		t.Error("empty key accepted")
	}
	if _, err := KeyBytes("pow", []byte{1}, []byte{1}); err == nil {
		t.Error("unknown op accepted")
	}
}

func TestMapAndReverseBytes(t *testing.T) {
	var table [256]byte
	for i := range table {
		table[i] = byte(i) ^ 0x5A
	}
	in := []byte{0, 1, 255}
	if got := MapBytes(in, table); !bytes.Equal(got, []byte{0x5A, 0x5B, 0xA5}) {
		t.Errorf("MapBytes = %v", got)
	}
	if got := ReverseBytes(in); !bytes.Equal(got, []byte{255, 1, 0}) || in[0] != 0 {
		t.Errorf("ReverseBytes = %v, input %v", got, in)
	}
}
