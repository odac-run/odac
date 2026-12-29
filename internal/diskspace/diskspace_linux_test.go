package diskspace

import (
	"math"
	"testing"

	"golang.org/x/sys/unix"
)

func TestBlockSizeIsTheFragmentSize(t *testing.T) {
	if got := blockSize(&unix.Statfs_t{Bsize: 1 << 20, Frsize: 4096}); got != 4096 {
		t.Errorf("block size = %d, want the fragment size", got)
	}
	if got := blockSize(&unix.Statfs_t{Bsize: 4096}); got != 4096 {
		t.Errorf("block size without a fragment size = %d", got)
	}
}

func TestMeasure(t *testing.T) {
	if free, total, ok := measure(10, 20, 4096); free != 40960 || total != 81920 || !ok {
		t.Errorf("measure = %d, %d, %v", free, total, ok)
	}
	for _, c := range []struct {
		avail, blocks uint64
		size          int64
	}{{1, 1, 0}, {1, 1, -4096}, {math.MaxUint64, 1, 4096}, {1, math.MaxUint64, 4096}} {
		if _, _, ok := measure(c.avail, c.blocks, c.size); ok {
			t.Errorf("%+v was taken for a measurement", c)
		}
	}
	if _, total, ok := Of(t.TempDir()); !ok || total == 0 {
		t.Errorf("Of = %d, %v", total, ok)
	}
}

func TestSigned(t *testing.T) {
	if Signed(5) != 5 || Signed(math.MaxUint64) != math.MaxInt64 {
		t.Errorf("Signed = %d, %d", Signed(5), Signed(math.MaxUint64))
	}
}
