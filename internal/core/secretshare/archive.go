package secretshare

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"io/fs"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/hexane/atlas/internal/platform/errs"
)

// ErrArchiveRejected is the answer to any archive that breaks a rule. The
// message never names an entry, so nothing from inside the archive reaches
// a response or a log.
var ErrArchiveRejected = errs.New(errs.CodeInvalidArgument,
	"the folder could not be accepted: it must be an uncompressed zip of at most %d files, %d folders deep, with paths of at most %d bytes",
	MaxEntries, MaxDepth, MaxPathBytes).WithDetail("reason", "archive")

// ErrTooLarge is the answer to a secret over the size limit.
func ErrTooLarge(limit int64) *errs.Error {
	return errs.New(errs.CodePayloadTooLarge, "a secret may hold at most %d bytes in total", limit).
		WithDetail("reason", "too_large").WithDetail("limit_bytes", limit)
}

// ArchiveInfo summarises an accepted archive.
type ArchiveInfo struct {
	Files        int
	ContentBytes int64
	RiskyType    bool
}

const (
	localHeaderSig   = 0x04034b50
	centralHeaderSig = 0x02014b50
	eocdSig          = 0x06054b50
	localHeaderLen   = 30
	eocdLen          = 22
	dataDescriptorFl = 0x8
	encryptedFl      = 0x1
)

// CheckArchive validates a stored zip without extracting it. It reads the
// central directory and each local header, never a file's content, and
// accepts only the exact layout a STORE-only writer produces: local header
// and data for each entry back to back from offset 0, then the central
// directory, then the end record with no comment and nothing after it.
//
// Refused: compression, encryption, ZIP64, data descriptors, symlinks or
// other special files, absolute or escaping paths, backslashes, control or
// direction characters, paths over [MaxPathBytes] bytes or [MaxDepth] deep,
// duplicate paths (case-insensitive), more than [MaxEntries] files, and a
// total over maxBytes. Directory entries are allowed and not counted.
func CheckArchive(data []byte, maxBytes int64) (ArchiveInfo, error) {
	var info ArchiveInfo
	if len(data) < eocdLen || binary.LittleEndian.Uint32(data[len(data)-eocdLen:]) != eocdSig {
		return info, ErrArchiveRejected
	}
	eocd := data[len(data)-eocdLen:]
	disk, cdDisk := binary.LittleEndian.Uint16(eocd[4:]), binary.LittleEndian.Uint16(eocd[6:])
	diskEntries, totalEntries := binary.LittleEndian.Uint16(eocd[8:]), binary.LittleEndian.Uint16(eocd[10:])
	cdSize, cdOffset := binary.LittleEndian.Uint32(eocd[12:]), binary.LittleEndian.Uint32(eocd[16:])
	commentLen := binary.LittleEndian.Uint16(eocd[20:])
	if disk != 0 || cdDisk != 0 || diskEntries != totalEntries || commentLen != 0 ||
		totalEntries == 0xFFFF || cdSize == 0xFFFFFFFF || cdOffset == 0xFFFFFFFF ||
		uint64(cdOffset)+uint64(cdSize) != uint64(len(data)-eocdLen) {
		return info, ErrArchiveRejected
	}
	// The entry bound is checked before the reader allocates anything.
	if int(totalEntries) == 0 || int(totalEntries) > 2*MaxEntries {
		return info, ErrArchiveRejected
	}

	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(r.File) != int(totalEntries) || r.Comment != "" {
		return info, ErrArchiveRejected
	}

	seen := make(map[string]bool, len(r.File))
	files := make(map[string]bool, len(r.File))
	var dirs []string
	var offset uint64
	for _, f := range r.File {
		h := f.FileHeader
		isDir := strings.HasSuffix(h.Name, "/")
		mode := h.Mode()
		switch {
		case h.Method != zip.Store,
			h.Flags&(encryptedFl|dataDescriptorFl) != 0,
			h.CompressedSize64 != h.UncompressedSize64,
			h.CompressedSize64 >= 0xFFFFFFFF,
			len(h.Extra) != 0, h.Comment != "",
			mode&(fs.ModeSymlink|fs.ModeNamedPipe|fs.ModeSocket|fs.ModeDevice|fs.ModeCharDevice|fs.ModeIrregular) != 0,
			isDir && h.UncompressedSize64 != 0,
			!isDir && mode.IsDir():
			return ArchiveInfo{}, ErrArchiveRejected
		}
		clean, depth, ok := checkPath(h.Name)
		if !ok {
			return ArchiveInfo{}, ErrArchiveRejected
		}
		key := strings.ToLower(clean)
		if seen[key] {
			return ArchiveInfo{}, ErrArchiveRejected
		}
		seen[key] = true

		dataOffset, err := f.DataOffset()
		if err != nil || !exactLocalHeader(data, offset, f, uint64(dataOffset)) {
			return ArchiveInfo{}, ErrArchiveRejected
		}
		offset = uint64(dataOffset) + h.CompressedSize64

		if isDir {
			dirs = append(dirs, key)
			continue
		}
		files[key] = true
		if depth > MaxDepth {
			return ArchiveInfo{}, ErrArchiveRejected
		}
		info.Files++
		if info.Files > MaxEntries {
			return ArchiveInfo{}, ErrArchiveRejected
		}
		info.ContentBytes += int64(h.UncompressedSize64)
		if info.ContentBytes > maxBytes {
			return ArchiveInfo{}, ErrTooLarge(maxBytes)
		}
		if IsRiskyName(clean) {
			info.RiskyType = true
		}
	}
	if offset != uint64(cdOffset) || info.Files == 0 {
		return ArchiveInfo{}, ErrArchiveRejected
	}
	// A file may not share its path with a folder ("a" and "a/").
	for _, d := range dirs {
		if files[d] {
			return ArchiveInfo{}, ErrArchiveRejected
		}
	}
	return info, nil
}

// exactLocalHeader checks that the entry's local header starts at want, has
// no extra field, and repeats the central directory's name, method, flags
// and sizes, so the bytes a zip tool would read are the ones checked here.
func exactLocalHeader(data []byte, want uint64, f *zip.File, dataOffset uint64) bool {
	h := f.FileHeader
	if want+localHeaderLen > uint64(len(data)) {
		return false
	}
	l := data[want : want+localHeaderLen]
	nameLen, extraLen := binary.LittleEndian.Uint16(l[26:]), binary.LittleEndian.Uint16(l[28:])
	end := want + localHeaderLen + uint64(nameLen)
	return binary.LittleEndian.Uint32(l) == localHeaderSig &&
		binary.LittleEndian.Uint16(l[6:]) == h.Flags &&
		binary.LittleEndian.Uint16(l[8:]) == h.Method &&
		binary.LittleEndian.Uint32(l[14:]) == h.CRC32 &&
		uint64(binary.LittleEndian.Uint32(l[18:])) == h.CompressedSize64 &&
		uint64(binary.LittleEndian.Uint32(l[22:])) == h.UncompressedSize64 &&
		extraLen == 0 && end == dataOffset && dataOffset == want+localHeaderLen+uint64(len(h.Name)) && end <= uint64(len(data)) &&
		string(data[want+localHeaderLen:end]) == h.Name &&
		dataOffset+h.CompressedSize64 <= uint64(len(data))
}

// checkPath validates an entry path and returns it without a trailing slash
// and its depth (the number of segments).
func checkPath(name string) (string, int, bool) {
	if name == "" || len(name) > MaxPathBytes || !utf8.ValidString(name) ||
		strings.HasPrefix(name, "/") || strings.Contains(name, "\\") {
		return "", 0, false
	}
	for _, r := range name {
		if unicode.IsControl(r) || isBidi(r) || r == 0xFEFF {
			return "", 0, false
		}
	}
	clean := strings.TrimSuffix(name, "/")
	segments := strings.Split(clean, "/")
	if len(segments[0]) >= 2 && segments[0][1] == ':' {
		return "", 0, false
	}
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return "", 0, false
		}
	}
	return clean, len(segments), true
}
