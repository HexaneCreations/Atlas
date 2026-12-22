package secretshare

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Fallback download names.
const (
	DefaultFileName    = "secret.bin"
	DefaultArchiveName = "files.zip"
)

// reservedWindowsNames are device names Windows will not create as files.
var reservedWindowsNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true, "COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true, "LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// isBidi reports the Unicode direction controls that can disguise an
// extension ("invoice\u202Efdp.exe").
func isBidi(r rune) bool {
	return (r >= 0x200E && r <= 0x200F) || (r >= 0x202A && r <= 0x202E) || (r >= 0x2066 && r <= 0x2069) || r == 0x061C
}

// SanitizeName turns a sender-chosen name into a safe download name: the
// base name only, no control or direction characters, no characters
// Windows forbids, no trailing dots or spaces, no reserved device name, at
// most [MaxNameBytes] bytes with the extension kept. A leading dot stays, so
// ".env" is still ".env". An empty result becomes fallback.
func SanitizeName(name, fallback string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	var b strings.Builder
	for _, r := range name {
		switch {
		case r == utf8.RuneError, unicode.IsControl(r), isBidi(r), r == 0xFEFF:
			continue
		case strings.ContainsRune(`:*?"<>|`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	name = strings.TrimRight(strings.TrimSpace(b.String()), ". ")
	if name == "" || name == "." || name == ".." {
		return fallback
	}
	stem := name
	if i := strings.IndexByte(stem, '.'); i > 0 {
		stem = stem[:i]
	}
	if reservedWindowsNames[strings.ToUpper(strings.TrimSpace(stem))] {
		name = "_" + name
	}
	if len(name) > MaxNameBytes {
		ext := path.Ext(name)
		if len(ext) > 16 || ext == name {
			ext = ""
		}
		name = truncateUTF8(name[:len(name)-len(ext)], MaxNameBytes-len(ext)) + ext
	}
	return name
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// riskyExtensions run code, or can, when opened.
var riskyExtensions = map[string]bool{
	".exe": true, ".msi": true, ".bat": true, ".cmd": true, ".com": true, ".scr": true, ".ps1": true,
	".vbs": true, ".js": true, ".jse": true, ".wsf": true, ".hta": true, ".jar": true, ".app": true,
	".pkg": true, ".dmg": true, ".sh": true, ".command": true, ".lnk": true, ".reg": true, ".apk": true,
	".deb": true, ".rpm": true, ".html": true, ".htm": true, ".svg": true, ".docm": true, ".xlsm": true,
}

// IsRiskyName reports whether name's extension is one that runs code when
// opened. A warning only: such files are never refused.
func IsRiskyName(name string) bool {
	return riskyExtensions[strings.ToLower(path.Ext(strings.TrimRight(name, ". ")))]
}
