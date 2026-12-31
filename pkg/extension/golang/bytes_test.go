package golang

import (
	"testing"

	"github.com/miru-project/miru-core/pkg/extension"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestByteHelpersFromExtension(t *testing.T) {
	writeExtensionSource(t, "bytesext", `package bytesext

import "github.com/miru-project/miru-core/pkg/extension/golang/sdk"

func Load() {}

func Decode(data, key []byte) []byte {
	b, err := sdk.KeyBytes("sub", data, key)
	if err != nil {
		panic(err)
	}
	var table [256]byte
	for i := 0; i < 256; i++ {
		table[i] = byte(i) ^ 0x5A
	}
	return sdk.ReverseBytes(sdk.MapBytes(b, table))
}

func BadOp() string {
	_, err := sdk.KeyBytes("pow", []byte{1}, []byte{1})
	return err.Error()
}
`)
	rt := NewRuntime(NewScriggoVM(nil))
	require.NoError(t, rt.LoadExtension(&extension.Extension{Name: "bytesext", Pkg: "bytesext"}))

	want := []byte("hello")
	key := []byte{200, 7}
	in := make([]byte, len(want))
	for i := range want {
		in[i] = (want[len(want)-1-i] ^ 0x5A) + key[i%len(key)]
	}
	got, err := rt.Call("Decode", in, key)
	require.NoError(t, err)
	assert.Equal(t, want, got)

	msg, err := rt.Call("BadOp")
	require.NoError(t, err)
	assert.Contains(t, msg, "unknown op")
}
