package storagetransfer

import (
	"bytes"
	"io"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// diskImage is a mostly empty "disk": a few regions of data among zeros, like
// a vdisk holding a small root filesystem.
func diskImage() []byte {
	data := make([]byte, 16<<20)
	rng := rand.New(rand.NewSource(1))
	for _, off := range []int{0, 3 << 20, 9<<20 + 123} {
		rng.Read(data[off : off+256<<10])
	}
	copy(data[12<<20:], bytes.Repeat([]byte("etc/hostname node-b\n"), 4096))
	return data
}

func get(t *testing.T, url string) []byte {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCompressedFileRoundTrip(t *testing.T) {
	srv := newObjectStore(t)
	dir := t.TempDir()
	data := diskImage()
	src := filepath.Join(dir, "disk.raw")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}

	if err := UploadFileCompressed(src, srv.URL+"/disk.zst", CompressionZstd); err != nil {
		t.Fatalf("upload: %v", err)
	}
	stored := get(t, srv.URL+"/disk.zst")
	if !bytes.HasPrefix(stored, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		t.Fatalf("the stored object is not a zstd frame")
	}
	if len(stored) > len(data)/8 {
		t.Fatalf("a mostly empty disk should shrink: %d bytes stored for %d", len(stored), len(data))
	}

	dst := filepath.Join(dir, "dst.raw")
	if err := os.WriteFile(dst, []byte("old contents to truncate"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := DownloadToFileCompressed(dst, srv.URL+"/disk.zst", CompressionZstd); err != nil {
		t.Fatalf("download: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("round-trip mismatch: got %d bytes, want %d", len(got), len(data))
	}
	// the zeros came back as holes
	var st syscall.Stat_t
	if err := syscall.Stat(dst, &st); err != nil {
		t.Fatal(err)
	}
	if allocated := st.Blocks * 512; allocated >= int64(len(data))/2 {
		t.Fatalf("the download is not sparse: %d bytes allocated for %d", allocated, len(data))
	}
}

func TestCompressedFileEndingInZeros(t *testing.T) {
	srv := newObjectStore(t)
	dir := t.TempDir()
	// data, then a tail of zeros not a multiple of the block size: the size
	// must still come back exact
	data := append(bytes.Repeat([]byte{7}, 10000), make([]byte, 3*sparseBlock+5)...)
	src := filepath.Join(dir, "disk.raw")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := UploadFileCompressed(src, srv.URL+"/d", CompressionZstd); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst.raw")
	if err := os.WriteFile(dst, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := DownloadToFileCompressed(dst, srv.URL+"/d", CompressionZstd); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("round-trip mismatch: got %d bytes, want %d", len(got), len(data))
	}
}

func TestCompressedDirRoundTrip(t *testing.T) {
	srv := newObjectStore(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "vol")
	mustMkdir(t, filepath.Join(src, "rw", "etc"))
	mustMkdir(t, filepath.Join(src, "wd"))
	mustWrite(t, filepath.Join(src, "rw", "etc", "hostname"), "node-b\n")
	mustWrite(t, filepath.Join(src, "rw", "data.bin"), string(bytes.Repeat([]byte("user-modified "), 10000)))
	if err := os.Symlink("data.bin", filepath.Join(src, "rw", "link")); err != nil {
		t.Fatal(err)
	}

	if err := UploadDirCompressed(src, srv.URL+"/vol", CompressionZstd); err != nil {
		t.Fatalf("upload dir: %v", err)
	}
	dst := filepath.Join(dir, "voldst")
	mustMkdir(t, dst)
	if err := DownloadDirCompressed(dst, srv.URL+"/vol", CompressionZstd); err != nil {
		t.Fatalf("download dir: %v", err)
	}
	if got := mustRead(t, filepath.Join(dst, "rw", "etc", "hostname")); got != "node-b\n" {
		t.Fatalf("hostname mismatch: %q", got)
	}
	if got := mustRead(t, filepath.Join(dst, "rw", "data.bin")); got != string(bytes.Repeat([]byte("user-modified "), 10000)) {
		t.Fatalf("data.bin mismatch: %d bytes", len(got))
	}
	if link, err := os.Readlink(filepath.Join(dst, "rw", "link")); err != nil || link != "data.bin" {
		t.Fatalf("symlink not restored: link=%q err=%v", link, err)
	}
}

// The upload sizes its body with one encoding pass and streams a second: the
// two must be byte for byte the same.
func TestEncodingIsDeterministic(t *testing.T) {
	data := diskImage()
	encode := func() []byte {
		var b bytes.Buffer
		err := encodeTo(&b, func(w io.Writer) error {
			// uneven writes, as io.Copy and tar produce
			for off, step := 0, 1; off < len(data); off, step = off+step, step*3%65521+1 {
				end := min(off+step, len(data))
				if _, err := w.Write(data[off:end]); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	if a, b := encode(), encode(); !bytes.Equal(a, b) {
		t.Fatalf("two encodings differ: %d and %d bytes", len(a), len(b))
	}
}

func TestUncompressedStaysAsBefore(t *testing.T) {
	srv := newObjectStore(t)
	dir := t.TempDir()
	data := []byte("raw zmount bytes")
	src := filepath.Join(dir, "disk.raw")
	if err := os.WriteFile(src, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := UploadFileCompressed(src, srv.URL+"/raw", CompressionNone); err != nil {
		t.Fatal(err)
	}
	if got := get(t, srv.URL+"/raw"); !bytes.Equal(got, data) {
		t.Fatalf("no compression must upload the bytes as they are, got %q", got)
	}
}

func TestParseCompression(t *testing.T) {
	for in, want := range map[string]Compression{"": CompressionNone, "zstd": CompressionZstd} {
		if got, err := ParseCompression(in); err != nil || got != want {
			t.Fatalf("ParseCompression(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseCompression("gzip"); err == nil {
		t.Fatal("an unsupported compression must be refused")
	}
}
