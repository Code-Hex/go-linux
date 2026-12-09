// Copyright 2023 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// The race detector allocates on its own, so allocations are counted
// only without it. (The standard library skips TestAlloc under the race
// detector and when optimizations are off.)

//go:build !race

package zstd

import (
	"bytes"
	"io"
	"testing"
)

func TestAlloc(t *testing.T) {
	compressed := zstdBigData(t)
	input := bytes.NewReader(compressed)
	r := NewReader(input)
	c := testing.AllocsPerRun(10, func() {
		input.Reset(compressed)
		r.Reset(input)
		if _, err := io.Copy(io.Discard, r); err != nil {
			t.Fatal(err)
		}
	})
	if c != 0 {
		t.Errorf("got %v allocs, want 0", c)
	}
}
