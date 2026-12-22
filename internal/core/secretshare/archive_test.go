package secretshare_test

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io/fs"
	"os"
	"strings"
	"testing"

	"github.com/hexane/atlas/internal/core/secretshare"
	"github.com/hexane/atlas/internal/platform/errs"
)

const limit = 5 << 20

type entry struct {
	name string
	body string
	mode fs.FileMode
}

// storedZip builds the layout a STORE-only browser writer produces: no
// data descriptors, no extra fields, no comment.
func storedZip(t testing.TB, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{
			Name: e.name, Method: zip.Store, CRC32: crc32.ChecksumIEEE([]byte(e.body)),
			CompressedSize64: uint64(len(e.body)), UncompressedSize64: uint64(len(e.body)),
		}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		fw, err := w.CreateRaw(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestCheckArchiveAcceptsAStoredFolder(t *testing.T) {
	t.Parallel()
	data := storedZip(t,
		entry{name: "app/"},
		entry{name: "app/.env", body: "API_TOKEN=fake-value\n"},
		entry{name: "app/config/settings.yaml", body: "a: 1\n"},
		entry{name: "app/empty.txt"},
	)
	info, err := secretshare.CheckArchive(data, limit)
	if err != nil {
		t.Fatalf("CheckArchive: %v", err)
	}
	if info.Files != 3 || info.ContentBytes != int64(len("API_TOKEN=fake-value\n")+len("a: 1\n")) || info.RiskyType {
		t.Errorf("info = %+v", info)
	}
}

// The fixtures are real output of the Secrets page's zip builder (fflate,
// web/src/pages/secrets/zipStore.ts), written by zipStore.test.ts. They
// prove the browser's zips pass the checker unchanged.
func TestCheckArchiveAcceptsFflateOutput(t *testing.T) {
	t.Parallel()
	cases := map[string]secretshare.ArchiveInfo{
		"fflate_folder.bin": {Files: 9, ContentBytes: 140, RiskyType: true},
		"fflate_single.bin": {Files: 1, ContentBytes: 17},
	}
	for name, want := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			data, err := os.ReadFile("testdata/" + name)
			if err != nil {
				t.Fatal(err)
			}
			got, err := secretshare.CheckArchive(data, limit)
			if err != nil {
				t.Fatalf("CheckArchive refused fflate output: %v", err)
			}
			if got != want {
				t.Fatalf("CheckArchive = %+v, want %+v", got, want)
			}
			// One byte under the content total is over the limit.
			if _, err := secretshare.CheckArchive(data, want.ContentBytes-1); !errs.HasCode(err, errs.CodePayloadTooLarge) {
				t.Fatalf("CheckArchive under the limit = %v, want payload_too_large", err)
			}
		})
	}
}

func TestCheckArchiveFlagsRiskyTypes(t *testing.T) {
	t.Parallel()
	info, err := secretshare.CheckArchive(storedZip(t, entry{name: "a/run.SH", body: "x"}), limit)
	if err != nil || !info.RiskyType {
		t.Fatalf("info = %+v, err = %v", info, err)
	}
}

func deflated(t *testing.T) []byte {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	fw, err := w.CreateHeader(&zip.FileHeader{Name: "a.txt", Method: zip.Deflate})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte(strings.Repeat("a", 1000)))
	_ = w.Close()
	return buf.Bytes()
}

// withDescriptor is a stored entry written the streaming way: sizes in a
// trailing data descriptor, not the local header.
func withDescriptor(t *testing.T) []byte {
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	fw, err := w.CreateHeader(&zip.FileHeader{Name: "a.txt", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("hello"))
	_ = w.Close()
	return buf.Bytes()
}

func TestCheckArchiveRejects(t *testing.T) {
	t.Parallel()
	many := make([]entry, secretshare.MaxEntries+1)
	for i := range many {
		many[i] = entry{name: fmt.Sprintf("d/f%03d", i), body: "x"}
	}
	deep := strings.Repeat("d/", secretshare.MaxDepth) + "f"
	cases := map[string][]byte{
		"file and folder":   storedZip(t, entry{name: "a", body: "x"}, entry{name: "a/"}),
		"empty":             {},
		"not a zip":         []byte("hello, this is not a zip archive at all"),
		"no files":          storedZip(t, entry{name: "dir/"}),
		"deflated":          deflated(t),
		"data descriptor":   withDescriptor(t),
		"absolute path":     storedZip(t, entry{name: "/etc/passwd", body: "x"}),
		"parent segment":    storedZip(t, entry{name: "a/../../b", body: "x"}),
		"dot segment":       storedZip(t, entry{name: "a/./b", body: "x"}),
		"empty segment":     storedZip(t, entry{name: "a//b", body: "x"}),
		"backslash":         storedZip(t, entry{name: `a\b`, body: "x"}),
		"drive letter":      storedZip(t, entry{name: "C:/x", body: "x"}),
		"control char":      storedZip(t, entry{name: "a\x01b", body: "x"}),
		"bidi override":     storedZip(t, entry{name: "invoice\u202Efdp.exe", body: "x"}),
		"path too long":     storedZip(t, entry{name: strings.Repeat("a", secretshare.MaxPathBytes+1), body: "x"}),
		"too deep":          storedZip(t, entry{name: deep, body: "x"}),
		"duplicate":         storedZip(t, entry{name: "a.txt", body: "x"}, entry{name: "a.txt", body: "y"}),
		"duplicate by case": storedZip(t, entry{name: "A.txt", body: "x"}, entry{name: "a.TXT", body: "y"}),
		"symlink":           storedZip(t, entry{name: "link", body: "/etc/passwd", mode: fs.ModeSymlink | 0o777}),
		"too many files":    storedZip(t, many...),
	}
	ok := storedZip(t, entry{name: "a.txt", body: "hello"})
	cases["trailing bytes"] = append(append([]byte{}, ok...), 0)
	cases["leading bytes"] = append([]byte{0}, ok...)
	withComment := append([]byte{}, ok...)
	binary.LittleEndian.PutUint16(withComment[len(withComment)-2:], 1)
	cases["comment"] = append(withComment, 'c')
	encrypted := append([]byte{}, ok...)
	encrypted[6] |= 1 // local header flags
	cdStart := binary.LittleEndian.Uint32(encrypted[len(encrypted)-6:])
	encrypted[cdStart+8] |= 1 // central header flags
	cases["encrypted"] = encrypted
	sizeLie := append([]byte{}, ok...)
	binary.LittleEndian.PutUint32(sizeLie[cdStart+24:], 999) // central uncompressed size
	cases["sizes disagree"] = sizeLie
	nameLie := append([]byte{}, ok...)
	nameLie[30] = 'b' // local header name
	cases["local name differs"] = nameLie

	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := secretshare.CheckArchive(data, limit)
			if !errs.HasCode(err, errs.CodeInvalidArgument) {
				t.Fatalf("err = %v, want invalid_argument", err)
			}
			if strings.Contains(errs.Message(err), "passwd") || strings.Contains(errs.Message(err), "a.txt") {
				t.Errorf("message names an entry: %s", errs.Message(err))
			}
		})
	}
}

func TestCheckArchiveEnforcesTheTotalSize(t *testing.T) {
	t.Parallel()
	data := storedZip(t, entry{name: "a", body: strings.Repeat("x", 600)}, entry{name: "b", body: strings.Repeat("x", 600)})
	if _, err := secretshare.CheckArchive(data, 1200); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	_, err := secretshare.CheckArchive(data, 1199)
	if !errs.HasCode(err, errs.CodePayloadTooLarge) {
		t.Fatalf("over the limit: err = %v", err)
	}
}

func TestCheckArchiveAcceptsExactlyTheLimits(t *testing.T) {
	t.Parallel()
	entries := make([]entry, secretshare.MaxEntries)
	for i := range entries {
		entries[i] = entry{name: fmt.Sprintf("f%03d", i), body: "x"}
	}
	entries[0].name = strings.Repeat("d/", secretshare.MaxDepth-1) + "f"
	entries[1].name = strings.Repeat("n", secretshare.MaxPathBytes)
	if _, err := secretshare.CheckArchive(storedZip(t, entries...), limit); err != nil {
		t.Fatalf("CheckArchive at the limits: %v", err)
	}
}

// The checker must never panic or accept something a zip reader would read
// differently, whatever the bytes.
func FuzzCheckArchive(f *testing.F) {
	f.Add(storedZip(f, entry{name: "a/.env", body: "K=v"}, entry{name: "a/b/c.txt", body: "hello"}))
	f.Add(storedZip(f, entry{name: "x", body: ""}))
	f.Add([]byte("PK\x05\x06" + strings.Repeat("\x00", 18)))
	f.Fuzz(func(t *testing.T, data []byte) {
		info, err := secretshare.CheckArchive(data, limit)
		if err != nil {
			return
		}
		r, rerr := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if rerr != nil {
			t.Fatalf("accepted bytes archive/zip cannot read: %v", rerr)
		}
		files := 0
		var total int64
		for _, f := range r.File {
			if f.Method != zip.Store || strings.Contains(f.Name, "..") && strings.Contains("/"+f.Name+"/", "/../") {
				t.Fatalf("accepted a bad entry")
			}
			if !strings.HasSuffix(f.Name, "/") {
				files++
				total += int64(f.UncompressedSize64)
			}
		}
		if files != info.Files || total != info.ContentBytes || files > secretshare.MaxEntries || total > limit {
			t.Fatalf("info %+v disagrees with the directory (%d files, %d bytes)", info, files, total)
		}
	})
}
