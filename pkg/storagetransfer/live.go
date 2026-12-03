package storagetransfer

// Live transfer of a VM disk: copy it while the VM runs, then, with the VM
// paused, copy only what it wrote meanwhile.
//
// A zos vdisk is a file on a btrfs pool. A reflink copy of it (FICLONE) is an
// instant snapshot that shares every extent with the disk; from then on each
// block the VM writes moves the disk off the shared extent. So once the VM is
// paused, the ranges that changed since the snapshot are the disk's extents that
// are no longer shared (FIEMAP_EXTENT_SHARED) plus the ranges that became holes,
// found from the extent maps alone, without reading the disk.
//
// The changes travel as a delta (see WriteDelta): a header, then (offset,
// length, data|zeros) records.

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"sort"
	"unsafe"

	"github.com/g0rbe/go-chattr"
	"github.com/pkg/errors"
	"golang.org/x/sys/unix"
)

// SnapshotSuffix names the live snapshot kept next to a disk file.
const SnapshotSuffix = ".live-snapshot"

// SnapshotPath is where the live snapshot of the disk at path is kept.
func SnapshotPath(path string) string { return path + SnapshotSuffix }

// Snapshot makes dst an instant reflink copy of src (both on one btrfs
// volume). dst takes src's NOCOW attribute first: btrfs clones only between
// files that agree on it, and a zos vdisk is NOCOW.
func Snapshot(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() {
		out.Close()
		if err != nil {
			os.Remove(dst)
		}
	}()
	if nocow, aerr := chattr.IsAttr(in, chattr.FS_NOCOW_FL); aerr == nil && nocow {
		if err = chattr.SetAttr(out, chattr.FS_NOCOW_FL); err != nil {
			return errors.Wrap(err, "set NOCOW on the snapshot")
		}
	}
	if err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		return errors.Wrap(err, "reflink copy (needs both files on one btrfs volume)")
	}
	return nil
}

// Extent is one entry of a file's extent map.
type Extent struct {
	Logical uint64
	Length  uint64
	Flags   uint32
}

const (
	fiemapFlagSync        = 0x1
	fiemapExtentLast      = 0x1
	fiemapExtentUnwritten = 0x800
	fiemapExtentShared    = 0x2000
	fsIocFiemap           = 0xC020660B // _IOWR('f', 11, struct fiemap)
	fiemapBatch           = 512
)

type fiemapHeader struct {
	Start         uint64
	Length        uint64
	Flags         uint32
	MappedExtents uint32
	ExtentCount   uint32
	Reserved      uint32
}

type fiemapExtent struct {
	Logical    uint64
	Physical   uint64
	Length     uint64
	Reserved64 [2]uint64
	Flags      uint32
	Reserved   [3]uint32
}

// Extents reads the extent map of the file at path (FIEMAP, after a sync).
func Extents(path string) ([]Extent, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	type request struct {
		h fiemapHeader
		e [fiemapBatch]fiemapExtent
	}
	var out []Extent
	var start uint64
	for {
		req := request{h: fiemapHeader{
			Start:       start,
			Length:      ^uint64(0) - start,
			Flags:       fiemapFlagSync,
			ExtentCount: fiemapBatch,
		}}
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, f.Fd(), fsIocFiemap, uintptr(unsafe.Pointer(&req))); errno != 0 {
			return nil, errors.Wrapf(errno, "FIEMAP %s", path)
		}
		n := int(req.h.MappedExtents)
		if n == 0 {
			return out, nil
		}
		last := false
		for _, e := range req.e[:n] {
			out = append(out, Extent{Logical: e.Logical, Length: e.Length, Flags: e.Flags})
			if e.Flags&fiemapExtentLast != 0 {
				last = true
			}
		}
		end := req.e[n-1].Logical + req.e[n-1].Length
		if last || end <= start {
			return out, nil
		}
		start = end
	}
}

// Range is a span of the disk the delta carries: its data, or zeros.
type Range struct {
	Off  int64
	Len  int64
	Zero bool
}

// ChangedRanges is what changed in a disk since its reflink snapshot, from
// their extent maps and the disk's size:
//   - the disk's extents no longer shared with the snapshot (the VM wrote
//     them): their data, or zeros for an unwritten (preallocated) extent;
//   - the snapshot's written extents where the disk now has no extent at all
//     (the VM discarded them): zeros.
//
// The result is sorted, clipped to the size and merged where adjacent.
func ChangedRanges(disk, snap []Extent, size int64) []Range {
	var out []Range
	add := func(off, end int64, zero bool) {
		if end > size {
			end = size
		}
		if off < 0 {
			off = 0
		}
		if end > off {
			out = append(out, Range{Off: off, Len: end - off, Zero: zero})
		}
	}
	for _, e := range disk {
		if e.Flags&fiemapExtentShared != 0 {
			continue
		}
		add(int64(e.Logical), int64(e.Logical+e.Length), e.Flags&fiemapExtentUnwritten != 0)
	}
	// Where the disk has any extent, shared or not, nothing became a hole.
	covered := make([][2]int64, 0, len(disk))
	for _, e := range disk {
		covered = append(covered, [2]int64{int64(e.Logical), int64(e.Logical + e.Length)})
	}
	sort.Slice(covered, func(i, j int) bool { return covered[i][0] < covered[j][0] })
	for _, e := range snap {
		if e.Flags&fiemapExtentUnwritten != 0 {
			continue // read as zeros already
		}
		off, end := int64(e.Logical), int64(e.Logical+e.Length)
		for _, c := range covered {
			if c[1] <= off {
				continue
			}
			if c[0] >= end {
				break
			}
			if c[0] > off {
				add(off, c[0], true)
			}
			if c[1] > off {
				off = c[1]
			}
			if off >= end {
				break
			}
		}
		if off < end {
			add(off, end, true)
		}
	}
	return mergeRanges(out)
}

// mergeRanges sorts the ranges and joins neighbours of the same kind. They
// never overlap: a file's extents are disjoint, and zeros come only from where
// the disk has no extent.
func mergeRanges(rs []Range) []Range {
	sort.Slice(rs, func(i, j int) bool { return rs[i].Off < rs[j].Off })
	var out []Range
	for _, r := range rs {
		if n := len(out); n > 0 && out[n-1].Zero == r.Zero && out[n-1].Off+out[n-1].Len == r.Off {
			out[n-1].Len += r.Len
			continue
		}
		out = append(out, r)
	}
	return out
}

// The delta format, little-endian:
//
//	"V3V4DLT1"  magic
//	u64         the disk's size
//	records:    u8 op (1 = data, 2 = zeros, 0 = end), u64 offset, u64 length,
//	            then `length` bytes of data for op 1
var deltaMagic = []byte("V3V4DLT1")

const (
	opEnd   = 0
	opData  = 1
	opZeros = 2
	// a data record carries at most this much, so neither side holds more
	deltaChunk = 4 << 20
)

// WriteDelta writes the delta of `ranges`, reading their data from disk.
func WriteDelta(w io.Writer, disk io.ReaderAt, size int64, ranges []Range) error {
	bw := bufio.NewWriterSize(w, 1<<20)
	var hdr [17]byte
	if _, err := bw.Write(deltaMagic); err != nil {
		return err
	}
	if err := binary.Write(bw, binary.LittleEndian, uint64(size)); err != nil {
		return err
	}
	record := func(op byte, off, n int64) error {
		hdr[0] = op
		binary.LittleEndian.PutUint64(hdr[1:9], uint64(off))
		binary.LittleEndian.PutUint64(hdr[9:17], uint64(n))
		_, err := bw.Write(hdr[:])
		return err
	}
	buf := make([]byte, deltaChunk)
	for _, r := range ranges {
		if r.Zero {
			if err := record(opZeros, r.Off, r.Len); err != nil {
				return err
			}
			continue
		}
		for off, end := r.Off, r.Off+r.Len; off < end; {
			n := end - off
			if n > deltaChunk {
				n = deltaChunk
			}
			if _, err := disk.ReadAt(buf[:n], off); err != nil && err != io.EOF {
				return errors.Wrapf(err, "read %d bytes at %d", n, off)
			}
			if err := record(opData, off, n); err != nil {
				return err
			}
			if _, err := bw.Write(buf[:n]); err != nil {
				return err
			}
			off += n
		}
	}
	if err := record(opEnd, 0, 0); err != nil {
		return err
	}
	return bw.Flush()
}

// ApplyDelta applies a delta to dst: it sets dst's size, writes each data
// record and punches each zero range as a hole.
func ApplyDelta(dst *os.File, r io.Reader) error {
	br := bufio.NewReaderSize(r, 1<<20)
	magic := make([]byte, len(deltaMagic))
	if _, err := io.ReadFull(br, magic); err != nil {
		return errors.Wrap(err, "read the delta header")
	}
	if string(magic) != string(deltaMagic) {
		return fmt.Errorf("not a disk delta (magic %q)", magic)
	}
	var size uint64
	if err := binary.Read(br, binary.LittleEndian, &size); err != nil {
		return err
	}
	if err := dst.Truncate(int64(size)); err != nil {
		return err
	}
	var hdr [17]byte
	buf := make([]byte, deltaChunk)
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return errors.Wrap(err, "read a delta record (truncated delta?)")
		}
		op := hdr[0]
		off := int64(binary.LittleEndian.Uint64(hdr[1:9]))
		n := int64(binary.LittleEndian.Uint64(hdr[9:17]))
		if off < 0 || n < 0 || off+n > int64(size) {
			return fmt.Errorf("delta record outside the disk: %d+%d of %d", off, n, size)
		}
		switch op {
		case opEnd:
			return nil
		case opZeros:
			if err := zeroRange(dst, off, n); err != nil {
				return err
			}
		case opData:
			if n > deltaChunk {
				return fmt.Errorf("delta data record of %d bytes, over %d", n, deltaChunk)
			}
			if _, err := io.ReadFull(br, buf[:n]); err != nil {
				return errors.Wrap(err, "read delta data (truncated delta?)")
			}
			if _, err := dst.WriteAt(buf[:n], off); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown delta record %d", op)
		}
	}
}

// zeroRange makes [off, off+n) read as zeros: a hole where the file system can
// punch one, else written zeros.
func zeroRange(f *os.File, off, n int64) error {
	if err := unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n); err == nil {
		return nil
	}
	zeros := make([]byte, 1<<20)
	for end := off + n; off < end; {
		c := end - off
		if c > int64(len(zeros)) {
			c = int64(len(zeros))
		}
		if _, err := f.WriteAt(zeros[:c], off); err != nil {
			return err
		}
		off += c
	}
	return nil
}

// UploadLive takes a fresh live snapshot of the disk at path and PUTs it to
// url, encoded with c, while the VM keeps running. The snapshot stays for
// UploadDelta (or DropSnapshot).
func UploadLive(path, url string, c Compression) error {
	snap := SnapshotPath(path)
	_ = os.Remove(snap) // a snapshot from an earlier, unfinished live transfer
	if err := Snapshot(path, snap); err != nil {
		return err
	}
	return UploadFileCompressed(snap, url, c)
}

// UploadDelta PUTs to url (encoded with c) the delta of the disk at path since
// its live snapshot, then drops the snapshot. The VM must be paused: the disk
// is read twice (once to size the upload) and must not change in between.
func UploadDelta(path, url string, c Compression) error {
	snap := SnapshotPath(path)
	if _, err := os.Stat(snap); err != nil {
		return errors.Wrap(err, "no live snapshot of this disk: run a live transfer first")
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	diskExt, err := Extents(path)
	if err != nil {
		return err
	}
	snapExt, err := Extents(snap)
	if err != nil {
		return err
	}
	ranges := ChangedRanges(diskExt, snapExt, st.Size())
	produce := func(w io.Writer) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		return WriteDelta(w, f, st.Size(), ranges)
	}
	if c == CompressionNone {
		err = uploadPlain(url, produce)
	} else {
		err = uploadEncoded(url, produce)
	}
	if err != nil {
		return err
	}
	return os.Remove(snap)
}

// DropSnapshot removes the live snapshot of the disk at path, if any.
func DropSnapshot(path string) error {
	err := os.Remove(SnapshotPath(path))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// uploadPlain PUTs what `produce` writes, unencoded: once to count its length
// (a presigned PUT needs it), once into the request body.
func uploadPlain(url string, produce func(io.Writer) error) error {
	var counter countWriter
	if err := produce(&counter); err != nil {
		return errors.Wrap(err, "failed to size the upload")
	}
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(produce(pw))
	}()
	defer pr.Close()
	return httpPut(url, pr, counter.n)
}
