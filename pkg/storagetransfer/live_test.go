package storagetransfer

import (
	"bytes"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/g0rbe/go-chattr"
	"golang.org/x/sys/unix"
)

func TestChangedRanges(t *testing.T) {
	const mb = 1 << 20
	snap := []Extent{
		{Logical: 0, Length: 4 * mb, Flags: fiemapExtentShared},
		{Logical: 4 * mb, Length: 4 * mb, Flags: fiemapExtentShared},
		{Logical: 8 * mb, Length: 8 * mb, Flags: fiemapExtentShared | fiemapExtentUnwritten},
	}
	disk := []Extent{
		{Logical: 0, Length: 1 * mb, Flags: fiemapExtentShared},
		{Logical: 1 * mb, Length: 1 * mb}, // written
		{Logical: 2 * mb, Length: 2 * mb, Flags: fiemapExtentShared},
		// 4..6 MB: discarded (a hole now)
		{Logical: 6 * mb, Length: 2 * mb, Flags: fiemapExtentShared},
		{Logical: 8 * mb, Length: 1 * mb, Flags: fiemapExtentUnwritten}, // preallocated again
		{Logical: 9 * mb, Length: 7 * mb, Flags: fiemapExtentShared | fiemapExtentUnwritten | fiemapExtentLast},
	}
	got := ChangedRanges(disk, snap, 16*mb)
	want := []Range{
		{Off: 1 * mb, Len: 1 * mb},
		{Off: 4 * mb, Len: 2 * mb, Zero: true},
		{Off: 8 * mb, Len: 1 * mb, Zero: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("range %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
	// nothing changed: nothing to send
	if r := ChangedRanges(snap, snap, 16*mb); len(r) != 0 {
		t.Fatalf("an unchanged disk gave %+v", r)
	}
	// ranges are clipped to the disk's size
	r := ChangedRanges([]Extent{{Logical: 0, Length: 8 * mb}}, nil, 3*mb)
	if len(r) != 1 || r[0].Len != 3*mb {
		t.Fatalf("not clipped: %+v", r)
	}
}

func TestDeltaRoundTrip(t *testing.T) {
	dir := t.TempDir()
	size := int64(9<<20 + 123)
	data := make([]byte, size)
	rand.New(rand.NewSource(2)).Read(data)
	ranges := []Range{
		{Off: 0, Len: 100},
		{Off: 1 << 20, Len: 6<<20 + 5}, // more than one data record
		{Off: 8 << 20, Len: 1 << 20, Zero: true},
	}
	var delta bytes.Buffer
	if err := WriteDelta(&delta, bytes.NewReader(data), size, ranges); err != nil {
		t.Fatal(err)
	}
	// the target starts as something else entirely, and shorter
	dst, err := os.Create(filepath.Join(dir, "dst"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := dst.Write(bytes.Repeat([]byte{0xAA}, 2<<20)); err != nil {
		t.Fatal(err)
	}
	if err := ApplyDelta(dst, &delta); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst.Name())
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(got)) != size {
		t.Fatalf("size %d, want %d", len(got), size)
	}
	for _, r := range ranges {
		want := data[r.Off : r.Off+r.Len]
		if r.Zero {
			want = make([]byte, r.Len)
		}
		if !bytes.Equal(got[r.Off:r.Off+r.Len], want) {
			t.Fatalf("range %+v not applied", r)
		}
	}
	// outside the ranges the target keeps what it had (or zeros past its old end)
	if got[200] != 0xAA {
		t.Fatalf("byte 200 changed to %x", got[200])
	}
	// a truncated or foreign delta is refused
	if err := ApplyDelta(dst, bytes.NewReader([]byte("NOTADELTA"))); err == nil {
		t.Fatal("a foreign stream was applied")
	}
}

// btrfsDir is a directory on btrfs for the reflink test: under the package
// (the checkout may sit on btrfs) when the system temp dir is not.
func btrfsDir(t *testing.T) string {
	isBtrfs := func(p string) bool {
		var st unix.Statfs_t
		return unix.Statfs(p, &st) == nil && st.Type == unix.BTRFS_SUPER_MAGIC
	}
	if d := t.TempDir(); isBtrfs(d) {
		return d
	}
	d, err := os.MkdirTemp(".", "live-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	if !isBtrfs(d) {
		t.Skip("no btrfs here: the reflink test needs it")
	}
	return d
}

// The whole live path on a real btrfs file: a NOCOW, preallocated disk like a
// zos vdisk, a snapshot, writes and a discard after it, then the delta applied
// to a copy of the snapshot gives back the disk, carrying only what changed.
func TestLiveSnapshotDelta(t *testing.T) {
	dir := btrfsDir(t)
	const size = 64 << 20
	path := filepath.Join(dir, "vdisk")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := chattr.SetAttr(f, chattr.FS_NOCOW_FL); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(3))
	write := func(off, n int64) {
		b := make([]byte, n)
		rng.Read(b)
		if _, err := f.WriteAt(b, off); err != nil {
			t.Fatal(err)
		}
	}
	write(0, 8<<20) // a "file system" at the start
	write(20<<20, 4<<20)
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}

	if err := Snapshot(path, SnapshotPath(path)); err != nil {
		t.Fatal(err)
	}
	// the "VM" goes on: two writes and a discard
	write(1<<20, 64<<10)
	write(40<<20, 2<<20)
	if err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, 20<<20, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	diskExt, err := Extents(path)
	if err != nil {
		t.Fatal(err)
	}
	snapExt, err := Extents(SnapshotPath(path))
	if err != nil {
		t.Fatal(err)
	}
	ranges := ChangedRanges(diskExt, snapExt, size)
	var sent int64
	for _, r := range ranges {
		if !r.Zero {
			sent += r.Len
		}
	}
	// what was written, block-aligned, and nothing like the whole disk
	if sent < (64<<10)+(2<<20) || sent > 4<<20 {
		t.Fatalf("delta carries %d bytes of data: %+v", sent, ranges)
	}

	disk, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer disk.Close()
	var delta bytes.Buffer
	if err := WriteDelta(&delta, disk, size, ranges); err != nil {
		t.Fatal(err)
	}

	// apply it to a plain copy of the snapshot: the disk comes back
	snap, err := os.Open(SnapshotPath(path))
	if err != nil {
		t.Fatal(err)
	}
	cp, err := os.Create(filepath.Join(dir, "restored"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(cp, snap); err != nil {
		t.Fatal(err)
	}
	snap.Close()
	if err := ApplyDelta(cp, &delta); err != nil {
		t.Fatal(err)
	}
	cp.Close()
	want, _ := os.ReadFile(path)
	got, _ := os.ReadFile(cp.Name())
	if !bytes.Equal(got, want) {
		t.Fatal("the snapshot plus the delta is not the disk")
	}
	if err := DropSnapshot(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(SnapshotPath(path)); !os.IsNotExist(err) {
		t.Fatal("the snapshot is still there")
	}
}
