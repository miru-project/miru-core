package runtime

import (
	"bytes"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/bits"
	"slices"
)

// keyBlock: min repeated key length, fewer block restarts on short keys
const keyBlock = 4096

// MapBytes returns table[b] for every byte b of data. Any operation that
// depends on the byte alone fits: fill the 256 entries once in the extension.
func MapBytes(data []byte, table [256]byte) []byte {
	out := make([]byte, len(data))
	for i, b := range data {
		out[i] = table[b]
	}
	return out
}

// KeyBytes applies op to every byte of data and the repeating key, modulo 256:
// data[i] op key[i%len(key)]. op is one of xor, add, sub, mul, and, or, rotl,
// rotr (rotations use the key byte modulo 8).
func KeyBytes(op string, data, key []byte) ([]byte, error) {
	if len(key) == 0 {
		return nil, errors.New("KeyBytes: empty key")
	}
	apply, ok := keyOps[op]
	if !ok {
		return nil, fmt.Errorf("KeyBytes: unknown op %q", op)
	}
	if len(key) < keyBlock && len(key) < len(data) {
		key = bytes.Repeat(key, (min(keyBlock, len(data))+len(key)-1)/len(key))
	}
	out := make([]byte, len(data))
	for i := 0; i < len(data); i += len(key) {
		n := min(len(key), len(data)-i)
		apply(out[i:i+n], data[i:i+n], key[:n])
	}
	return out, nil
}

// ReverseBytes returns data in reverse order.
func ReverseBytes(data []byte) []byte {
	out := slices.Clone(data)
	slices.Reverse(out)
	return out
}

// keyOps: one compiled loop per op, equal lengths
var keyOps = map[string]func(out, d, k []byte){
	"xor": func(out, d, k []byte) { subtle.XORBytes(out, d, k) },
	"add": func(out, d, k []byte) {
		out, k = out[:len(d)], k[:len(d)]
		for i := range d {
			out[i] = d[i] + k[i]
		}
	},
	"sub": func(out, d, k []byte) {
		out, k = out[:len(d)], k[:len(d)]
		for i := range d {
			out[i] = d[i] - k[i]
		}
	},
	"mul": func(out, d, k []byte) {
		out, k = out[:len(d)], k[:len(d)]
		for i := range d {
			out[i] = d[i] * k[i]
		}
	},
	"and": func(out, d, k []byte) {
		out, k = out[:len(d)], k[:len(d)]
		for i := range d {
			out[i] = d[i] & k[i]
		}
	},
	"or": func(out, d, k []byte) {
		out, k = out[:len(d)], k[:len(d)]
		for i := range d {
			out[i] = d[i] | k[i]
		}
	},
	"rotl": func(out, d, k []byte) {
		out, k = out[:len(d)], k[:len(d)]
		for i := range d {
			out[i] = bits.RotateLeft8(d[i], int(k[i]&7))
		}
	},
	"rotr": func(out, d, k []byte) {
		out, k = out[:len(d)], k[:len(d)]
		for i := range d {
			out[i] = bits.RotateLeft8(d[i], -int(k[i]&7))
		}
	},
}
