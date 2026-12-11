package projectfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// VideoRevision identifies an opened video and its inode change time.
// Compare the entire value when reopening a video for streaming.
type VideoRevision struct {
	Device     uint64
	Inode      uint64
	CTimeNanos int64
}

func videoRevision(f *os.File) (VideoRevision, error) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return VideoRevision{}, err
	}
	return VideoRevision{Device: uint64(st.Dev), Inode: uint64(st.Ino), CTimeNanos: st.Ctim.Nano()}, nil
}

// IsVideoType reports whether projectfs can stream this canonical media type.
func IsVideoType(mediaType string) bool {
	switch mediaType {
	case "video/mp4", "video/webm", "video/quicktime":
		return true
	}
	return false
}

// detectFileType is shared by metadata and streaming so they agree about
// what can be played. Only inspect the bounded prefix of the opened file;
// a video suffix on an arbitrary file is not enough to make it streamable.
func detectFileType(name string, head []byte) string {
	ct := http.DetectContentType(head)
	ext := strings.ToLower(filepath.Ext(name))
	if ct == "video/webm" {
		// The HTTP sniffer only checks the EBML magic shared with Matroska.
		if bytes.Contains(head, []byte("\x42\x82\x84webm")) ||
			(ext == ".webm" && !bytes.Contains(head, []byte("\x42\x82\x88matroska"))) {
			return ct
		}
		return "application/octet-stream"
	}
	switch majorBrand(head) {
	case "qt  ":
		return "video/quicktime"
	case "M4V ", "M4VH", "M4VP":
		return "video/mp4"
	case "M4A ", "M4B ":
		return "audio/mp4"
	case "isom", "iso2", "iso3", "iso4", "iso5", "iso6", "avc1":
		// The base media format is also used by non-video files.
		if ext == ".mp4" || ext == ".m4v" {
			return "video/mp4"
		}
	}
	if ct == "application/octet-stream" {
		// Older QuickTime movies can start with an atom other than ftyp.
		if ext == ".mov" && len(head) >= 8 {
			switch string(head[4:8]) {
			case "moov", "mdat", "wide", "free":
				return "video/quicktime"
			}
		}
		if t, ok := previewByExt[ext]; ok {
			return t
		}
	}
	return ct
}

// majorBrand reads the major brand from a complete ISO base-media ftyp box.
func majorBrand(head []byte) string {
	if len(head) < 16 || string(head[4:8]) != "ftyp" {
		return ""
	}
	size := binary.BigEndian.Uint32(head[:4])
	if size < 16 || size%4 != 0 || uint64(size) > uint64(len(head)) {
		return ""
	}
	return string(head[8:12])
}

// OpenVideo opens a supported regular video confined to root. The caller
// owns the file; its offset is zero and info and revision describe that descriptor.
func OpenVideo(root, path string) (*os.File, os.FileInfo, string, VideoRevision, error) {
	rel, f, info, err := openRegular(root, path)
	if err != nil {
		return nil, nil, "", VideoRevision{}, err
	}
	var prefix [sniffLen]byte
	n, err := f.ReadAt(prefix[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		f.Close()
		return nil, nil, "", VideoRevision{}, fmt.Errorf("read %s: %w", rel, err)
	}
	ct := detectFileType(f.Name(), prefix[:n])
	if !IsVideoType(ct) {
		f.Close()
		return nil, nil, "", VideoRevision{}, fmt.Errorf("%w: %s", ErrNotVideo, rel)
	}
	revision, err := videoRevision(f)
	if err != nil {
		f.Close()
		return nil, nil, "", VideoRevision{}, err
	}
	return f, info, ct, revision, nil
}
