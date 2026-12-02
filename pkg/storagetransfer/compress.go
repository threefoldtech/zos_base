package storagetransfer

import (
	"fmt"
	"io"
	"os"

	"github.com/klauspost/compress/zstd"
	"github.com/pkg/errors"
)

// Compression names how a transfer's bytes are encoded on the wire.
//
// The empty value sends them as they are (a raw disk file, a plain tar). Zstd
// compresses them: a zmount disk is uploaded whole, unused space included, so a
// 15 GB disk holding 2 GB of files sends 15 GB raw and about 1 GB compressed.
type Compression string

const (
	// CompressionNone sends the bytes as they are.
	CompressionNone Compression = ""
	// CompressionZstd sends one zstd frame of the bytes.
	CompressionZstd Compression = "zstd"
)

// ParseCompression accepts the wire names of the supported encodings.
func ParseCompression(s string) (Compression, error) {
	switch c := Compression(s); c {
	case CompressionNone, CompressionZstd:
		return c, nil
	default:
		return "", fmt.Errorf("unsupported compression %q (supported: zstd)", s)
	}
}

// newEncoder returns the zstd encoder used for every upload. It is single
// threaded on purpose: an upload compresses its source twice (once to learn the
// Content-Length a presigned PUT requires, once into the request body), and only
// a single-threaded encoder with fixed options gives the same bytes both times.
// One core and a few MB of memory, so it does not starve the node.
func newEncoder(w io.Writer) (*zstd.Encoder, error) {
	return zstd.NewWriter(w,
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderLevel(zstd.SpeedDefault),
	)
}

// encodeTo writes the zstd encoding of what `produce` writes into w.
func encodeTo(w io.Writer, produce func(io.Writer) error) error {
	enc, err := newEncoder(w)
	if err != nil {
		return err
	}
	if err := produce(enc); err != nil {
		enc.Close()
		return err
	}
	return enc.Close()
}

// uploadEncoded PUTs the zstd encoding of what `produce` writes. `produce` must
// write the same bytes on every call (the source is a paused VM's disk or
// rootfs, so it is static): pass 1 counts the encoded length, pass 2 streams
// it, with no temp file (nodes run from a small tmpfs).
func uploadEncoded(url string, produce func(io.Writer) error) error {
	var counter countWriter
	if err := encodeTo(&counter, produce); err != nil {
		return errors.Wrap(err, "failed to size the compressed upload")
	}
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(encodeTo(pw, produce))
	}()
	defer pr.Close()
	return httpPut(url, pr, counter.n)
}

// UploadFileCompressed PUTs the file at path to url, encoded with c.
func UploadFileCompressed(path, url string, c Compression) error {
	if c == CompressionNone {
		return UploadFile(path, url)
	}
	return uploadEncoded(url, func(w io.Writer) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
}

// UploadDirCompressed PUTs a tar of dir to url, encoded with c.
func UploadDirCompressed(dir, url string, c Compression) error {
	if c == CompressionNone {
		return UploadDir(dir, url)
	}
	return uploadEncoded(url, func(w io.Writer) error {
		return writeTar(w, dir)
	})
}

// DownloadToFileCompressed GETs url, decodes it with c, and writes it into the
// existing file at path, truncating it. A compressed download leaves runs of
// zeros as holes, so a mostly empty disk stays sparse.
func DownloadToFileCompressed(path, url string, c Compression) error {
	if c == CompressionNone {
		return DownloadToFile(path, url)
	}
	body, err := httpGet(url)
	if err != nil {
		return err
	}
	defer body.Close()
	dec, err := zstd.NewReader(body)
	if err != nil {
		return err
	}
	defer dec.Close()

	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := writeSparse(f, dec); err != nil {
		return err
	}
	return f.Sync()
}

// DownloadDirCompressed GETs url, decodes it with c, and extracts the tar into dir.
func DownloadDirCompressed(dir, url string, c Compression) error {
	if c == CompressionNone {
		return DownloadDir(dir, url)
	}
	body, err := httpGet(url)
	if err != nil {
		return err
	}
	defer body.Close()
	dec, err := zstd.NewReader(body)
	if err != nil {
		return err
	}
	defer dec.Close()
	return extractTar(dec, dir)
}

// sparseBlock is the unit writeSparse checks for zeros: a filesystem block.
const sparseBlock = 4096

// writeSparse copies r into f (empty, at offset 0), seeking over blocks that
// are all zeros instead of writing them, and sets f's size to what r held.
func writeSparse(f *os.File, r io.Reader) error {
	buf := make([]byte, 1<<20)
	var off int64
	for {
		n, err := io.ReadFull(r, buf)
		for i := 0; i < n; i += sparseBlock {
			end := min(i+sparseBlock, n)
			blk := buf[i:end]
			if !allZero(blk) {
				if _, werr := f.WriteAt(blk, off+int64(i)); werr != nil {
					return werr
				}
			}
		}
		off += int64(n)
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return err
		}
	}
	return f.Truncate(off)
}

func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}
