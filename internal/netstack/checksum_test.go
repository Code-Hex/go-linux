package netstack

import (
	"math/rand/v2"
	"testing"
)

func naiveSum16(b []byte, sum uint32) uint32 {
	for ; len(b) >= 2; b = b[2:] {
		sum += uint32(b[0])<<8 | uint32(b[1])
	}
	if len(b) == 1 {
		sum += uint32(b[0]) << 8
	}
	return sum
}

func TestSum16MatchesNaive(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	buf := make([]byte, 2048)
	for i := range buf {
		buf[i] = byte(rng.Uint32())
	}
	for _, initSum := range []uint32{0, 1, 0xffff, 0x12345} {
		for n := range 257 {
			got := fold(sum16(buf[:n], initSum))
			want := fold(naiveSum16(buf[:n], initSum))
			if got != want {
				t.Fatalf("len=%d init=%#x: got %#04x, want %#04x", n, initSum, got, want)
			}
		}
		for _, n := range []int{511, 512, 513, 1460, 1500, 2047, 2048} {
			got := fold(sum16(buf[:n], initSum))
			want := fold(naiveSum16(buf[:n], initSum))
			if got != want {
				t.Fatalf("len=%d init=%#x: got %#04x, want %#04x", n, initSum, got, want)
			}
		}
	}
}

func BenchmarkSum16(b *testing.B) {
	buf := make([]byte, 1480)
	for i := range buf {
		buf[i] = byte(i * 31)
	}
	b.SetBytes(int64(len(buf)))
	for b.Loop() {
		_ = fold(sum16(buf, 0x1234))
	}
}
