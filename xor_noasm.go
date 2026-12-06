//go:build noasm || gccgo || appengine || (!amd64 && !arm64) || (amd64 && nogen)

package reedsolomon

func sliceXor(in, out []byte, o *options) {
	sliceXorGo(in, out, o)
}
